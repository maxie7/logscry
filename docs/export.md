# Export (`--export <path>`)

Everything in the [README](../README.md) puts anomalies on a screen. `--export anomalies.jsonl` puts them in a
file, one JSON object per line, so another program can have them:

```console
$ logscry --plain --export anomalies.jsonl -- ./myapp
$ jq -r 'select(.explanation.state == "explained") | .pattern' anomalies.jsonl
connection refused to <IP>:<NUM>
```

It works the same in the TUI and in `--plain`, and the file is appended to, never
truncated — a second run adds to the first. Without the flag no file is opened at all.

**One line per flagged anomaly, written when its explanation resolves.** An anomaly gets
its line when it reaches a terminal state: explained, explanation-unavailable, or
incomplete. Progressive `--llm-stream` updates never produce a line, and a template that
keeps recurring does *not* get a second one — it only bumps a counter in memory. A template
that escalates *again*, once `--cache-ttl` has passed, gets a second record of its own, with
its own counts and its own explanation, even when the model has not yet answered the first.

**The numbers are as-of-flag-time, not final totals.** `count_at_flag` and
`last_seen_at_flag` are what they were at the instant the anomaly crossed the threshold,
which is what the record is *about*. If that template has fired two hundred more times
since, the file will not say so — the keys are named the way they are so nothing pretends
otherwise. They count from the template's arrival in the table, so a template evicted at the
[bound](../README.md#how-it-works) and flagged again starts over: `count_at_flag` 1 and a later `first_seen`
under the same `template_hash`.

## Schema

Every key of a kind is always present (no `omitempty`), so a consumer can index without
checking. A record of an anomaly has these keys:

| Field | Type | Meaning |
|---|---|---|
| `kind` | string | `anomaly`, or `would_escalate` in `--explain-dry-run` (`export_incomplete` is below) |
| `template_hash` | string | The dedup key: the template's signature hash |
| `pattern` | string | The masked signature, e.g. `connection refused to <IP>:<NUM>` |
| `level` | string | Level of the line that fired, `""` if none was detected |
| `source` | string | e.g. `docker:api`, `stdin`, `proc:myapp`, `journald:nginx` |
| `count_at_flag` | number | Occurrences of this template **when it was flagged** |
| `first_seen` | string | RFC3339 in UTC (`…Z`); the template's first occurrence |
| `last_seen_at_flag` | string | RFC3339 in UTC (`…Z`); its last occurrence **when it was flagged** |
| `score` | number | The escalation score: exactly the decimal sum of the weights that fired, to nine decimal places, e.g. `1.35` |
| `reasons` | array | Why it escalated, e.g. `["novel template (first seen)", "level ERROR"]` |
| `explanation.state` | string | `explained`, `unavailable`, or `not_requested` (dry-run) |
| `explanation.summary` | string | One-line "what happened" |
| `explanation.likely_cause` | string | |
| `explanation.suggestion` | string | What to check or try |
| `explanation.truncated` | bool | `true` when the answer was salvaged from a stream that died — real, but short |
| `explanation.error` | string | Why the state is `unavailable`; `""` otherwise |
| `explanation.at` | string | RFC3339 in UTC (`…Z`); when that state was reached |

**`score` is the decimal sum of its weights from `v0.12.46`.** Before it, a sum could land
one step below its decimal value, because the weights were added in binary floating point. With
the default config the export printed `1.3499999999999999` for a new template at `ERROR` on
stderr, so `jq 'select(.score >= 1.35)'` dropped it, but no escalation decision changed. With a
threshold equal to a summed score, such as `--threshold 0.9` for stderr + `ERROR`, that score
never fired.

**`template_hash` and `pattern` changed for logfmt lines in `v0.12.0`.** Before it, a line
like `time="…" level=error msg="disk full"` was recorded as `time=<STR> level=error msg=<STR>`.
Now the message is kept, masked like any other text: `time=<STR> level=error msg="disk full"`.
A record from an earlier version will not match a `v0.12.0` record of the same event by hash.
No other line's hash moved.

**In `--explain-dry-run` the file records what *would* have escalated.** That mode calls no
model — it builds no backend at all — so those records carry `kind: "would_escalate"`,
`state: "not_requested"`, and no summary, cause, or suggestion. They are the calibration
artifact: sort by `score`, diff two threshold settings, without a model in the loop.
`jq 'select(.kind == "anomaly")'` keeps them out of anything counting real anomalies.

**The values are real, even with `--llm-anonymize`.** That flag masks what goes to a
*remote model*; it is not a redaction of logscry's own output. The terminal keeps the real
addresses and hostnames, and this file is just as local, so it keeps them too. The one
thing the record does not carry is a raw log line: `pattern` is the masked signature, which
is what lets the whole file go into a ticket or a CI artifact without auditing it first.

**Durability.** Each record is written and synced as it resolves, in full, so a run killed
mid-flight leaves a file whose every line still parses. If a write fails part-way the
partial bytes are rolled back and that one record is lost rather than the file's validity;
logscry says so on stderr on the way out.

## When the file cannot keep up

A live run never waits for the export file: ingestion matters more. The writer has a queue
of its own, and when a disk stalls for long enough to fill it (tens of minutes at the
default rate limit), the records that do not fit are lost. Replay is the exception: it
waits for the disk and loses nothing. Losing a record is never silent:

- **While the run is live.** With `--plain`, one line on stderr the first time it happens:
  `logscry: export: records are being lost — the export file is not keeping up; the total
  is reported at exit`. In the TUI, the same news as a background notice, and a status-bar
  field <code> · export lost N</code> with the running count (absent while nothing is lost).
- **At exit.** `logscry: export: N record(s) lost — the export file could not keep up`, and
  the exit status is 1 (see [Exit status](configuration.md#exit-status)), in `--plain` and the TUI alike.
- **In the file.** The last line says how many records the file is missing:

  ```json
  {"kind":"export_incomplete","records_lost":412,"at":"2026-08-29T15:00:04Z"}
  ```

  | Field | Type | Meaning |
  |---|---|---|
  | `kind` | string | `export_incomplete` |
  | `records_lost` | number | Records this run lost; the same number as the exit-time line |
  | `at` | string | RFC3339 in UTC (`…Z`); when the run wrote it, which places it among the records of other runs appended to the same file |

  It is written only when a record was lost, so a complete file holds its records and
  nothing else, byte for byte what it held before this kind existed. `select(.kind == "anomaly")` and `select(.explanation.state == "explained")`
  skip it; a plain line count (`wc -l`) includes it.

A count of lost records is a count of whole records. A record is an anomaly and its
explanation: when one is lost, so is the other, and a record never pairs the flag of one
escalation with the explanation of another.

**Exit is bounded when the disk is stuck.** At exit a live run drains its queue to the file
for as long as the file keeps accepting writes, however slowly. It gives up only when the
file has accepted nothing for **10 s**. The records still queued then are counted as lost,
the trailing record is not written, and stderr says so: `logscry: export: incomplete — the
export file accepted no write for 10s; gave up with N record(s) still queued; the trailing
export_incomplete record could not be written`. When the drain finishes but the trailing
record itself takes more than 2 s, stderr says that it could not be written. Replay waits
as long as it takes.

**After an incomplete export, discard a final line that doesn't parse.** When logscry gives
up, the record it was writing at that moment may be missing, complete, or cut short: a disk
stuck part-way through a write leaves a last line without its newline, which no one is left
to roll back. Every line before it is whole.
