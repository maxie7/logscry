// SPDX-License-Identifier: Apache-2.0

package config

import (
	"slices"
	"testing"
	"time"

	"github.com/maxie7/logscry/internal/model"
	"github.com/maxie7/logscry/internal/pipeline"
	"github.com/maxie7/logscry/internal/score"
)

// TestThresholdEqualToASummedScoreFires: a threshold set to a score the weights sum to must
// escalate that score, because the threshold is inclusive (RDI §6). stderr + ERROR is 0.3 + 0.6,
// which the README calls 0.90, and a user who types 0.9 means exactly that.
//
// Both ways of setting it go through Load, the path the binary takes. Warmup is off so the second
// line is a known template, not a muted novel one; cache TTL 0 is the cache disabled (Hit misses
// once no time is left on an entry), so the first line's escalation does not hide the second.
func TestThresholdEqualToASummedScoreFires(t *testing.T) {
	cases := []struct {
		name string
		args func(t *testing.T) []string
	}{
		{"flag", func(*testing.T) []string {
			return []string{"--threshold", "0.9", "--warmup", "0", "--warmup-lines", "0", "--cache-ttl", "0"}
		}},
		{"yaml", func(t *testing.T) []string {
			return []string{"--config", writeConfig(t, `
score:
  threshold: 0.9
  warmup: 0s
  warmup_lines: 0
  cache_ttl: 0s
`)}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg, err := Load(c.args(t))
			if err != nil {
				t.Fatal(err)
			}
			p := pipeline.New(score.New(cfg.Score, nil))

			l := model.LogLine{Source: "proc:shop", Stream: model.Stderr, Raw: "ERROR: cart service refused order 42"}
			at := time.Date(2026, 3, 4, 10, 0, 0, 0, time.UTC)
			p.Process(l, at)
			ev := p.Process(l, at.Add(time.Second))

			if want := []string{"stderr", "level ERROR"}; !slices.Equal(ev.Reasons, want) {
				t.Fatalf("setup: reasons = %v, want %v (a known template, stderr + ERROR)", ev.Reasons, want)
			}
			if ev.Score != 0.9 {
				t.Errorf("score = %v, want exactly 0.9, the decimal sum of 0.3 and 0.6", ev.Score)
			}
			if !ev.Escalate {
				t.Errorf("score %v against --threshold 0.9 did not escalate: the threshold is inclusive", ev.Score)
			}
		})
	}
}
