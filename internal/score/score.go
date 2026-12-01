// SPDX-License-Identifier: Apache-2.0

// Package score decides which events are worth escalating to the LLM. It combines
// novelty, burst, and severity signals, gated by a global rate limiter and an
// explanation cache. This is the make-or-break module (see RDI §6).
//
// The bias is deliberate and everywhere in this file: a tool that cries wolf gets
// uninstalled after one day. Under-alerting is a mild annoyance; over-alerting kills
// the product. When a signal is ambiguous, it does not escalate — so novelty is muted
// during warmup, burst refuses to fire without an established baseline, and neither
// novelty nor severity (short of a crash) can trigger on its own: they are BOOSTERS,
// weighted below the threshold so that they only escalate in combination.
//
// Everything here is pure logic with time passed in as an argument: no clock, no
// sleeps, and therefore tests that pin down the behaviour exactly. Like the pipeline
// state map it is goroutine-confined — the pipeline goroutine is the only caller.
package score

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/maxie7/logscry/internal/model"
)

// Weights tunes each signal's contribution to the score. The defaults are chosen so
// that a burst and a fatal-class level reach the threshold on their own, while novelty,
// stderr, WARN, and ERROR only ever nudge a score toward it — see Defaults.
//
// Nothing here hardcodes which signals may trigger: "booster" versus "trigger" is
// entirely a matter of a weight being below or at the threshold, so raising Novelty back
// to 1.0 restores the old behaviour without a code change.
//
// The yaml tags name the knobs in logscry.yaml (RDI §9). They are inert struct tags:
// this package takes no dependency on a YAML library — internal/config does the
// decoding.
type Weights struct {
	// Novelty is a booster, not a trigger: it sits below the threshold so that a
	// first-seen template escalates only in combination with severity or a burst. On a
	// real host, new-and-harmless is the steady state — see Defaults.
	Novelty float64 `yaml:"novelty"`
	Burst   float64 `yaml:"burst"`

	// Severity is additive across the stream and the level: an ERROR on stderr scores
	// Error+Stderr. SeverityMax caps that sum, which is what keeps severity from
	// escalating by itself.
	Stderr      float64 `yaml:"stderr"` // Stream == model.Stderr
	Warn        float64 `yaml:"warn"`   // WARN
	Error       float64 `yaml:"error"`  // ERROR, CRITICAL
	Fatal       float64 `yaml:"fatal"`  // FATAL, PANIC
	SeverityMax float64 `yaml:"severity_max"`
}

// Config holds every scoring knob. Defaults returns the tuned-quiet values; config
// (flags + YAML) overrides them.
type Config struct {
	// Threshold is the score at or above which an event escalates.
	Threshold float64 `yaml:"threshold"`
	Weights   Weights `yaml:"weights"`

	// Novelty.
	Cooloff     time.Duration `yaml:"cooloff"`      // a template unseen for longer than this is novel again
	Warmup      time.Duration `yaml:"warmup"`       // novelty is muted until this has elapsed AND
	WarmupLines int           `yaml:"warmup_lines"` // this many lines have been seen

	// Burst. There is no absolute "N in the window" trigger by design: see burst.
	BurstWindow     time.Duration `yaml:"burst_window"`     // sliding window the rate is measured over
	BurstMultiplier float64       `yaml:"burst_multiplier"` // fire at this many times the established baseline rate

	// BurstMinCount is a volume gate, not a trigger: it can only ever suppress. At the
	// default multiplier it is equivalent to refusing to trust any ratio computed
	// against a baseline below BurstMinCount/(BurstMultiplier*BurstWindow) — which is
	// the honest way to read it, and the reason there is no separate baseline floor.
	BurstMinCount int `yaml:"burst_min_count"`

	BaselineMinAge   time.Duration `yaml:"baseline_min_age"`   // a template has no baseline until it is this old
	BaselineMinCount int           `yaml:"baseline_min_count"` // ...and has been seen this many times

	// BaselineHalfLife is how fast a template's baseline forgets: an occurrence counts
	// half as much toward it after this long. 0 restores the lifetime average, which
	// never forgets. See baseline, and Defaults for why 30 minutes.
	BaselineHalfLife time.Duration `yaml:"baseline_half_life"`
	// Gates.
	RatePerMin int           `yaml:"rate_limit"` // global cap on LLM calls per minute
	CacheTTL   time.Duration `yaml:"cache_ttl"`  // how long an explained template stays quiet

	// ContextLines is how many recent lines an escalation carries with it.
	ContextLines int `yaml:"context_lines"`
}

// Defaults are the tuned-quiet defaults, in one place so that tuning is one edit.
//
// The numbers encode a specific policy, which is easiest to read as what each
// situation scores against the 1.0 threshold (decide escalates at or above it):
//
//	stderr alone                     0.30   no
//	ERROR alone                      0.60   no
//	stderr + ERROR                   0.90   no  — deliberately under: routine error
//	                                              chatter must not escalate
//	novel template (post-warmup)     0.45   no  — a BOOSTER, see below
//	novel + stderr                   0.75   no
//	novel + WARN                     0.65   no
//	novel + WARN + stderr            0.95   no  — the loudest a merely-new line gets
//	novel + ERROR                    1.05   yes — a new FAILURE is the real signal
//	novel + ERROR + stderr           1.35   yes
//	novel + FATAL                    1.45   yes
//	25+ in 10s at 5x its baseline    1.00   yes — a CHANGE in rate, not a high rate
//	FATAL / PANIC                    1.00   yes — a crash is worth interrupting for,
//	                                              even during warmup
//
// Novelty is 0.45 and not 1.0 because of what four hours of a real laptop's journal
// showed: 179 escalations in 2304 lines, almost every one of them "novel template
// (first seen) · score 1.00". A working host emits hundreds of distinct-but-benign
// templates over hours — browser internals, NetworkManager, cron, docker veth churn,
// the kernel, VPN handshakes — each novel exactly once. Novelty assumes a stream with
// an established template set, where new means suspicious; on a real host new-and-
// harmless is the steady state, so novelty alone must not be enough. It is now the
// same kind of signal severity always was: it raises the score, it does not cross the
// line by itself.
//
// 0.45 rather than 0.4 or 0.5, given the severity weights either side of it: 0.4 would
// put novel + ERROR exactly ON the threshold. A score is the decimal sum of its weights
// (see decimalSum), so that would fire, but a policy that sits on its own boundary
// flips with any retune of either side. 0.5 would put novel + WARN + stderr exactly on
// it, which starts escalating new warnings on stderr-only sources — a large population,
// and the same cry-wolf failure in a new place. 0.45 leaves margin on both sides: 0.95
// is the quiet ceiling, 1.05 the first combination that fires.
//
// Note what is absent: a steady stream escalates at no rate whatsoever. A service
// emitting one line a second and one emitting ten thousand are both simply running.
//
// BurstMinCount is 25 and not 10 because of what six hours of that same journal showed:
// 32 escalations, sixteen of them burst-driven and not one an incident — GNOME
// compositor redraws, a CI runner's container churn, and a VPN client reacting to the
// veth pairs that churn creates. Every one was a cluster of ten or sixteen lines against
// a baseline near zero. Event-driven systems log in clusters by construction, and ten
// lines in ten seconds is not a flood; the near-zero denominator is what turned each
// cluster into a multiplier in the hundreds. See burst for what the number means.
//
// 25 rather than a rounder neighbour, bracketed at [17,32] — below it the recorded noise
// survives, above it a spike this package already calls genuine dies. The suite enforces
// both edges: TestRecordedNoiseDoesNotBurst fails at 16 or lower, TestGenuineSpikeBursts
// at 33 or higher. 25 sits inside with margin either side.
//
// The two edges are NOT equivalent evidence, and the gap matters more than the band. The
// lower one is measured: a real GNOME compositor clump of 16 from the six-hour run. The
// upper one is the peak of a synthetic fixture — 32 is whatever TestGenuineSpikeBursts
// happened to be written with, asserted by its author and never validated against a real
// incident. Nobody has yet observed a genuine flood on a real system, so the smallest one
// worth firing on is still an assumption. Treat the upper edge as provisional.
//
// A larger value would buy nothing anyway: no constant can bound an unbounded cluster (a
// 64-way CI build lands 64 lines and clears any of them), so raising it past the band
// pays a real detection for a defence that does not work. That failure belongs to the
// baseline, not to this gate.
//
// BaselineHalfLife is 30 minutes, inside a band whose edges are of two different kinds
// (issue #37). The baseline used to be a lifetime average, so a template chatty for two
// hours and quiet for one could never burst again: a controlled experiment on a real
// journal — 1/s for 2 h, 1/min for 1 h, then 3/s for 20 s — held a baseline of 0.67/s at
// the incident and the default multiplier missed it. With a half-life H:
//
//	H <= 80 min    MEASURED: that incident fires at its onset (25 lines, baseline
//	               <= 0.5/s) only up to here; at 30 min its baseline is 0.26/s (9.6x)
//	H >= ~26 min   POLICY: a template resuming at its OWN rate reads as a burst only
//	               after about log2(5)*H of silence; 26 minutes holds that past the 1 h
//	               cache TTL, the existing rule for "worth explaining afresh"
//	H >  ~35 s     MEASURED: below it a real 25-line cluster is absorbed into its own
//	               baseline (25/tau must stay under the 0.5/s gate) and a burst that
//	               fires today goes silent
//
// Inside the band, ten replayed boots of a real laptop showed no escalation added or
// removed. TestFormerlyChattyTemplateBurstsAgain, TestSameRateResumptionStaysQuietPastTheCacheTTL
// and TestClusterIsNotAbsorbedIntoItsOwnBaseline enforce the three edges.
func Defaults() Config {
	return Config{
		Threshold: 1.0,
		Weights: Weights{
			Novelty:     0.45,
			Burst:       1.0,
			Stderr:      0.3,
			Warn:        0.2,
			Error:       0.6,
			Fatal:       1.0,
			SeverityMax: 1.0,
		},
		Cooloff:          15 * time.Minute,
		Warmup:           30 * time.Second,
		WarmupLines:      100,
		BurstWindow:      10 * time.Second,
		BurstMultiplier:  5,
		BurstMinCount:    25,
		BaselineMinAge:   60 * time.Second,
		BaselineMinCount: 20,
		BaselineHalfLife: 30 * time.Minute,
		RatePerMin:       10,
		CacheTTL:         time.Hour,
		ContextLines:     30,
	}
}

// Validate rejects configurations that are silently broken — ones that would either
// escalate everything or, worse, could never escalate at all, which the user would
// only discover by never being told anything.
func (c Config) Validate() error {
	if c.Threshold <= 0 {
		return fmt.Errorf("threshold must be > 0, got %g (everything would escalate)", c.Threshold)
	}
	if c.BurstMinCount > model.RecentCap {
		return fmt.Errorf("burst min count %d exceeds the recent-occurrence ring capacity %d, so a burst could never be observed",
			c.BurstMinCount, model.RecentCap)
	}
	if c.BurstWindow <= 0 {
		return fmt.Errorf("burst window must be > 0, got %s", c.BurstWindow)
	}
	if c.BurstMultiplier <= 1 {
		return fmt.Errorf("burst multiplier must be > 1, got %g: at or below 1x, a template running at "+
			"its own steady baseline would be reported as a burst", c.BurstMultiplier)
	}
	if c.BaselineHalfLife < 0 {
		return fmt.Errorf("baseline half-life must be >= 0 (0 is the lifetime average), got %s", c.BaselineHalfLife)
	}
	if c.RatePerMin < 0 {
		return fmt.Errorf("rate limit must be >= 0, got %d", c.RatePerMin)
	}
	if c.CacheTTL < 0 {
		return fmt.Errorf("cache TTL must be >= 0, got %s", c.CacheTTL)
	}
	if c.ContextLines < 0 {
		return fmt.Errorf("context lines must be >= 0, got %d", c.ContextLines)
	}
	return nil
}

// EscalationRequest is what the LLM worker pool (M4) consumes: the line that fired,
// what came before it, and why the scorer thought it mattered.
type EscalationRequest struct {
	Trigger model.LogLine
	Context []string // recent lines across all sources, oldest first
	Pattern string   // the masked template, e.g. "user <NUM> failed"
	Hash    string
	Flag    model.FlagID // which flag this is; the answer carries it back (see model.FlagID)
	Count   int          // occurrences of this template so far
	Score   float64
	Reasons []string // human-readable: why this fired

	EarliestLineTime time.Time // the template's earliest SOURCE time read (see model.Template)
}

// Result is the scorer's verdict on one line, which the pipeline attaches to the
// Event so the UI can show it. Reasons is freshly allocated and never mutated
// afterwards, so it is safe to hand to the renderer's goroutine.
type Result struct {
	Score    float64
	Escalate bool
	// Queued reports that the escalation actually reached the LLM stage, rather than
	// being dropped by a full channel. The two are different outcomes for the user —
	// "explaining…" versus "explanation unavailable" — and only emit knows which
	// happened, so a card is never left waiting on an answer that is not coming.
	Queued  bool
	Reasons []string
	// Flag names the escalation when Escalate is set, and is 0 otherwise.
	Flag model.FlagID
}

// Stats are the running escalation counters. Suppressed and Dropped exist so the UI
// can be honest about what it is not telling the user.
type Stats struct {
	Escalated  int // passed every gate
	Suppressed int // over threshold, but the rate limiter refused: the cost cap biting
	Cached     int // over threshold, but already explained: the cache keeping it quiet
	Dropped    int // escalated, but the outbound channel was full
}

// Scorer evaluates lines and decides which ones escalate. Not safe for concurrent
// use: it is owned by the pipeline goroutine.
type Scorer struct {
	cfg   Config
	rl    *RateLimiter
	cache *Cache
	ring  *ContextRing
	out   chan<- EscalationRequest

	stats Stats
	start time.Time // time of the first line seen; zero until then
	lines int
	flags model.FlagID // the last flag minted; see Evaluate
}

// New returns a Scorer. out is the escalation channel the LLM worker pool consumes in
// M4; it may be nil, in which case escalations are still decided and counted but go
// nowhere.
func New(cfg Config, out chan<- EscalationRequest) *Scorer {
	return &Scorer{
		cfg:   cfg,
		rl:    NewRateLimiter(cfg.RatePerMin),
		cache: NewCache(cfg.CacheTTL),
		ring:  NewContextRing(cfg.ContextLines),
		out:   out,
	}
}

// Evaluate scores one line and decides whether it escalates. tmpl is the live template
// state after the pipeline's upsert, and prevLastSeen is that template's LastSeen from
// *before* the upsert overwrote it — which is what makes the cooloff measurable.
//
// It never blocks: a full escalation channel drops the request rather than stall
// ingestion.
func (s *Scorer) Evaluate(line model.LogLine, tmpl *model.Template, prevLastSeen, now time.Time) Result {
	if s.start.IsZero() {
		s.start = now
	}
	s.lines++

	var res Result
	if novel, why := s.novelty(tmpl, prevLastSeen, now); novel {
		res.Score += s.cfg.Weights.Novelty
		res.Reasons = append(res.Reasons, why)
	}
	s.remember(tmpl, now)
	if burst, why := s.burst(tmpl, now); burst {
		res.Score += s.cfg.Weights.Burst
		res.Reasons = append(res.Reasons, why)
	}
	if sev, why := s.severity(line); sev > 0 {
		res.Score += sev
		res.Reasons = append(res.Reasons, why...)
	}

	// The one canonical score: decide, the request, the pipeline, the TUI and the export
	// all read this value.
	res.Score = decimalSum(res.Score)
	res.Escalate = s.decide(tmpl, res.Score, now)
	if res.Escalate {
		// The flag's identity is minted here, where the flag is decided, because this is
		// the one point every flag passes in every mode, and the request leaves for the
		// model from inside this call — before the pipeline has seen the flag at all. A
		// counter is enough: the scorer is owned by one goroutine, the values are ordered
		// (which the card needs: older vs newer), and a run's IDs repeat run to run.
		s.flags++
		res.Flag = s.flags
		res.Queued = s.emit(line, tmpl, res)
	}
	// After the emit, so an escalation's context is the lines that *preceded* it.
	s.ring.Push(line)
	return res
}

// Stats returns a copy of the running counters.
func (s *Scorer) Stats() Stats { return s.stats }

// Explained reports whether hash is inside its cache TTL: evicting its template now would let a
// recurring error be explained again ahead of time (see pipeline.Pipeline.pinned).
func (s *Scorer) Explained(hash string, now time.Time) bool {
	return s.cache.Count(hash, now) > 0
}

// MayBurst reports whether evicting tmpl now could cost a burst: it has a baseline to burst
// against, and it was seen inside the burst window. It is what "do not evict a template inside
// its burst window" means, and the plain reading of that is not available:
//
//   - A template with no baseline cannot burst (see burst), so eviction takes no burst from it.
//   - Held on recency alone, every template of a flood is inside its window, so the table's bound
//     would be the line rate times ten seconds, and a stream at one instant would never evict.
//   - BaselineMinAge is what stops the held set growing. A newcomer cannot be held until it has
//     survived that long, so a table full of held templates evicts newcomers. On BaselineMinCount
//     alone, twenty lines per template would grow the held set at the line rate.
func (s *Scorer) MayBurst(tmpl *model.Template, now time.Time) bool {
	return tmpl.Count >= s.cfg.BaselineMinCount &&
		now.Sub(tmpl.FirstSeen) >= s.cfg.BaselineMinAge &&
		now.Sub(tmpl.LastSeen) <= s.cfg.BurstWindow
}

// novelty reports whether the template has never been seen, or has not been seen for
// longer than the cooloff.
//
// Two separate things keep it from crying wolf, and they compose rather than overlap.
// Warmup gates the SIGNAL: in the first seconds of a run every template is new, so
// novelty contributes nothing at all until warmup is over — without that, starting the
// tool would flood the user instantly and they would never start it again. The weight
// then bounds what the signal is WORTH once it is trusted: 0.45 against a threshold of
// 1.0, so a template that is merely new is never enough on its own (see Defaults).
// "Do not trust novelty yet" and "novelty is never the whole story" are different
// claims, and both are true.
func (s *Scorer) novelty(tmpl *model.Template, prevLastSeen, now time.Time) (bool, string) {
	if !s.warmedUp(now) {
		return false, ""
	}
	if tmpl.Count == 1 {
		return true, "novel template (first seen)"
	}
	if gap := now.Sub(prevLastSeen); gap > s.cfg.Cooloff {
		return true, fmt.Sprintf("novel template (unseen for %s, cooloff %s)",
			gap.Truncate(time.Second), s.cfg.Cooloff)
	}
	return false, ""
}

// warmedUp reports whether the scorer has watched the system long enough to have an
// opinion about what is normal for it. Both guards are needed. The duration one kills
// the startup flood: attaching to a container replays a backlog of a hundred lines in
// milliseconds, every one of them "novel". The line-count one covers the opposite
// case — a low-volume service, where 30 seconds buys only a handful of lines and its
// eleventh perfectly routine template would otherwise be called novel at t=31s.
func (s *Scorer) warmedUp(now time.Time) bool {
	return now.Sub(s.start) >= s.cfg.Warmup && s.lines > s.cfg.WarmupLines
}

// burst reports whether a known template's rate has spiked. It is a purely RELATIVE
// signal: a template must be running at a multiple of its own established baseline.
//
// There is deliberately no absolute "N in the window is always a burst" trigger. Such
// a floor does not encode "something changed", it encodes "this system is busy" — and
// a service that steadily emits a few hundred lines a second of one template is busy,
// not broken. Worse, no value of that floor is safe: whatever number is picked, some
// perfectly healthy service sits just above it and gets reported forever. Only a
// CHANGE in rate is news, so only a change can fire.
//
// It fires only for templates with an established baseline, which is also what stops a
// template that is new *and* chatty from "bursting" on top of already being novel —
// the same fact counted twice.
//
// The volume gate is the other half, and it is not a weakened version of the absolute
// trigger above: an OR trigger fires on "this system is busy", while an AND gate only
// ever refuses. What it refuses is a ratio it has no business trusting. A template seen
// once every few minutes has a baseline near zero under ANY averaging (the half-life
// changes nothing for a template that is always rare), so ANY clustering of it produces
// an arbitrarily large multiple. Read the gate
// through the arithmetic and it says so directly: it binds exactly when
//
//	baseline < BurstMinCount / (BurstMultiplier * BurstWindow)
//
// which at the defaults is 25/(5*10s) = 0.5/s. Templates averaging half a line a second
// or more are unaffected by it; below that, the ratio alone is not evidence and the
// occurrence count has to carry the claim. This is also why there is no separate
// baseline-floor knob: it would be this same constraint expressed twice, in a less
// legible unit, with a second thing to keep in sync whenever the multiplier moves.
func (s *Scorer) burst(tmpl *model.Template, now time.Time) (bool, string) {
	base, ok := s.baseline(tmpl, now)
	if !ok {
		return false, ""
	}

	n, rate := s.windowRate(tmpl.Recent, now)
	// A minimum-volume gate, not a trigger: without it a template that normally appears
	// once a minute would "burst" at 10x on the strength of two occurrences —
	// technically a spike, in practice two log lines. See the doc comment for why the
	// default sits where it does; TestRecordedNoiseDoesNotBurst carries the evidence and
	// TestFloodFloorIsExactlyPinned keeps the gate reachable.
	if n < s.cfg.BurstMinCount || rate < s.cfg.BurstMultiplier*base {
		return false, ""
	}
	return true, fmt.Sprintf("burst: %.1f/s vs baseline %.2f/s (%.0f×), %d in the last %s",
		rate, base, rate/base, n, s.cfg.BurstWindow)
}

// windowRate estimates a template's current rate from its recent-occurrence ring,
// returning the occurrences observed in the burst window and the rate they imply.
//
// The subtlety is that Recent is a bounded sample. Above roughly RecentCap/window
// occurrences per second the ring no longer spans the whole window, and dividing by
// the whole window would understate the rate — by exactly the factor that would hide a
// genuine spike on an already-busy template. So when the ring is saturated inside the
// window, the rate is measured over the span it actually covers, which is the true
// instantaneous rate rather than an average diluted by history we no longer have.
//
// This is also what makes the steady-state guarantee hold at ANY rate: a template
// running flat out at ten thousand lines a second measures ten thousand a second,
// matches its own baseline, and says nothing.
func (s *Scorer) windowRate(recent []time.Time, now time.Time) (int, float64) {
	n := countSince(recent, now.Add(-s.cfg.BurstWindow))
	if n == 0 {
		return 0, 0
	}

	seconds := s.cfg.BurstWindow.Seconds()
	if n == len(recent) && len(recent) == model.RecentCap {
		oldest := recent[len(recent)-n]
		// A floor on the span keeps a same-instant clump from dividing by zero; it is
		// far below any real log cadence, so it never rounds a genuine rate down.
		if span := now.Sub(oldest).Seconds(); span < seconds {
			seconds = max(span, 1e-6)
		}
	}
	return n, float64(n) / seconds
}

// baseline returns the template's established rate in occurrences/sec, and whether it
// has one at all. A template earns a baseline only once it is old enough and frequent
// enough for its average rate to mean something.
//
// The rate is half-life-weighted (issue #37): DecayedCount divided by the decayed
// exposure since FirstSeen, tau*(1-e^(-age/tau)) with tau = BaselineHalfLife/ln 2. A
// template at a constant rate measures that rate at any age, and for age much shorter
// than the half-life the formula IS Count/age, the lifetime average it replaces: a young
// template is scored exactly as before, and only one older than about a half-life
// differs. What differs is what the lifetime average got wrong: rate history fades, so a
// template that was chatty and went quiet can burst again, and one that was rare and
// became steady is no longer burst-prone forever. BaselineHalfLife 0 restores Count/age.
func (s *Scorer) baseline(tmpl *model.Template, now time.Time) (float64, bool) {
	age := now.Sub(tmpl.FirstSeen)
	if age < s.cfg.BaselineMinAge || age <= 0 || tmpl.Count < s.cfg.BaselineMinCount {
		return 0, false
	}
	rate := float64(tmpl.Count) / age.Seconds()
	if tau := s.tau(); tau > 0 {
		// -Expm1 keeps the exposure exact while age is a sliver of tau, which is where
		// it must agree with Count/age.
		rate = tmpl.DecayedCount / (tau * -math.Expm1(-age.Seconds()/tau))
	}
	if rate <= 0 {
		return 0, false
	}
	return rate, true
}

// remember folds this occurrence into the template's half-life-weighted count, decaying
// what was there by the time since it was last advanced. A backwards step in time (a
// replay's source clock can take one) decays nothing rather than growing the count.
func (s *Scorer) remember(tmpl *model.Template, now time.Time) {
	tau := s.tau()
	if tau <= 0 {
		return
	}
	if dt := now.Sub(tmpl.DecayedAt); !tmpl.DecayedAt.IsZero() && dt > 0 {
		tmpl.DecayedCount *= math.Exp(-dt.Seconds() / tau)
	}
	if now.After(tmpl.DecayedAt) {
		tmpl.DecayedAt = now
	}
	tmpl.DecayedCount++
}

// tau is the decay's time constant in seconds (the half-life over ln 2), or 0 when the
// baseline is the lifetime average.
func (s *Scorer) tau() float64 {
	return s.cfg.BaselineHalfLife.Seconds() / math.Ln2
}

// severity is the additive weight of the line's stream and level, capped at
// SeverityMax. Plenty of well-behaved programs log routine chatter to stderr, and
// plenty log routine ERRORs, so the default weights put "stderr + ERROR" just below
// the threshold: severity raises the score, it does not trigger on its own. The one
// exception is a fatal-class level, which is worth interrupting for by itself.
func (s *Scorer) severity(line model.LogLine) (float64, []string) {
	var (
		total   float64
		reasons []string
	)
	if line.Stream == model.Stderr && s.cfg.Weights.Stderr > 0 {
		total += s.cfg.Weights.Stderr
		reasons = append(reasons, "stderr")
	}
	if w := s.levelWeight(line.Level); w > 0 {
		total += w
		reasons = append(reasons, "level "+strings.ToUpper(line.Level))
	}
	if limit := s.cfg.Weights.SeverityMax; limit > 0 && total > limit {
		total = limit
	}
	return total, reasons
}

// grid is the resolution a score is kept at: nine decimal places, far finer than any weight
// anyone writes (the defaults have two).
const grid = 1e9

// gridSpan is where the grid stops being exact: below it, x*grid rounds to an integer a float64
// holds exactly.
const gridSpan = (1 << 53) / grid

// decimalSum rounds a sum of weights onto the grid, so a score is the decimal sum of its weights
// and not the float64 one: 0.3 + 0.6 is 0.9, not 0.8999999999999999.
//
// For weights with at most nine decimal places the result is exactly strconv.ParseFloat of the
// decimal sum. The sum is at most four weights and three additions, so its error is below
// 5*2^-53 of the weights' total, and the multiply adds no more than that. That is under half a
// step of the grid while the weights total less than about 900,000. The rounded k is then exact,
// and k/grid is a correctly rounded division, which is what ParseFloat returns.
//
// The SeverityMax cap needs no rounding of its own. A subtotal whose decimal value is above or
// below the cap is at least a grid step from it and lands on the right side; one that equals it
// is within the error either way and rounds to the same total.
//
// A sum too large for nine places, or infinite, is left as it is: there the grid is not exact, and
// past about 1.8e299 x*grid overflows to +Inf, which the export cannot write.
func decimalSum(x float64) float64 {
	if math.Abs(x) >= gridSpan {
		return x
	}
	return math.Round(x*grid) / grid
}

// levelWeight maps a canonical level (see pipeline.Normalize) to its weight. DEBUG,
// INFO, and TRACE carry none.
func (s *Scorer) levelWeight(level string) float64 {
	switch strings.ToUpper(level) {
	case "FATAL", "PANIC":
		return s.cfg.Weights.Fatal
	case "ERROR", "CRITICAL":
		return s.cfg.Weights.Error
	case "WARN":
		return s.cfg.Weights.Warn
	}
	return 0
}

// decide applies the three gates: over threshold, not already explained, and allowed
// by the global rate limiter. The order is load-bearing — an already-explained
// template must not spend a token it has no use for.
//
// The threshold is INCLUSIVE, as RDI §6 specifies: score >= threshold escalates. That
// is not a detail — the weights are calibrated against it, and a fatal-class line
// scores exactly 1.00 against a threshold of exactly 1.00. Flip this to a strict
// comparison and a crash goes silent. TestThresholdIsInclusive pins it.
//
// total is the canonical score, the decimal sum of the weights (see decimalSum), so a
// threshold equal to a summed score fires on it: --threshold 0.9 escalates stderr +
// ERROR. The threshold itself is not rounded. It is one parsed decimal, correctly
// rounded like the score, and rounding is monotone: a score at or above it in decimal
// is at or above it here, and one below it by at least the grid's step stays below.
// Rounding it would move a deliberately finer threshold onto the grid.
//
// Everything that fails a gate is counted, never dropped from the data: it still
// flows to the stream and the aggregated view, it just does not interrupt anyone.
func (s *Scorer) decide(tmpl *model.Template, total float64, now time.Time) bool {
	if total < s.cfg.Threshold {
		return false
	}
	if s.cache.Hit(tmpl.Hash, now) {
		s.stats.Cached++
		return false
	}
	if !s.rl.Allow(now) {
		s.stats.Suppressed++
		return false
	}
	s.cache.Mark(tmpl.Hash, now)
	s.stats.Escalated++
	return true
}

// emit hands the escalation to the LLM stage without ever blocking on it, reporting
// whether it got there. A full channel means the model is slower than the anomalies are
// arriving; dropping is the only acceptable answer, because the alternative is ingestion
// stalling behind an LLM.
func (s *Scorer) emit(line model.LogLine, tmpl *model.Template, res Result) bool {
	if s.out == nil {
		return false
	}
	req := EscalationRequest{
		Trigger: line,
		Context: s.ring.Lines(),
		Pattern: tmpl.Pattern,
		Hash:    tmpl.Hash,
		Flag:    res.Flag,
		Count:   tmpl.Count,
		Score:   res.Score,
		Reasons: res.Reasons,

		EarliestLineTime: tmpl.EarliestLineTime,
	}
	select {
	case s.out <- req:
		return true
	default:
		s.stats.Dropped++
		return false
	}
}

// countSince counts the occurrences at or after cutoff. Recent is append-ordered, so
// the scan runs backwards from the newest and stops at the window's edge — the whole
// ring is only walked when the whole ring is inside the window, which is exactly the
// case where the answer is a burst anyway.
func countSince(recent []time.Time, cutoff time.Time) int {
	n := 0
	for i := len(recent) - 1; i >= 0; i-- {
		if recent[i].Before(cutoff) {
			break
		}
		n++
	}
	return n
}
