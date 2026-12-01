// SPDX-License-Identifier: Apache-2.0

package score

import (
	"fmt"
	"math/big"
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"
	"time"
)

// decimalWeights are a scoring config's weights as the user writes them: decimal strings. The
// oracle below sums these exactly; the scorer gets what strconv.ParseFloat makes of them, which
// is what the flag and YAML paths hand it.
type decimalWeights struct {
	novelty, burst, stderr, warn, errorLevel, fatal, severityMax string
}

// sumRow is one combination of the signals a score can add up: novel or known, bursting or not,
// stdout or stderr, and the level.
type sumRow struct {
	novel, burst, stderr bool
	level                string // "", WARN, ERROR or FATAL
}

func (r sumRow) String() string {
	return fmt.Sprintf("novel=%v burst=%v stderr=%v level=%q", r.novel, r.burst, r.stderr, r.level)
}

// sumRows is every combination: 2 x 2 x 2 x 4.
func sumRows() []sumRow {
	var rows []sumRow
	for _, novel := range []bool{false, true} {
		for _, burst := range []bool{false, true} {
			for _, se := range []bool{false, true} {
				for _, lv := range []string{"", "WARN", "ERROR", "FATAL"} {
					rows = append(rows, sumRow{novel, burst, se, lv})
				}
			}
		}
	}
	return rows
}

// rat parses a decimal string exactly.
func rat(t *testing.T, s string) *big.Rat {
	t.Helper()
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		t.Fatalf("not a decimal: %q", s)
	}
	return r
}

// float parses a decimal string the way the config paths do.
func float(t *testing.T, s string) float64 {
	t.Helper()
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// exactSum is the oracle: the row's score in exact decimal arithmetic, under the same rules as
// Evaluate — stderr and a level count only with a positive weight, a positive SeverityMax caps
// their sum, and novelty and burst add on top.
func exactSum(t *testing.T, w decimalWeights, r sumRow) *big.Rat {
	t.Helper()
	zero := new(big.Rat)
	sev := new(big.Rat)
	if r.stderr {
		if s := rat(t, w.stderr); s.Cmp(zero) > 0 {
			sev.Add(sev, s)
		}
	}
	lw := map[string]string{"WARN": w.warn, "ERROR": w.errorLevel, "FATAL": w.fatal}[r.level]
	if lw != "" {
		if l := rat(t, lw); l.Cmp(zero) > 0 {
			sev.Add(sev, l)
		}
	}
	if limit := rat(t, w.severityMax); limit.Cmp(zero) > 0 && sev.Cmp(limit) > 0 {
		sev = limit
	}
	total := new(big.Rat)
	if r.novel {
		total.Add(total, rat(t, w.novelty))
	}
	if r.burst {
		total.Add(total, rat(t, w.burst))
	}
	return total.Add(total, sev)
}

// sumConfig is matrixConfig with the given weights and threshold: the cache and the rate limiter
// are out of the way, so the row measures the score and the threshold and nothing else.
func sumConfig(t *testing.T, w decimalWeights, threshold string) Config {
	t.Helper()
	cfg := matrixConfig()
	cfg.Threshold = float(t, threshold)
	cfg.Weights = Weights{
		Novelty: float(t, w.novelty), Burst: float(t, w.burst),
		Stderr: float(t, w.stderr), Warn: float(t, w.warn), Error: float(t, w.errorLevel), Fatal: float(t, w.fatal),
		SeverityMax: float(t, w.severityMax),
	}
	return cfg
}

// scoreRow drives Evaluate to the row's combination and returns the result for the line that
// has it. A known template is the second occurrence, a second after the first. A burst is a
// baseline of 300 lines two seconds apart and then ten a second, as in runBurst; for a burst
// that is also novel the cooloff is 50ms, so the line that bursts is novel again too (at the
// default cooloff the two cannot meet: TestNoveltyAndBurstDoNotCoOccur).
func scoreRow(t *testing.T, cfg Config, r sumRow) Result {
	t.Helper()
	l := line("cart <NUM> rejected by the pricing service")
	if r.stderr {
		l = stderr(l)
	}
	if r.level != "" {
		l = level(l, r.level)
	}

	var res Result
	switch {
	case !r.burst:
		f := newFixture(t, cfg, nil)
		res = f.feed(l, t0)
		if !r.novel {
			res = f.feed(l, t0.Add(time.Second))
		}
	default:
		if r.novel {
			cfg.Cooloff = 50 * time.Millisecond
		}
		f := newFixture(t, cfg, nil)
		last := f.repeat(l, t0, 300, 2*time.Second)
		for i := range 60 {
			res = f.feed(l, last.Add(time.Duration(i+1)*100*time.Millisecond))
			if hasReason(res.Reasons, "burst") {
				break
			}
		}
	}
	if hasReason(res.Reasons, "novel template") != r.novel || hasReason(res.Reasons, "burst") != r.burst {
		t.Fatalf("setup: %v did not produce its combination: reasons %v", r, res.Reasons)
	}
	return res
}

// checkSum scores one row against one threshold and reports a score that is not exactly the
// decimal sum converted once, or a decision that is not the exact comparison.
func checkSum(t *testing.T, w decimalWeights, r sumRow, threshold string) bool {
	t.Helper()
	sum := exactSum(t, w, r)
	want, _ := sum.Float64()
	res := scoreRow(t, sumConfig(t, w, threshold), r)
	ok := true
	if res.Score != want {
		t.Errorf("%v, weights %+v: score = %v, want exactly %v (the decimal sum %s)",
			r, w, res.Score, want, sum.FloatString(9))
		ok = false
	}
	if fire := sum.Cmp(rat(t, threshold)) >= 0; res.Escalate != fire {
		t.Errorf("%v, weights %+v: Escalate = %v at threshold %s, want %v (the decimal sum %s)",
			r, w, res.Escalate, threshold, fire, sum.FloatString(9))
		ok = false
	}
	return ok
}

// TestScoreIsTheDecimalSumOfTheDefaults: with the default weights, every combination scores
// exactly the decimal sum the README's table states, and a threshold set to that sum fires.
func TestScoreIsTheDecimalSumOfTheDefaults(t *testing.T) {
	w := decimalWeights{"0.45", "1", "0.3", "0.2", "0.6", "1", "1"}
	if got := sumConfig(t, w, "1"); got.Weights != Defaults().Weights || got.Threshold != Defaults().Threshold {
		t.Fatalf("the decimal weights %+v are not the defaults %+v", w, Defaults().Weights)
	}
	for _, r := range sumRows() {
		checkSum(t, w, r, "1")
		if sum := exactSum(t, w, r); sum.Sign() > 0 {
			checkSum(t, w, r, sum.FloatString(9))
		}
	}
}

// randomDecimal is a weight a user might write: 0, 1 or 2 before the point and up to nine
// places after it.
func randomDecimal(rng *rand.Rand) string {
	s := strconv.Itoa(rng.IntN(3))
	if k := rng.IntN(10); k > 0 {
		var b strings.Builder
		for range k {
			b.WriteByte(byte('0' + rng.IntN(10)))
		}
		s += "." + b.String()
	}
	return s
}

// TestScoreIsTheDecimalSumOfAnyWeights is the same property for weights with up to nine decimal
// places, seeded so a failure reproduces. Half the rows set the threshold to the row's own sum,
// the inclusive edge; a row whose sum is 0 keeps the default threshold, since Validate refuses a
// threshold of 0.
func TestScoreIsTheDecimalSumOfAnyWeights(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	weight := func() string {
		if rng.IntN(8) == 0 {
			return "0"
		}
		return randomDecimal(rng)
	}
	failures := 0
	for range 64 {
		w := decimalWeights{weight(), weight(), weight(), weight(), weight(), weight(), weight()}
		for _, r := range sumRows() {
			threshold := "1"
			if sum := exactSum(t, w, r); rng.IntN(2) == 0 && sum.Sign() > 0 {
				threshold = sum.FloatString(9)
			}
			if !checkSum(t, w, r, threshold) {
				failures++
			}
			if failures >= 10 {
				t.Fatal("stopping after 10 failing rows")
			}
		}
	}
}

// TestScoreTooLargeForTheGridIsLeftAlone: a sum with no room for nine decimal places is not
// rounded. Rounding 1e300 would overflow x*grid to +Inf, a score the export cannot write.
func TestScoreTooLargeForTheGridIsLeftAlone(t *testing.T) {
	cfg := matrixConfig()
	cfg.Weights.Novelty = 1e300
	f := newFixture(t, cfg, nil)

	if res := f.feed(line("cart <NUM> rejected by the pricing service"), t0); res.Score != 1e300 {
		t.Errorf("a novelty weight of 1e300 scored %v, want it unchanged", res.Score)
	}
}
