// SPDX-License-Identifier: Apache-2.0

package ingest

import (
	"context"
	"fmt"
	"time"

	"github.com/maxie7/logscry/internal/model"
)

const (
	// demoInterval is the time between ticks: INTERVAL in examples/demo.
	demoInterval = time.Second
	// demoFaultAfter is the worker's tick that carries the one fault: FAULT_AFTER in
	// examples/demo. The first tick is at 0 s, so the fault is at 17 s.
	demoFaultAfter = 18
)

// DemoSource is the built-in demo stream (--demo, issue #191): the two services of examples/demo,
// api and worker, generated in the process, so a first run needs no Docker and no clone. The api
// stays routine; the worker hits one genuine fault and carries on.
//
// The lines are those of examples/demo's gen-api.sh and gen-worker.sh, on the same streams, and
// TestDemoMatchesTheScripts holds the two equal. Nothing in the scorer knows about the demo.
//
// It is a live source: it runs until ctx is cancelled, and each line carries its receipt time.
type DemoSource struct {
	// The clock, which a test replaces to run hours of the demo in milliseconds. wait reports
	// false when the run is over.
	now  func() time.Time
	wait func(context.Context, time.Duration) bool
}

// NewDemoSource returns the demo stream on the wall clock.
func NewDemoSource() *DemoSource {
	return &DemoSource{
		now: time.Now,
		wait: func(ctx context.Context, d time.Duration) bool {
			return sleepUntil(ctx, time.Now().Add(d))
		},
	}
}

// Name implements Source. Lines are named for their service, demo:api and demo:worker, as the
// Docker source names its lines for their container.
func (s *DemoSource) Name() string { return "demo" }

// Lines implements Source: it emits one tick of both services, then waits a full interval, until
// ctx is cancelled. The wait follows the tick, as the scripts' sleep does, rather than aiming at a
// schedule: a schedule would make up for a stall by emitting the missed ticks at once, and a clump
// of routine lines is what the scorer calls a burst.
func (s *DemoSource) Lines(ctx context.Context, out chan<- model.LogLine) error {
	for i := 1; ; i++ {
		for _, ll := range demoTick(i) {
			ll.Time = s.now()
			select {
			case out <- ll:
			case <-ctx.Done():
				return nil
			}
		}
		if !s.wait(ctx, demoInterval) {
			return nil
		}
	}
}

// demoTick returns tick i's lines, i counting from 1: the api's, then the worker's.
func demoTick(i int) []model.LogLine {
	return append(demoAPI(i), demoWorker(i)...)
}

// demoAPI is one pass of gen-api.sh's loop: an INFO request line, and every sixth time a routine
// ERROR on stderr, which scores 0.9 and must stay quiet.
func demoAPI(i int) []model.LogLine {
	paths := [...]string{"/api/users", "/api/orders", "/api/cart", "/healthz", "/api/search"}
	status := 200
	if i%9 == 0 {
		status = 404
	}
	lines := []model.LogLine{demoLine("api", model.Stdout,
		"INFO: request method=GET path=%s status=%d dur=%dms", paths[i%len(paths)], status, i*7%90+4)}
	if i%6 == 0 {
		lines = append(lines, demoLine("api", model.Stderr,
			"ERROR: cache miss key=session:%d, falling back to db", i*13))
	}
	return lines
}

// demoWorker is one pass of gen-worker.sh's loop: an INFO job line, and once, the fault.
func demoWorker(i int) []model.LogLine {
	lines := []model.LogLine{demoLine("worker", model.Stdout,
		"INFO: job=%d status=done queue=checkout dur=%dms", i, i*11%40+3)}
	if i == demoFaultAfter {
		lines = append(lines, demoLine("worker", model.Stderr,
			"FATAL: checkout worker: connect to postgres:5432 failed: dial tcp 172.20.0.9:5432: connect: connection refused"))
	}
	return lines
}

func demoLine(service string, stream model.Stream, format string, args ...any) model.LogLine {
	return model.LogLine{Source: "demo:" + service, Stream: stream, Raw: fmt.Sprintf(format, args...)}
}
