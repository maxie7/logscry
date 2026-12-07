# Replay (`--replay <file>`)

Calibrating the scorer used to mean one of two things: running logscry on a real machine
for six hours, or writing a synthetic fixture and trusting its author. `--replay` is the
third option. It plays a recorded capture through the same decode, grouping, templating,
scoring and export as a live run. Time comes from the capture, not from the wall clock:

```console
$ journalctl -o json --all --since "2026-08-29 09:00" --until "2026-08-29 15:00" > capture.jsonl
$ logscry --replay capture.jsonl --explain-dry-run --plain --export before.jsonl
$ logscry --replay capture.jsonl --explain-dry-run --plain --export after.jsonl --burst-min-count 30
$ diff before.jsonl after.jsonl
```

**The clock is what makes it a replay.** Piping the same file into stdin does not work.
Every line arrives within one wall-clock second, so warmup never ends, no template gets
old enough to have a baseline, and the file is never read as journal entries. Measured on
the bundled fixture: stdin produces **0** escalations and `--replay` produces the **4** the
capture contains.

With `--replay`:
- warmup, cooloff, burst windows, baselines, the rate limiter and the explanation cache all
  run on the capture's timestamps;
- ten virtual minutes replay in about 25 ms;
- the limiter still admits 10 escalations per *capture* minute, so a replay flags what the
  live run would have flagged.

**It replays journald captures.** Record one with `journalctl -o json --all`: a time range
as above, a unit with `-u`, or `journalctl -f -o json --all | tee capture.jsonl` to record
while following. Without `--all`, journalctl records any field over 4096 bytes as `null`, so
a long message is lost from the capture (see [Known limitations](known-limitations.md#known-limitations-v1)).
Entries go through the same decode as `--journald`, so `PRIORITY` still sets the
level. A file with no timestamps is refused, not replayed with a frozen clock. Plain text,
subprocess output and `docker logs` carry no timestamps and cannot be replayed yet
(#73).

**Keep your captures, outside the repository.** A capture is the only way to ask a new
scoring question about an old incident. A 612-record journald capture that every
calibration discussion in this project leaned on was lost because nothing said to keep it.
Store captures somewhere durable, never commit a real one (they hold host names, machine
IDs and command lines), and file the path next to the issue it informed.

**Replay is dry-run only, because replay runs the scorer, not a model.** Without
`--explain-dry-run`, `--replay` refuses to start. Dry-run builds no LLM backend, so a
replay at `1000x` cannot send a thousand times the rate-limited number of requests. It also
keeps the output deterministic. A dry-run set in your config file counts. `--replay` cannot
be combined with any live source.

**The export is deterministic.** Two replays of one capture with one configuration write
byte-identical `--export` files, and the test suite asserts it. That is what makes a `diff`
between two threshold settings mean something. In a replay the export writer waits for the
disk instead of dropping records. Timestamps in the file are capture time as a live run
would have stamped it: a line held by multi-line grouping is stamped up to
`--group-timeout` later than its journal entry. They are written in UTC whatever the
machine's time zone, so replay exports of one capture are byte-identical across machines in
different zones too (#71); a live export is not deterministic even on one machine. Fractional
seconds drop trailing zeros (`…:05Z`, `…:05.5Z`), so compare the times as times, not as
strings.

**`--replay-speed`** only paces the lines. `max` (the default) is for calibration. `1x`
replays in real time, which is for watching the TUI's cards appear when they would have.
Speed never changes what is flagged.

**Validated against a real capture once.** While fixing #37, a controlled experiment ran
on a real laptop for three hours, with a live `--journald` run beside it. Replaying the
recorded journal with the same binary and flags gave the live run's export record exactly:
kind, template, count at flag and reasons. That is one escalation on one host, so it is
evidence, not a proof. The bundled fixture (`internal/ingest/testdata/replay/basic.jsonl`)
is still synthetic.
