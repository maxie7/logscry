// SPDX-License-Identifier: Apache-2.0

package ingest_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/maxie7/logscry/internal/config"
	"github.com/maxie7/logscry/internal/export"
	"github.com/maxie7/logscry/internal/ingest"
	"github.com/maxie7/logscry/internal/model"
	"github.com/maxie7/logscry/internal/pipeline"
	"github.com/maxie7/logscry/internal/score"
)

// demoStart is when every virtual demo run begins.
var demoStart = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

// virtualDemo is the demo source on a clock that only its own waiting moves, ending after ticks
// ticks. It is used from the one goroutine that runs Lines, so it needs no lock.
func virtualDemo(ticks int) *ingest.DemoSource {
	now, done := demoStart, 0
	return ingest.NewDemoSourceAt(
		func() time.Time { return now },
		func(_ context.Context, d time.Duration) bool {
			now = now.Add(d)
			done++
			return done < ticks
		})
}

// runDemo runs ticks ticks of the demo through the coalescer, pipeline, scorer and export with the
// configuration `--demo --explain-dry-run` resolves to, all on the lines' own times. It returns
// every event and the export's records.
func runDemo(t *testing.T, ticks int) ([]pipeline.Event, []map[string]any) {
	t.Helper()
	cfg, err := config.Load([]string{"--demo", "--explain-dry-run"})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "anomalies.jsonl")
	exp, err := export.OpenBlocking(path)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	lines := make(chan model.LogLine, 1024)
	go func() {
		defer close(lines)
		if err := ingest.Run(ctx, []ingest.Source{virtualDemo(ticks)}, lines, nil); err != nil {
			t.Errorf("ingest: %v", err)
		}
	}()
	grouped := make(chan model.LogLine, 1024)
	go pipeline.CoalesceSourceTime(ctx, lines, grouped, cfg.Group.Timeout)
	events := make(chan pipeline.Event, 1024)
	go pipeline.Run(ctx, grouped, pipeline.Options{
		Events: events, Scorer: score.New(cfg.Score, nil), Export: exp, SourceTime: true,
	})
	var all []pipeline.Event
	for ev := range events {
		all = append(all, ev)
	}

	if err := exp.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var recs []map[string]any
	for line := range strings.Lines(string(b)) {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("export line does not parse: %v\n%s", err, line)
		}
		recs = append(recs, rec)
	}
	return all, recs
}

// TestDemoEscalatesOnlyTheFault is the demo's promise under the default configuration: the worker's
// FATAL escalates, once, 17 s in, and nothing else does. Two minutes takes it past the warmup, two
// hours past the cooloff, the baseline's minimum age and the explanation cache's TTL.
func TestDemoEscalatesOnlyTheFault(t *testing.T) {
	for _, ticks := range []int{120, 7200} {
		t.Run(strconv.Itoa(ticks)+" ticks", func(t *testing.T) {
			events, recs := runDemo(t, ticks)
			if want := 2*ticks + ticks/6 + 1; len(events) != want {
				t.Errorf("%d events, want %d", len(events), want)
			}

			var flagged []pipeline.Event
			for _, ev := range events {
				if ev.Escalate {
					flagged = append(flagged, ev)
				}
			}
			if len(flagged) != 1 {
				t.Fatalf("%d escalations, want 1: %+v", len(flagged), flagged)
			}
			ev := flagged[0]
			if ev.Line.Source != "demo:worker" || ev.Line.Level != "FATAL" || ev.Line.Stream != model.Stderr {
				t.Errorf("escalated %s %s on stream %d, want demo:worker FATAL on stderr", ev.Line.Source, ev.Line.Level, ev.Line.Stream)
			}
			// Tick 18 is 17 s in, and grouping releases a line its idle timeout later.
			if at, want := ev.LastSeen.Sub(demoStart), 17*time.Second+groupTimeout; at != want {
				t.Errorf("escalated at %v, want %v", at, want)
			}
			if want := []string{"stderr", "level FATAL"}; ev.Score != 1 || !slices.Equal(ev.Reasons, want) {
				t.Errorf("score %v for %q, want 1 for %q", ev.Score, ev.Reasons, want)
			}
			if len(recs) != 1 || recs[0]["kind"] != "would_escalate" || recs[0]["source"] != "demo:worker" {
				t.Errorf("export = %v, want one would_escalate from demo:worker", recs)
			}
		})
	}
}

// TestDemoMatchesTheScripts holds the built-in stream equal, line for line and stream for stream,
// to the scripts examples/demo runs in its containers, with the settings its compose file gives
// them. 400 ticks is past 360, after which every modulus in the scripts has come round.
//
// Each script loops for ever around a sleep. It is sourced here with sleep replaced by a function
// that counts and exits, so it runs for exactly that many ticks and pauses for none of them.
func TestDemoMatchesTheScripts(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skipf("no sh: %v", err)
	}
	const ticks = 400
	dir := filepath.Join("..", "..", "examples", "demo")

	b, err := os.ReadFile(filepath.Join(dir, "docker-compose.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var compose struct {
		Services map[string]struct {
			Environment map[string]string `yaml:"environment"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(b, &compose); err != nil {
		t.Fatal(err)
	}
	if len(compose.Services) != 2 {
		t.Errorf("the compose file has %d services, the built-in demo 2", len(compose.Services))
	}

	lines := make(chan model.LogLine, 4*ticks)
	if err := virtualDemo(ticks).Lines(context.Background(), lines); err != nil {
		t.Fatal(err)
	}
	close(lines)
	builtin := map[string][]model.LogLine{}
	for ll := range lines {
		if name := ingest.NewDemoSource().Name(); !strings.HasPrefix(ll.Source, name+":") {
			t.Fatalf("a line is from %q, want a service of the source %q", ll.Source, name)
		}
		builtin[ll.Source] = append(builtin[ll.Source], ll)
	}

	for _, service := range []string{"api", "worker"} {
		t.Run(service, func(t *testing.T) {
			env := compose.Services[service].Environment
			if got, want := env["INTERVAL"], strconv.Itoa(int(ingest.DemoInterval/time.Second)); got != want {
				t.Errorf("compose sets INTERVAL=%q, the built-in demo ticks every %s s", got, want)
			}
			script := func(stdout, stderr *bytes.Buffer) {
				t.Helper()
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, sh, "-c", fmt.Sprintf(
					`ticks=0; sleep() { ticks=$((ticks + 1)); if [ "$ticks" -ge %d ]; then exit 0; fi; }; . ./gen-%s.sh`,
					ticks, service))
				cmd.Dir = dir
				cmd.Env = append(os.Environ(), "INTERVAL=0", "FAULT_AFTER="+env["FAULT_AFTER"])
				cmd.Stdout, cmd.Stderr = stdout, stderr // the same buffer twice is one descriptor
				if err := cmd.Run(); err != nil {
					t.Fatalf("gen-%s.sh: %v", service, err)
				}
			}
			var stdout, stderr, both bytes.Buffer
			script(&stdout, &stderr)
			script(&both, &both)

			var wantOut, wantErr, wantBoth []string
			for _, ll := range builtin["demo:"+service] {
				wantBoth = append(wantBoth, ll.Raw)
				if ll.Stream == model.Stderr {
					wantErr = append(wantErr, ll.Raw)
				} else {
					wantOut = append(wantOut, ll.Raw)
				}
			}
			sameLines(t, "stdout", stdout.String(), wantOut)
			sameLines(t, "stderr", stderr.String(), wantErr)
			sameLines(t, "stdout and stderr together", both.String(), wantBoth)
		})
	}
}

// sameLines reports the first line at which a script's output and the built-in stream part.
func sameLines(t *testing.T, what, script string, builtin []string) {
	t.Helper()
	got := strings.Split(strings.TrimSuffix(script, "\n"), "\n")
	for i := range max(len(got), len(builtin)) {
		s, b := "(no line)", "(no line)"
		if i < len(got) {
			s = got[i]
		}
		if i < len(builtin) {
			b = builtin[i]
		}
		if s != b {
			t.Errorf("%s, line %d:\n  script   %s\n  built-in %s", what, i+1, s, b)
			return
		}
	}
}

// TestDemoStopsOnCancel: a cancel ends the demo at once, wherever it is, and is not an error.
func TestDemoStopsOnCancel(t *testing.T) {
	for name, out := range map[string]chan model.LogLine{
		"waiting between ticks": make(chan model.LogLine, 2), // room for the whole first tick
		"blocked on a send":     make(chan model.LogLine),
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- ingest.NewDemoSource().Lines(ctx, out) }()
			<-out
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("Lines = %v, want nil", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("Lines did not return after a cancel")
			}
		})
	}
}
