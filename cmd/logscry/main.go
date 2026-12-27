// SPDX-License-Identifier: Apache-2.0

// Command logscry is a real-time, AI-assisted log/event triage CLI/TUI.
//
// M1: ingestion — read from stdin, run a subprocess (logscry -- ./app) and
// capture its stdout+stderr, or follow Docker container logs (--docker-all and
// friends). All sources fan into one channel.
//
// M2: the pipeline goroutine normalizes, templates, and deduplicates each line.
// It emits — it never prints — so this file picks the renderer: the Bubble Tea
// TUI, or plain lines when the TUI cannot or should not run (see tui.Resolve).
//
// M3: the scorer decides which of those events are worth escalating, gated by a rate
// limiter and an explanation cache. --explain-dry-run surfaces what *would* have been
// escalated, which is how the thresholds get calibrated.
//
// M4: the escalation channel finally has a reader. A worker pool calls an
// OpenAI-compatible model asynchronously and sends the explanations back to the
// pipeline goroutine, which owns the template state and attaches them there. A slow or
// dead model can therefore never stall the tail — and in dry-run no LLM stage is built
// at all, so no request can be made (see startLLM).
//
// M8: --export appends one JSON object per flagged anomaly to a file, so a run can be
// consumed by another program instead of only read. The file is owned by its own goroutine
// (see internal/export); this file only opens it and taps the two places a terminal
// explanation is already consumed for display.
//
// Replay (#35): --replay plays a `journalctl -o json` capture through the same decode,
// coalescer, pipeline, scorer and export, clocked by the capture instead of the wall. It is
// dry-run only — it runs the scorer, not a model — and this file swaps in the three pieces
// that differ: the source, the capture-clocked coalescer, and the export writer that waits
// for its disk rather than dropping.
//
// Demo (#191): --demo runs the built-in demo stream as the only source. It is a live source like
// the others, and nothing after ingestion knows about it.
package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"

	"github.com/maxie7/logscry/internal/bgquery"
	"github.com/maxie7/logscry/internal/config"
	"github.com/maxie7/logscry/internal/export"
	"github.com/maxie7/logscry/internal/ingest"
	"github.com/maxie7/logscry/internal/llm"
	"github.com/maxie7/logscry/internal/model"
	"github.com/maxie7/logscry/internal/pipeline"
	"github.com/maxie7/logscry/internal/score"
	"github.com/maxie7/logscry/internal/tui"
)

func main() {
	// Before anything reads TERM: package init ran with TERM=dumb, so that bubbletea's init asked
	// the terminal nothing (#155). The TUI asks it itself, bounded (see tui.Terminal.Run).
	bgquery.Restore()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "logscry:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) (err error) {
	cfg, err := config.Load(args)
	if err != nil {
		return err
	}
	// --version reports and exits before any source, backend, or TUI is constructed.
	if cfg.Version {
		fmt.Println(versionLine(versionString(), runtime.Version()))
		return nil
	}
	// Opened before the terminal is taken over, so a bad --export path is a plain startup
	// error rather than something discovered from inside the alternate screen. The deferred
	// close is registered first and therefore runs LAST, after the TUI has restored the
	// terminal — which is what makes its warnings readable.
	exp, err := openExport(cfg)
	if err != nil {
		return err
	}
	// Records lost on the way to the file make the run fail, in --plain and the TUI alike: the
	// status describes the file the run leaves, and the renderer is chosen by whether stdout is
	// a terminal, so the same command must not exit 0 by hand and 1 in CI (#70). An error of
	// the run's own is the one returned; the loss is then printed beside it.
	defer func() {
		if lost := closeExport(exp); lost != nil {
			if err == nil {
				err = lost
			} else {
				fmt.Fprintln(os.Stderr, "logscry:", lost)
			}
		}
	}()

	// Lines cut at ingest.MaxLineBytes are announced once while the run is live (see below),
	// and their total is printed here at exit. Registered before the terminal is taken over, so
	// it runs after the TUI has restored it. The exit status is untouched: the cut lines were
	// still processed, and every output describes them (#124).
	var cuts *ingest.Truncations
	defer func() {
		if n := cuts.Count(); n > 0 {
			fmt.Fprintf(os.Stderr, "logscry: ingest: %d line(s) over %d KiB were truncated\n", n, ingest.MaxLineBytes>>10)
		}
	}()

	// A running source's notices (the Docker source reconnecting, #100) never wait for the
	// reader of errs, so one that found no room was dropped; how many is said here, at exit.
	var notices *ingest.Notices
	defer func() {
		if n := notices.Dropped(); n > 0 {
			fmt.Fprintf(os.Stderr, "logscry: ingest: %d notice(s) dropped: they came faster than they were shown\n", n)
		}
	}()

	// Templates evicted at the bound, announced once while the run is live and totalled here.
	// Like the cuts above the status is untouched: every line was scored and shown, and the export
	// is whole. What an eviction loses is history (#126).
	var evicted *pipeline.Evictions
	defer func() {
		if n := evicted.Count(); n > 0 {
			fmt.Fprintf(os.Stderr, "logscry: pipeline: %d template(s) evicted at the bound of %d templates or %d MiB\n",
				n, pipeline.MaxTemplates, pipeline.MaxTemplateBytes>>20)
		}
	}()

	// Source names dropped from the status bar's list at its bound: the same again, and a run with
	// no list (--plain) never counts one.
	var namesEvicted *pipeline.Evictions
	defer func() {
		if line := sourceEvictionTotal(namesEvicted.Count()); line != "" {
			fmt.Fprintln(os.Stderr, line)
		}
	}()

	// Grouping buffers flushed early at the coalescer's bound: the same again. Nothing is lost, but
	// a trace still arriving on a flushed stream continues as a second event (#166).
	var flushedEarly *pipeline.Evictions
	defer func() {
		if line := earlyFlushTotal(flushedEarly.Count()); line != "" {
			fmt.Fprintln(os.Stderr, line)
		}
	}()

	sources, stdinOnly := sources(cfg)
	replay, _ := sources[0].(*ingest.ReplaySource) // nil unless --replay: it is then the only source

	term := tui.Resolve(cfg.Plain)
	defer func() { _ = term.Close() }()

	// stdin as the only source, and stdin is the terminal the user is sitting at: no
	// logs are coming, and none ever will. Say what is missing rather than drawing an
	// empty screen forever. (--plain has no such problem: it reads typed lines.)
	if term.Mode == tui.ModeTUI && stdinOnly && tui.StdinIsTerminal() {
		return errors.New("no log source: pipe logs in, run 'logscry -- ./app', or use --docker-all")
	}

	lines := make(chan model.LogLine, 1024)
	var errs chan error
	errs, notices = backgroundNotices(len(sources))
	if notice := journaldNotice(cfg); notice != nil {
		errs <- notice
	}
	cuts = ingest.NewTruncations(func() { errs <- errTruncated })
	evicted = pipeline.NewEvictions(func() { notices.Post(errEvicting) })
	namesEvicted = pipeline.NewEvictions(func() { notices.Post(errSourcesEvicting) })
	flushedEarly = pipeline.NewEvictions(func() { notices.Post(errFlushingEarly) })
	ingestCtx := ingest.WithNotices(ingest.WithTruncations(ctx, cuts), notices)
	go func() {
		defer close(lines)
		defer close(errs)
		// Before errs closes: a reader can outlive its source after a cancel, and still cut.
		defer cuts.Stop()
		defer notices.Stop()
		// A source error is reported the moment that source ends, and the other sources
		// keep running (#97): one failing source must not hide behind, or stop, the rest.
		// Run does not report what a cancelled context (Ctrl-C) stopped. In TUI mode the
		// error goes to the model — printing it would corrupt the alternate screen.
		//
		// report is the only path from a source error to errs. What Run returns is the same
		// errors joined, and is read only to skip the replay notice after a failed replay,
		// so nothing is reported twice.
		report := func(err error) { errs <- fmt.Errorf("ingest: %w", err) }
		if err := ingest.Run(ingestCtx, sources, lines, report); err != nil && ctx.Err() == nil {
			return
		}
		if n := replayNotice(replay); n != nil {
			errs <- n
		}
	}()

	// Fold multi-line events (stack traces, goroutine dumps) into one logical line
	// before templating, so a traceback becomes one template instead of one per frame.
	// A standalone goroutine owns the coalescer's buffer state, so the concurrency model
	// is unchanged. Timeout 0 disables it: lines pass straight through.
	grouped := lines
	if cfg.Group.Timeout > 0 {
		g := make(chan model.LogLine, 1024)
		coalesce := pipeline.Coalesce
		if replay != nil {
			// The idle flush measured on the capture's clock: at replay speed a wall-clock
			// timer would never fire, and would fold lines a live run kept apart.
			coalesce = pipeline.CoalesceSourceTime
		}
		go coalesce(pipeline.WithEarlyFlushes(ctx, flushedEarly), lines, g, cfg.Group.Timeout)
		grouped = g
	}

	escalations, explanations := startLLM(ctx, cfg)
	sc := score.New(cfg.Score, escalations)

	if term.Mode == tui.ModePlain {
		// stderr survives in plain mode; in the TUI it would be wiped by the alternate
		// screen, so that path surfaces the same notice in the status bar (see runTUI).
		if host := remoteWarnHost(cfg); host != "" {
			fmt.Fprintf(os.Stderr, "logscry: raw log lines will be sent to %s; "+
				"pass --llm-anonymize to mask IPs, emails, tokens, and hostnames first\n", host)
		}
		return runPlainAt(ctx, grouped, errs, sc, escalations, explanations, exp, evicted, cfg.ExplainDryRun, replay != nil)
	}
	return runTUI(ctx, grouped, errs, term, sc, escalations, explanations, exp, evicted, namesEvicted, cfg)
}

// noticeRoom is how many of a running source's notices errs holds unread before the next is
// dropped (see ingest.Notices).
const noticeRoom = 8

// backgroundNotices returns the background-notice channel, which --plain prints to stderr and
// the TUI shows in its status line, and the Notices a running source sends on it.
//
// It has room for the journald notice, one error per source, the truncation notice and the
// replay notice, each sent at most once, so none of those sends ever blocks; and noticeRoom
// besides for the notices, which are never waited for at all. Neither reader drains errs
// continuously: --plain reads it on the goroutine that writes stdout, and the TUI on its event
// loop, which waits on the terminal. A source that waited for either would stall with it.
func backgroundNotices(sources int) (chan error, *ingest.Notices) {
	errs := make(chan error, sources+3+noticeRoom)
	return errs, ingest.NewNotices(errs, noticeRoom)
}

// errTruncated is the notice for the first line cut at ingest.MaxLineBytes. It goes down the
// background-notice channel, which the TUI shows in its status line and --plain prints to
// stderr. "At most": a character the cut would split is dropped whole.
var errTruncated = fmt.Errorf("ingest: a line over %[1]d KiB was cut to at most its first %[1]d KiB "+
	"and the rest discarded; the total is reported at exit", ingest.MaxLineBytes>>10)

// errEvicting is the notice for the first template evicted at the bound. It goes the way a running
// source's notices go, so it never waits: a pipeline stalled on its reader would be worse than the
// memory this bound protects. Past the end of the sources it is not sent, and the exit total says it.
var errEvicting = fmt.Errorf("pipeline: the template table reached its bound of %d templates or %d MiB: "+
	"the least recently seen are being evicted, and one that returns counts as new; "+
	"the total is reported at exit", pipeline.MaxTemplates, pipeline.MaxTemplateBytes>>20)

// errSourcesEvicting is the notice for the first name dropped from the source list, sent the same
// way. It costs no line and no score, only the list's claim to be whole.
var errSourcesEvicting = fmt.Errorf("pipeline: the source list reached its bound of %d names or %d KiB: "+
	"the least recently seen are being dropped from it, and every line is still processed; "+
	"the total is reported at exit", pipeline.MaxSources, pipeline.MaxSourceBytes>>10)

// errFlushingEarly is the notice for the first grouping buffer flushed early at the coalescer's
// bound, sent the same way. It costs no line, only the grouping of a trace that was still arriving.
var errFlushingEarly = fmt.Errorf("pipeline: multi-line grouping reached its bound of %d buffers or %d MiB: "+
	"the least recently touched are being flushed early, so a stack trace still arriving can split in two, "+
	"and every line is still processed; the total is reported at exit", pipeline.MaxGroupBuffers, pipeline.MaxGroupBytes>>20)

// earlyFlushTotal is the exit line for n grouping buffers flushed early, or "" for none.
func earlyFlushTotal(n uint64) string {
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("logscry: pipeline: %d grouping buffer(s) flushed early at the bound of %d buffers or %d MiB",
		n, pipeline.MaxGroupBuffers, pipeline.MaxGroupBytes>>20)
}

// sourceEvictionTotal is the exit line for n names dropped from the source list, or "" for none.
// It says evictions and not names, because a name that returns and goes again counts again.
func sourceEvictionTotal(n uint64) string {
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("logscry: pipeline: %d source-name eviction(s) at the bound of %d names or %d KiB",
		n, pipeline.MaxSources, pipeline.MaxSourceBytes>>10)
}

// replayNotice reports the lines of a finished replay whose time could not be followed, or
// nil when there were none or this is not a replay. Both kinds were replayed rather than
// dropped, and neither is an error — but each is a place the capture's clock stood still
// when the capture says it moved, and a calibration run should know how many there were.
func replayNotice(r *ingest.ReplaySource) error {
	if r == nil || r.Untimed()+r.Backwards() == 0 {
		return nil
	}
	return fmt.Errorf("replay: %d line(s) carried no timestamp and %d ran backwards; "+
		"each was replayed at the capture's current time", r.Untimed(), r.Backwards())
}

// openLiveExport opens a live run's export file. A variable so that a test can put a disk that
// stalls under the real writer (see export.NewWriter).
var openLiveExport = export.Open

// openExport opens the JSONL export file, or returns nil when --export was not given. A nil
// *export.Writer is inert, so "disabled" needs no further branching anywhere.
func openExport(cfg config.Config) (*export.Writer, error) {
	if cfg.Export == "" {
		return nil, nil
	}
	open := openLiveExport
	if cfg.Replay != "" {
		// A replay has no real-time contract and its export is the artifact that gets
		// diffed, so a slow disk must cost time, never records (see export.OpenBlocking).
		open = export.OpenBlocking
	}
	w, err := open(cfg.Export)
	if err != nil {
		return nil, fmt.Errorf("export: %w", err)
	}
	return w, nil
}

// closeExport drains and closes the export file, reporting anything it has to admit to: a
// write error on stderr, and records lost as the error it returns, which is what makes the
// run exit non-zero.
//
// Neither is swallowed: a tool whose whole job is to not miss anomalies must say so when it
// has missed one on the way to disk, and a file the consumer is about to parse deserves to be
// described honestly.
func closeExport(w *export.Writer) error {
	if err := w.Close(); err != nil {
		fmt.Fprintln(os.Stderr, "logscry: export:", err)
	}
	if n := w.Dropped(); n > 0 {
		return fmt.Errorf("export: %d record(s) lost — the export file could not keep up", n)
	}
	return nil
}

// startLLM builds the LLM stage: the escalation channel the scorer emits on, and the
// explanation channel the worker pool answers on.
//
// In --explain-dry-run it returns nil channels and starts nothing. That is the point:
// the mode's guarantee is not "we skip the call", it is that there is no backend and no
// pool in the process at all, so no request CAN be made. A nil escalation channel also
// keeps the drop counter honest — a real channel with no reader would fill up and record
// every later escalation as a drop, corrupting the very numbers dry-run exists to
// calibrate.
//
// A replay never gets a stage either. Configuration already refuses --replay without
// dry-run; this is the mechanism refusing on its own, reading the same resolved fields the
// check did, so the two cannot drift apart.
func startLLM(ctx context.Context, cfg config.Config) (chan score.EscalationRequest, chan model.Explanation) {
	if cfg.ExplainDryRun || cfg.Replay != "" {
		return nil, nil
	}

	escalations := make(chan score.EscalationRequest, cfg.LLM.Queue)
	// Room for every escalation that could still be in flight, so a worker finishing
	// after its consumer has gone can always put its answer down and exit rather than
	// blocking on the way out.
	explanations := make(chan model.Explanation, cfg.LLM.Queue+cfg.LLM.Workers)

	// Default off ⇒ the exact unwrapped backend as before. With --llm-anonymize, the
	// decorator masks the outgoing payload and restores the answer at the LLM boundary,
	// leaving the pipeline, template state, and TUI on the real values (see internal/llm).
	var backend llm.Backend = llm.NewOpenAICompatible(cfg.LLM)
	if cfg.LLM.Anonymize {
		backend = llm.NewAnonymizing(backend, cfg.LLM.AnonymizeSuffixes...)
	}
	go llm.Run(ctx, backend, cfg.LLM, escalations, explanations)
	return escalations, explanations
}

// sources builds the ingest sources from the resolved config, and reports whether
// stdin is the only one — which decides whether the TUI can have the terminal's
// keyboard to itself (see run).
func sources(cfg config.Config) ([]ingest.Source, bool) {
	if cfg.Replay != "" {
		// Configuration guarantees it is the only one (see config.validateReplay).
		return []ingest.Source{ingest.NewReplaySource(cfg.Replay, cfg.ReplaySpeed)}, false
	}
	if cfg.Demo {
		// The only one as well (see config.validateDemo).
		return []ingest.Source{ingest.NewDemoSource()}, false
	}
	var out []ingest.Source
	if len(cfg.Argv) > 0 {
		out = append(out, ingest.NewSubprocessSource(cfg.Argv))
	}
	if cfg.Docker.All || cfg.Docker.NameRegex != "" || len(cfg.Docker.Labels) > 0 {
		src := ingest.NewDockerSource(ingest.DockerSelector{
			All:       cfg.Docker.All,
			NameRegex: cfg.Docker.NameRegex,
			Label:     cfg.Docker.Labels,
		})
		src.Tail = cfg.Docker.Tail
		out = append(out, src)
	}
	if journaldEnabled(cfg) {
		out = append(out, ingest.NewJournaldSource(cfg.Journald.Units, cfg.Journald.Priority))
	}
	if len(out) == 0 {
		return []ingest.Source{ingest.NewStdinSource()}, true
	}
	return out, false
}

// journaldEnabled reports whether to follow the systemd journal. Naming a unit is enough
// on its own, the way --docker-name and --docker-label imply Docker without --docker-all;
// --journald-priority alone is not, the way --docker-tail alone is not — it tunes a
// source rather than asking for one.
func journaldEnabled(cfg config.Config) bool {
	return cfg.Journald.Enabled || len(cfg.Journald.Units) > 0
}

// journaldNotice reports a journal the user can only partially see, or nil.
//
// This is the failure --journald is most likely to hit and the only one that arrives
// without an error: journalctl runs fine for a user outside the systemd-journal group,
// it just follows their own session instead of the system, so the tool looks broken
// while working exactly as instructed. It is not an error and must not end the run — it
// goes down the background-notice channel, which the TUI shows in its status line and
// --plain prints to stderr.
func journaldNotice(cfg config.Config) error {
	if !journaldEnabled(cfg) {
		return nil
	}
	if w := ingest.SystemJournalWarning(); w != "" {
		return errors.New(w)
	}
	return nil
}

// runTUI renders pipeline snapshots in Bubble Tea. The snapshot channel has
// capacity 1 and the pipeline sends into it without blocking, so the renderer
// always sees the latest state and never slows ingestion down.
//
// The explanations go to the pipeline goroutine, not to the TUI: it owns the template
// state, so it is the one that attaches an answer to the template that asked for it.
// The TUI then sees it appear in the next snapshot, and never touches pipeline state.
func runTUI(ctx context.Context, lines <-chan model.LogLine, errs <-chan error, term tui.Terminal,
	sc *score.Scorer, escalations chan score.EscalationRequest, explanations chan model.Explanation,
	exp *export.Writer, evicted, namesEvicted *pipeline.Evictions, cfg config.Config,
) error {
	snaps := make(chan pipeline.Snapshot, 1)
	go pipeline.Run(ctx, lines, pipeline.Options{
		Snapshots:       snaps,
		Scorer:          sc,
		Escalations:     escalations,
		Explanations:    explanations,
		Export:          exp,
		SourceTime:      cfg.Replay != "",
		Evictions:       evicted,
		SourceEvictions: namesEvicted,
	})
	return term.Run(ctx, snaps, errs, tuiOptions(cfg, escalations != nil, exp))
}

// tuiOptions is what the TUI is told about this run, including how to read the export's
// running count of lost records.
func tuiOptions(cfg config.Config, explain bool, exp *export.Writer) tui.Options {
	o := tui.Options{
		ExplainDryRun:  cfg.ExplainDryRun,
		Explain:        explain,
		DockerTail:     cfg.Docker.Tail,
		RemoteWarnHost: remoteWarnHost(cfg),
	}
	if exp != nil {
		o.ExportLost = exp.Dropped
	}
	return o
}

// remoteWarnHost returns the host logscry is about to stream raw logs to, or "" when there
// is nothing to warn about: masking is on, the endpoint is local, or dry-run builds no
// backend and so sends nothing at all.
func remoteWarnHost(cfg config.Config) string {
	if cfg.ExplainDryRun || cfg.LLM.Anonymize {
		return ""
	}
	host, remote := remoteHost(cfg.LLM.BaseURL)
	if !remote {
		return ""
	}
	return host
}

// remoteHost reports a base URL's host and whether it is off-box. A URL we cannot parse is
// treated as local: staying quiet beats warning wrongly about a host we could not read.
func remoteHost(baseURL string) (string, bool) {
	u, err := url.Parse(baseURL)
	if err != nil || u.Host == "" {
		return "", false
	}
	host := u.Hostname()
	switch host {
	case "localhost", "127.0.0.1", "::1", "0.0.0.0", "":
		return host, false
	}
	if strings.HasSuffix(host, ".localhost") {
		return host, false
	}
	return host, true
}

// runPlain is the non-TUI escape hatch: one line per event, straight to unbuffered
// stdout so it stays a real-time tail that pipes and CI can consume.
//
// It reads the explanations itself rather than routing them through the pipeline: plain
// mode has no card to update in place, so an explanation is simply another line to print
// when it arrives, a few seconds after the escalation it belongs to.
func runPlain(ctx context.Context, lines <-chan model.LogLine, errs <-chan error,
	sc *score.Scorer, escalations chan score.EscalationRequest, explanations chan model.Explanation,
	exp *export.Writer, dryRun bool,
) error {
	return runPlainAt(ctx, lines, errs, sc, escalations, explanations, exp, nil, dryRun, false)
}

// runPlainAt is runPlain with the pipeline's clock chosen: the wall for a live run, the
// lines' own timestamps for a replay (see pipeline.Options.SourceTime).
func runPlainAt(ctx context.Context, lines <-chan model.LogLine, errs <-chan error,
	sc *score.Scorer, escalations chan score.EscalationRequest, explanations chan model.Explanation,
	exp *export.Writer, evicted *pipeline.Evictions, dryRun, sourceTime bool,
) error {
	events := make(chan pipeline.Event, 1024)
	go pipeline.Run(ctx, lines, pipeline.Options{
		Events: events, Scorer: sc, Escalations: escalations, Export: exp, SourceTime: sourceTime,
		Evictions: evicted,
	})
	return printPlain(ctx, events, errs, explanations, exp, dryRun)
}

// printPlain is runPlain's output loop: it prints events, background errors and
// explanations as they arrive, until the pipeline has closed events and the pool has
// drained explanations.
func printPlain(ctx context.Context, events <-chan pipeline.Event, errs <-chan error,
	explanations <-chan model.Explanation, exp *export.Writer, dryRun bool,
) error {
	announced := false
	for events != nil || explanations != nil {
		// A record lost on the way to the export file is said at once, not only at exit. Each
		// loss comes from a flag, which an event to this loop follows, or from the Resolve this
		// loop makes itself, so the check runs right after every loss.
		if !announced && exp.Dropped() > 0 {
			announced = true
			fmt.Fprintln(os.Stderr, "logscry: export: records are being lost — the export file is not keeping up; "+
				"the total is reported at exit")
		}
		select {
		case <-ctx.Done():
			return nil
		case err, ok := <-errs:
			if !ok {
				errs = nil // closed: a nil channel never fires again
				continue
			}
			fmt.Fprintln(os.Stderr, "logscry:", err)
		case ex, ok := <-explanations:
			if !ok {
				explanations = nil // the pool has drained: no answers are outstanding
				continue
			}
			// Progressive updates are a TUI affordance: plain mode has no card to rewrite,
			// so a streamed answer would print the same explanation three times, each a
			// little more complete. Only the terminal result is a line worth emitting.
			if ex.State == model.ExplainPending {
				continue
			}
			// The export file's terminal-state hook for plain mode, deliberately on the far
			// side of the skip above: whatever reaches here is the answer, and the file gets
			// exactly one line per anomaly for the same reason stdout gets one block.
			exp.Resolve(ex)
			if _, err := fmt.Fprint(os.Stdout, explained(ex)); err != nil {
				return err
			}
		case ev, ok := <-events:
			if !ok {
				// Every source finished (e.g. stdin EOF) and the pipeline closed the
				// events channel. Keep going until the last explanation lands.
				events = nil
				// run closes errs before lines, so every source error is already waiting in
				// errs. Print it now: once events is closed, the select may otherwise leave
				// the loop first, losing errors from sources that failed as the run ended
				// (#97: each source reports its own).
				errs = printPending(errs)
				continue
			}
			// The running count makes dedup visible: repeated templates increment
			// in place.
			if _, err := fmt.Fprintf(os.Stdout, "[%s %s x%d] %s\n",
				ev.Line.Source, levelLabel(ev.Line.Level), ev.Count, ev.Pattern); err != nil {
				return err
			}
			if ev.Escalate {
				if _, err := fmt.Fprintln(os.Stdout, escalated(ev, dryRun)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// printPending prints the errors already waiting in errs without blocking. It returns errs,
// or nil once errs is closed.
func printPending(errs <-chan error) <-chan error {
	for {
		select {
		case err, ok := <-errs:
			if !ok {
				return nil
			}
			fmt.Fprintln(os.Stderr, "logscry:", err)
		default:
			return errs
		}
	}
}

// escalated renders the escalation itself, the moment it fires.
//
// In dry-run this line is the whole point of the mode: without an LLM the scoring engine
// is invisible, and an invisible scoring engine cannot be tuned. With an LLM attached it
// is the "we are asking about this" marker that the explanation later answers — unless
// the queue was full, in which case nothing is coming and it says so.
func escalated(ev pipeline.Event, dryRun bool) string {
	verb := "ESCALATED"
	switch {
	case dryRun:
		verb = "WOULD ESCALATE"
	case !ev.Queued:
		verb = "ESCALATION DROPPED (queue full)"
	}
	return fmt.Sprintf("%s: %s | reasons: %s | score: %.2f",
		verb, ev.Pattern, strings.Join(ev.Reasons, ", "), ev.Score)
}

// explained renders an answer that has come back from the model, seconds after the
// escalation it belongs to scrolled past.
func explained(ex model.Explanation) string {
	if ex.State == model.ExplainFailed {
		return fmt.Sprintf("EXPLANATION UNAVAILABLE: %s | %s\n", ex.Pattern, ex.Err)
	}
	var b strings.Builder
	if ex.Truncated {
		// The stream died before the model finished. The fields below are real but the
		// answer is short, and saying so is the difference between a partial verdict and
		// one someone acts on believing it was complete.
		fmt.Fprintf(&b, "EXPLAINED (INCOMPLETE): %s\n", ex.Pattern)
	} else {
		fmt.Fprintf(&b, "EXPLAINED: %s\n", ex.Pattern)
	}
	fmt.Fprintf(&b, "  what:  %s\n", ex.Summary)
	if ex.LikelyCause != "" {
		fmt.Fprintf(&b, "  cause: %s\n", ex.LikelyCause)
	}
	if ex.Suggestion != "" {
		fmt.Fprintf(&b, "  check: %s\n", ex.Suggestion)
	}
	return b.String()
}

// levelLabel renders a detected level for the plain-text consumer, using "-" when
// no level was detected so the columns stay aligned.
func levelLabel(level string) string {
	if level == "" {
		return "-"
	}
	return level
}
