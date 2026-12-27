// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"context"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/maxie7/logscry/internal/config"
)

// TestSourcesDemo: --demo builds the built-in stream and nothing else, and stdin is not a source,
// so the TUI does not refuse to start on a terminal that pipes nothing in.
func TestSourcesDemo(t *testing.T) {
	cfg, err := config.Load([]string{"--demo"})
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	got, stdinOnly := sources(cfg)
	if want := []string{"demo"}; !slices.Equal(sourceNames(got), want) {
		t.Errorf("sources = %q, want %q", sourceNames(got), want)
	}
	if stdinOnly {
		t.Error("stdinOnly = true for --demo")
	}
}

// TestDemoRunsAndIgnoresPipedStdin runs the entry point on the wall clock, with a FATAL waiting on
// a piped stdin. The demo is a source like every other one: stdin is read only when no other source
// is configured, so both demo services are printed and the pipe's line never is. The run goes on
// until it is cancelled, which is not an error, and its second tick is a second after its first.
func TestDemoRunsAndIgnoresPipedStdin(t *testing.T) {
	const piped = "FATAL: this line came from the pipe"
	stdin, feed, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdin.Close() }()
	if _, err := feed.WriteString(piped + "\n"); err != nil {
		t.Fatal(err)
	}
	_ = feed.Close()

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	savedIn, savedOut := os.Stdin, os.Stdout
	os.Stdin, os.Stdout = stdin, w
	defer func() { os.Stdin, os.Stdout = savedIn, savedOut }()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := time.Now()
	var (
		out    []string
		second time.Duration // when the worker's second line was printed
		read   = make(chan struct{})
	)
	go func() {
		defer close(read)
		for sc := bufio.NewScanner(r); sc.Scan(); {
			out = append(out, sc.Text())
			if second == 0 && strings.HasPrefix(sc.Text(), "[demo:worker INFO x2]") {
				second = time.Since(start)
				cancel()
			}
		}
	}()

	if err := run(ctx, []string{"--demo", "--explain-dry-run", "--plain"}); err != nil {
		t.Errorf("run: %v", err)
	}
	_ = w.Close()
	<-read
	_ = r.Close()

	all := strings.Join(out, "\n")
	for _, want := range []string{"[demo:api INFO x1]", "[demo:worker INFO x1]"} {
		if !strings.Contains(all, want) {
			t.Errorf("no %q in the output:\n%s", want, all)
		}
	}
	if strings.Contains(all, "came from the pipe") || strings.Contains(all, "[stdin") {
		t.Errorf("a piped stdin was read beside --demo:\n%s", all)
	}
	if second < time.Second {
		t.Errorf("the worker's second line came after %v, want at least the 1 s between ticks (0: never)", second)
	}
}
