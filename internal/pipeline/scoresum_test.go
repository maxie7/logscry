// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/maxie7/logscry/internal/export"
	"github.com/maxie7/logscry/internal/model"
	"github.com/maxie7/logscry/internal/score"
)

// TestExportedScoreIsTheDecimalSum reads the export's bytes, not a decoded number: a consumer
// filtering with jq 'select(.score >= 1.35)' sees what is written. A new template at ERROR on
// stderr is 0.45 + 0.3 + 0.6, which docs/export.md, Schema, calls 1.35.
func TestExportedScoreIsTheDecimalSum(t *testing.T) {
	path := filepath.Join(t.TempDir(), "anomalies.jsonl")
	w, err := export.Open(path)
	if err != nil {
		t.Fatalf("export.Open: %v", err)
	}
	p := New(score.New(escalateAlways(), nil)) // no LLM stage, as in --explain-dry-run
	p.export = w

	ev := p.Process(model.LogLine{Source: "proc:shop", Stream: model.Stderr,
		Raw: "ERROR: payment gateway refused order 42"}, time.Now())
	if !ev.Escalate {
		t.Fatalf("setup: a new ERROR on stderr did not escalate: score %v, reasons %v", ev.Score, ev.Reasons)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("export close: %v", err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(b, []byte(`"score":1.35,`)) {
		t.Errorf("the record does not carry \"score\":1.35:\n%s", b)
	}
}
