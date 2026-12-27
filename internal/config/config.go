// SPDX-License-Identifier: Apache-2.0

// Package config loads logscry configuration from flags, an optional YAML file,
// and the environment (secrets only, e.g. LOGSCRY_API_KEY).
//
// Precedence is defaults < file < explicitly-set flags. "Explicitly set" is the
// subtle part: a flag left alone must not shadow the config file with its own
// default, so the file is applied first and only the flags the user actually typed
// are replayed over it (see Load).
package config

import (
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/maxie7/logscry/internal/llm"
	"github.com/maxie7/logscry/internal/score"
)

// apiKeyEnv is the only secret logscry reads, and it is env-only — never a flag,
// never the config file, so it cannot end up in a shell history or a commit.
const apiKeyEnv = "LOGSCRY_API_KEY"

// Docker selects which containers to follow.
type Docker struct {
	All       bool     `yaml:"all"`
	NameRegex string   `yaml:"name"`
	Labels    []string `yaml:"label"` // k=v, AND-combined
	Tail      string   `yaml:"tail"`  // trailing lines fetched per container on attach
}

// Journald selects what to follow in the systemd journal.
type Journald struct {
	Enabled  bool     `yaml:"enabled"`
	Units    []string `yaml:"unit"`     // -u, OR-combined
	Priority int      `yaml:"priority"` // 0..7; 7 (the default) shows everything
}

// Validate rejects a priority outside syslog's 0..7. Out of range is not a stricter or
// looser filter, it is a journalctl invocation that fails at startup — better caught
// here, next to the flag that set it.
func (j Journald) Validate() error {
	if j.Priority < 0 || j.Priority > 7 {
		return fmt.Errorf("priority must be between 0 (emerg) and 7 (debug), got %d", j.Priority)
	}
	return nil
}

// Group tunes multi-line coalescing: continuation lines (stack-trace frames, goroutine
// dumps, indented output) are folded into the preceding logical line before templating,
// so a traceback becomes one event instead of one template per frame.
type Group struct {
	// Timeout is the idle flush. A buffered multi-line event is emitted this long after
	// its last line even if no header follows, so ingestion keeps bounded latency and a
	// partial event is never held forever. Zero disables coalescing (lines pass through).
	Timeout time.Duration `yaml:"timeout"`
}

// Validate rejects a negative timeout. Zero is allowed and means coalescing is off.
func (g Group) Validate() error {
	if g.Timeout < 0 {
		return fmt.Errorf("group timeout must not be negative")
	}
	return nil
}

// Config is the fully-resolved runtime configuration.
type Config struct {
	// Version is set by --version. It short-circuits Load (see below), so it never comes
	// from the file and is never validated — asking for the version must work even when
	// the config is missing or invalid.
	Version bool `yaml:"-"`

	// Sources / mode.
	Plain bool `yaml:"plain"`
	// ExplainDryRun surfaces escalations instead of sending them to a model. It is how
	// the scoring thresholds get calibrated, and it is the CI mode: with it set, no LLM
	// stage is built at all, so no request can be made (see main.startLLM).
	ExplainDryRun bool `yaml:"explain_dry_run"`

	// Export is the path to append flagged anomalies to, one JSON object per line. Empty
	// (the default) disables it and no file is opened at all. A flat top-level key rather
	// than a block: the sections below each hold a set of knobs, and this is one path.
	Export string `yaml:"export"`

	Score    score.Config `yaml:"score"`
	Docker   Docker       `yaml:"docker"`
	Journald Journald     `yaml:"journald"`
	Group    Group        `yaml:"group"`
	LLM      llm.Config   `yaml:"llm"`

	// Argv is the subprocess to run, i.e. everything after "--". Not configurable
	// from the file: it is positional by nature.
	Argv []string `yaml:"-"`

	// Replay is a `journalctl -o json` capture to play back on its own clock instead of
	// following a live source (--replay, issue #35). ReplaySpeed is a multiple of real time,
	// 0 meaning as fast as possible (--replay-speed max, the default).
	//
	// Flag-only, like Argv: a config file that silently turned every run into a replay would
	// be a trap.
	Replay      string  `yaml:"-"`
	ReplaySpeed float64 `yaml:"-"`

	// Demo runs the built-in demo stream as the only source (--demo, issue #191). Flag-only for
	// the same reason.
	Demo bool `yaml:"-"`
}

// errReplayNeedsDryRun is the one line a replay without dry-run gets. Replay is a
// calibration instrument: it runs the scorer, never a model, and --explain-dry-run is the
// mode that builds no backend at all — so requiring it inherits M4's cost guarantee by
// construction instead of re-proving it for a clock that can run at 1000×.
var errReplayNeedsDryRun = errors.New("--replay requires --explain-dry-run: replay runs the scorer, not a model")

// validateReplay checks a replay against the RESOLVED configuration — the same fields the
// LLM stage and the sources are built from, never the flags that happened to set them. So
// dry-run enabled in the config file satisfies it, and a guard and the mechanism it guards
// cannot disagree about what was asked for.
func (c Config) validateReplay() error {
	if c.Replay == "" {
		return nil
	}
	if !c.ExplainDryRun {
		return errReplayNeedsDryRun
	}
	if live := c.liveSources(); len(live) > 0 {
		return fmt.Errorf("--replay cannot be combined with %s: a replay is one capture on its own clock, "+
			"and a live source would put a second clock into the same run", strings.Join(live, ", "))
	}
	return nil
}

// validateDemo checks the demo against the resolved configuration, as validateReplay does.
func (c Config) validateDemo() error {
	if !c.Demo {
		return nil
	}
	others := c.liveSources()
	if c.Replay != "" {
		others = append(others, "--replay")
	}
	if len(others) > 0 {
		return fmt.Errorf("--demo cannot be combined with %s: the demo is a built-in stream, "+
			"and it runs as the only source", strings.Join(others, ", "))
	}
	return nil
}

// liveSources names the live sources the resolved configuration asks for, stdin aside: it is read
// only when there is no other source.
func (c Config) liveSources() []string {
	var live []string
	if len(c.Argv) > 0 {
		live = append(live, "a subprocess (--)")
	}
	if c.Docker.All || c.Docker.NameRegex != "" || len(c.Docker.Labels) > 0 {
		live = append(live, "--docker-*")
	}
	if c.Journald.Enabled || len(c.Journald.Units) > 0 {
		live = append(live, "--journald")
	}
	return live
}

// normalizeAnonymizeSuffixes reads each configured bare-host suffix without its dots, on the
// RESOLVED value, so the config file's anonymize_suffixes is held to the same rule as the flag.
//
// The anonymizer splices a suffix into its bare-host rule as written, after a literal dot.
// docs/anonymization.md spells the built-ins `.internal`, so `.acme` is the natural way to write
// one, and it became "db..acme": it never matched, and every host on it was sent with no warning. A
// trailing dot matched only before a word character. Both mean "acme", and are read as that (#105).
//
// An empty suffix, or one that is only dots, is refused: spliced in, it was an empty alternative,
// and the rule masked every dotted prefix ("java.lang.X" reached the model as "<HOST_1>X"). Case
// is left alone, because the rule is case-insensitive.
func (c *Config) normalizeAnonymizeSuffixes() error {
	if len(c.LLM.AnonymizeSuffixes) == 0 {
		return nil
	}
	out := make([]string, len(c.LLM.AnonymizeSuffixes))
	for i, s := range c.LLM.AnonymizeSuffixes {
		out[i] = strings.Trim(s, ".")
		if out[i] == "" {
			return fmt.Errorf("--llm-anonymize-suffix (llm.anonymize_suffixes) %q: a suffix must name at least one label", s)
		}
	}
	c.LLM.AnonymizeSuffixes = out
	return nil
}

// parseReplaySpeed reads --replay-speed: "max" for no pacing (0), or a positive multiple of
// real time with an optional trailing x ("1", "1x", "10x", "0.5").
func parseReplaySpeed(s string) (float64, error) {
	v := strings.ToLower(strings.TrimSpace(s))
	if v == "max" {
		return 0, nil
	}
	n, err := strconv.ParseFloat(strings.TrimSuffix(v, "x"), 64)
	if err != nil || n <= 0 || math.IsInf(n, 0) || math.IsNaN(n) {
		return 0, fmt.Errorf("--replay-speed %q: want max, or a positive multiple of real time such as 1x or 10x", s)
	}
	return n, nil
}

// Defaults returns the zero-config configuration: quiet scoring, no Docker, and a
// local Ollama. Each section owns its own defaults table, so there is one place to tune.
func Defaults() Config {
	return Config{
		Score:    score.Defaults(),
		Docker:   Docker{Tail: "100"},
		Journald: Journald{Priority: 7},
		Group:    Group{Timeout: 200 * time.Millisecond},
		LLM:      llm.Defaults(),
	}
}

// Load resolves configuration from args, an optional --config YAML file, and the
// environment.
func Load(args []string) (Config, error) {
	// Split at the first "--" before flag parsing: the stdlib flag package's own
	// "--" handling is ambiguous with a bare `logscry ./app`, and we require an
	// explicit "--" to treat trailing args as a subprocess.
	flagArgs, argv := splitArgs(args)

	cfg := Defaults()
	fs := flag.NewFlagSet("logscry", flag.ContinueOnError)
	// --config and --version are meta-flags controlling Load's flow rather than runtime
	// tuning, so they are registered here instead of the binder — but on the same flag
	// set, so -h still lists them alongside everything else.
	path := fs.String("config", "", "path to a logscry.yaml config file")
	showVersion := fs.Bool("version", false, "print version and exit")
	// --replay, --replay-speed and --demo are flag-only for the same reason "--" is: a mode of THIS
	// invocation, never a setting a config file should be able to switch on.
	replay := fs.String("replay", "",
		"replay a `journalctl -o json` capture on its own clock (requires --explain-dry-run)")
	replaySpeed := fs.String("replay-speed", "max",
		"replay pacing: max, or a multiple of real time such as 1x or 10x")
	demo := fs.Bool("demo", false,
		"run the built-in demo stream as the only source: routine traffic and one real fault about 17s in")
	b := bind(fs, cfg)

	if err := fs.Parse(flagArgs); err != nil {
		return Config{}, err
	}

	// --version wins before anything can fail: no file is read and nothing is validated,
	// so `logscry --version` reports the version even with a missing or broken config.
	if *showVersion {
		cfg.Version = true
		return cfg, nil
	}

	if *path != "" {
		if err := loadFile(*path, &cfg); err != nil {
			return Config{}, err
		}
	}
	// Replay only the flags the user actually typed, so they win over the file while
	// the ones left alone leave it standing.
	fs.Visit(func(f *flag.Flag) {
		if apply, ok := b[f.Name]; ok {
			apply(&cfg)
		}
	})

	cfg.LLM.APIKey = os.Getenv(apiKeyEnv)
	cfg.Argv = argv
	cfg.Demo = *demo
	cfg.Replay = *replay
	speed, err := parseReplaySpeed(*replaySpeed)
	if err != nil {
		return Config{}, err
	}
	cfg.ReplaySpeed = speed
	if err := cfg.normalizeAnonymizeSuffixes(); err != nil {
		return Config{}, err
	}

	if err := cfg.Score.Validate(); err != nil {
		return Config{}, fmt.Errorf("score config: %w", err)
	}
	if err := cfg.LLM.Validate(); err != nil {
		return Config{}, fmt.Errorf("llm config: %w", err)
	}
	if err := cfg.Group.Validate(); err != nil {
		return Config{}, fmt.Errorf("group config: %w", err)
	}
	if err := cfg.Journald.Validate(); err != nil {
		return Config{}, fmt.Errorf("journald config: %w", err)
	}
	// Before validateReplay, so --demo beside --replay is told about the conflict, not about dry-run.
	if err := cfg.validateDemo(); err != nil {
		return Config{}, err
	}
	if err := cfg.validateReplay(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// loadFile decodes path over cfg, which already holds the defaults: keys absent from
// the document simply keep them. Unknown keys are an error rather than a shrug — a
// typo in a tuning file must not silently leave the tool at a default the user
// believes they changed.
func loadFile(path string, cfg *Config) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("config file: %w", err)
	}
	defer func() { _ = f.Close() }()

	dec := yaml.NewDecoder(f)
	dec.KnownFields(true)
	if err := dec.Decode(cfg); err != nil {
		return fmt.Errorf("config file %s: %w", path, err)
	}
	return nil
}

// applyFunc copies one parsed flag value into the resolved config.
type applyFunc func(*Config)

// bind registers every flag against the field it overrides, so that the flag's
// default, its usage text, and the assignment that applies it all live on one line.
// It returns the appliers keyed by flag name, for Load to replay over the file.
//
// def carries the defaults, which double as the flag defaults shown in -h.
func bind(fs *flag.FlagSet, def Config) map[string]applyFunc {
	b := binder{fs: fs, apply: make(map[string]applyFunc)}

	b.boolVar("plain", def.Plain, "plain line output instead of the TUI",
		func(c *Config) *bool { return &c.Plain })
	b.boolVar("explain-dry-run", def.ExplainDryRun,
		"show what would be escalated instead of calling the LLM (threshold calibration)",
		func(c *Config) *bool { return &c.ExplainDryRun })
	b.stringVar("export", def.Export,
		"append one JSON object per flagged anomaly to this file (JSONL; empty disables)",
		func(c *Config) *string { return &c.Export })

	// Scoring: the threshold and the weights.
	s := def.Score
	b.floatVar("threshold", s.Threshold, "escalate at or above this score",
		func(c *Config) *float64 { return &c.Score.Threshold })
	b.floatVar("weight-novelty", s.Weights.Novelty,
		"score weight of a novel template (a booster: below the threshold, so new alone stays quiet)",
		func(c *Config) *float64 { return &c.Score.Weights.Novelty })
	b.floatVar("weight-burst", s.Weights.Burst, "score weight of a burst",
		func(c *Config) *float64 { return &c.Score.Weights.Burst })
	b.floatVar("weight-stderr", s.Weights.Stderr, "score weight of a line on stderr",
		func(c *Config) *float64 { return &c.Score.Weights.Stderr })
	b.floatVar("weight-warn", s.Weights.Warn, "score weight of level WARN",
		func(c *Config) *float64 { return &c.Score.Weights.Warn })
	b.floatVar("weight-error", s.Weights.Error, "score weight of level ERROR/CRITICAL",
		func(c *Config) *float64 { return &c.Score.Weights.Error })
	b.floatVar("weight-fatal", s.Weights.Fatal, "score weight of level FATAL/PANIC",
		func(c *Config) *float64 { return &c.Score.Weights.Fatal })
	b.floatVar("severity-max", s.Weights.SeverityMax, "cap on the summed severity weight",
		func(c *Config) *float64 { return &c.Score.Weights.SeverityMax })

	// Scoring: novelty.
	b.durationVar("cooloff", s.Cooloff, "a template unseen for longer than this is novel again",
		func(c *Config) *time.Duration { return &c.Score.Cooloff })
	b.durationVar("warmup", s.Warmup, "mute novelty for this long at startup",
		func(c *Config) *time.Duration { return &c.Score.Warmup })
	b.intVar("warmup-lines", s.WarmupLines, "mute novelty until this many lines have been seen",
		func(c *Config) *int { return &c.Score.WarmupLines })

	// Scoring: burst.
	b.durationVar("burst-window", s.BurstWindow, "sliding window the burst rate is measured over",
		func(c *Config) *time.Duration { return &c.Score.BurstWindow })
	b.floatVar("burst-multiplier", s.BurstMultiplier, "burst when the rate exceeds this many times the template's own baseline",
		func(c *Config) *float64 { return &c.Score.BurstMultiplier })
	b.intVar("burst-min-count", s.BurstMinCount, "never call fewer than this many occurrences in the window a burst, however far above baseline the rate is",
		func(c *Config) *int { return &c.Score.BurstMinCount })
	b.durationVar("baseline-min-age", s.BaselineMinAge, "a template has no baseline until it is this old",
		func(c *Config) *time.Duration { return &c.Score.BaselineMinAge })
	b.intVar("baseline-min-count", s.BaselineMinCount, "a template has no baseline until seen this many times",
		func(c *Config) *int { return &c.Score.BaselineMinCount })
	b.durationVar("baseline-half-life", s.BaselineHalfLife, "a template's baseline counts an occurrence half as much after this long (0: lifetime average, never forgets)",
		func(c *Config) *time.Duration { return &c.Score.BaselineHalfLife })

	// Scoring: gates and context.
	b.intVar("rate-limit", s.RatePerMin, "global cap on LLM calls per minute",
		func(c *Config) *int { return &c.Score.RatePerMin })
	b.durationVar("cache-ttl", s.CacheTTL, "how long an explained template stays quiet",
		func(c *Config) *time.Duration { return &c.Score.CacheTTL })
	b.intVar("context-lines", s.ContextLines, "recent lines carried with an escalation",
		func(c *Config) *int { return &c.Score.ContextLines })

	// Docker selection.
	b.boolVar("docker-all", def.Docker.All, "follow logs from all Docker containers",
		func(c *Config) *bool { return &c.Docker.All })
	b.stringVar("docker-name", def.Docker.NameRegex, "follow Docker containers whose name matches this regexp",
		func(c *Config) *string { return &c.Docker.NameRegex })
	b.stringVar("docker-tail", def.Docker.Tail, "number of trailing log lines to fetch per container on first attach",
		func(c *Config) *string { return &c.Docker.Tail })
	b.listVar("docker-label", "follow Docker containers with this k=v label (repeatable, AND-combined)",
		func(c *Config) *[]string { return &c.Docker.Labels })

	// journald selection (Linux only: it drives journalctl, see internal/ingest).
	b.boolVar("journald", def.Journald.Enabled, "follow the systemd journal",
		func(c *Config) *bool { return &c.Journald.Enabled })
	b.listVar("journald-unit", "follow this systemd unit (repeatable, OR-combined); implies --journald",
		func(c *Config) *[]string { return &c.Journald.Units })
	b.intVar("journald-priority", def.Journald.Priority,
		"journald priority floor: 0 emerg .. 7 debug (7 shows everything)",
		func(c *Config) *int { return &c.Journald.Priority })

	// Multi-line coalescing: fold stack traces / goroutine dumps into one event.
	b.durationVar("group-timeout", def.Group.Timeout,
		"idle flush for multi-line grouping; a buffered stack trace is emitted this long after its last line (0 disables grouping)",
		func(c *Config) *time.Duration { return &c.Group.Timeout })

	// LLM backend and worker pool. The API key is absent on purpose: it is env-only
	// (LOGSCRY_API_KEY), so it cannot end up in a shell history.
	l := def.LLM
	b.stringVar("llm-url", l.BaseURL, "OpenAI-compatible base URL (default: local Ollama)",
		func(c *Config) *string { return &c.LLM.BaseURL })
	b.stringVar("llm-model", l.Model, "model name to ask for explanations",
		func(c *Config) *string { return &c.LLM.Model })
	b.intVar("llm-workers", l.Workers, "LLM worker pool size",
		func(c *Config) *int { return &c.LLM.Workers })
	b.durationVar("llm-timeout", l.Timeout, "timeout for one LLM request attempt",
		func(c *Config) *time.Duration { return &c.LLM.Timeout })
	b.intVar("llm-max-tokens", l.MaxTokens, "cap on the tokens an explanation may use",
		func(c *Config) *int { return &c.LLM.MaxTokens })
	b.floatVar("llm-temperature", l.Temperature, "LLM sampling temperature (low: consistent, parseable output)",
		func(c *Config) *float64 { return &c.LLM.Temperature })
	b.boolVar("llm-json-mode", l.JSONMode, "ask the provider for a JSON object (disable for endpoints that reject response_format)",
		func(c *Config) *bool { return &c.LLM.JSONMode })
	b.boolVar("llm-stream", l.Stream,
		"stream the answer so card fields appear as the model completes them (default off)",
		func(c *Config) *bool { return &c.LLM.Stream })
	b.intVar("llm-retries", l.Retries, "extra attempts on a transient LLM failure (timeout, 429, 5xx)",
		func(c *Config) *int { return &c.LLM.Retries })
	b.boolVar("llm-anonymize", l.Anonymize,
		"mask sensitive values (IPs, emails, tokens, hostnames) before sending to the LLM (default off)",
		func(c *Config) *bool { return &c.LLM.Anonymize })
	b.listVar("llm-anonymize-suffix", "extra private hostname suffix to mask as a bare host (repeatable)",
		func(c *Config) *[]string { return &c.LLM.AnonymizeSuffixes })

	return b.apply
}

// binder is bind's scratch state: the flag set being filled, and the appliers built
// alongside it.
type binder struct {
	fs    *flag.FlagSet
	apply map[string]applyFunc
}

func (b binder) boolVar(name string, def bool, usage string, field func(*Config) *bool) {
	p := b.fs.Bool(name, def, usage)
	b.apply[name] = func(c *Config) { *field(c) = *p }
}

func (b binder) intVar(name string, def int, usage string, field func(*Config) *int) {
	p := b.fs.Int(name, def, usage)
	b.apply[name] = func(c *Config) { *field(c) = *p }
}

func (b binder) floatVar(name string, def float64, usage string, field func(*Config) *float64) {
	p := b.fs.Float64(name, def, usage)
	b.apply[name] = func(c *Config) { *field(c) = *p }
}

func (b binder) stringVar(name, def, usage string, field func(*Config) *string) {
	p := b.fs.String(name, def, usage)
	b.apply[name] = func(c *Config) { *field(c) = *p }
}

func (b binder) durationVar(name string, def time.Duration, usage string, field func(*Config) *time.Duration) {
	p := b.fs.Duration(name, def, usage)
	b.apply[name] = func(c *Config) { *field(c) = *p }
}

// listVar binds a repeatable flag. It has no default: repeating a flag appends, so a
// default value could only ever be prepended to what the user typed.
func (b binder) listVar(name, usage string, field func(*Config) *[]string) {
	var list stringList
	b.fs.Var(&list, name, usage)
	b.apply[name] = func(c *Config) { *field(c) = list }
}

// stringList is a repeatable string flag (e.g. --docker-label k=v --docker-label x=y).
type stringList []string

func (s *stringList) String() string     { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error { *s = append(*s, v); return nil }

// splitArgs partitions args at the first "--" separator: everything before is
// returned as flag args, everything after as the subprocess argv (nil when there is
// no separator).
func splitArgs(args []string) (flagArgs, argv []string) {
	for i, a := range args {
		if a == "--" {
			return args[:i], args[i+1:]
		}
	}
	return args, nil
}
