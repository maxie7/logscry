# Configuration

Everything common is a flag; `--config logscry.yaml` covers the full set; the one secret
(`LOGSCRY_API_KEY`) is environment-only. Precedence is defaults < file < flags.

Key flags:

| Flag | Default | What it does |
|---|---|---|
| `--demo` | off | Run the built-in demo stream as the only source: routine traffic, and one real fault about 17 s in; runs until you quit (since `TODO-VERSION`) |
| `--docker-all` | off | Follow all Docker containers, auto-attaching to new ones |
| `--docker-name <re>` | — | Follow containers whose name matches a regexp |
| `--docker-tail <n>` | `100` | Lines of history fetched per container on first attach (`all` for everything); a restarted container resumes after the last line read, until the container is removed |
| `--journald` | off | Follow the systemd journal (Linux; see below) |
| `--journald-unit <u>` | — | Follow only these units (repeatable, OR-combined); implies `--journald` |
| `--journald-priority <n>` | `7` | Priority floor: `0` emerg … `7` debug (`3` = errors and worse) |
| `--llm-url <url>` | local Ollama | OpenAI-compatible base URL |
| `--llm-model <name>` | `gemma2:2b` | Model to ask for explanations (`ollama pull gemma2:2b`) |
| `--llm-max-tokens <n>` | `300` | Cap on tokens per explanation |
| `--threshold <f>` | `1.0` | Escalate at or above this score |
| `--weight-novelty <f>` | `0.45` | Weight of a never-seen template — below the threshold, so new alone stays quiet |
| `--burst-min-count <n>` | `25` | Fewer than this many occurrences in the burst window is never a burst, whatever the ratio |
| `--baseline-half-life <d>` | `30m` | How fast a template's baseline forgets: an occurrence counts half as much after this long (`0`: lifetime average) |
| `--rate-limit <n>` | `10` | Global cap on LLM calls per minute (the cost cap) |
| `--explain-dry-run` | off | Show what *would* escalate; build no LLM stage at all |
| `--export <path>` | off | Append one JSON object per flagged anomaly to a file (see [Export](export.md)) |
| `--replay <file>` | — | Replay a recorded `journalctl -o json` capture on its own clock; needs `--explain-dry-run` (see [Replay](replay.md)) |
| `--replay-speed <s>` | `max` | Replay pacing: `max`, or a multiple of real time such as `1x` or `10x` |
| `--llm-anonymize` | off | Mask sensitive values before sending to the LLM (see [Anonymization](anonymization.md)) |
| `--llm-stream` | off | Fill card fields in as the model completes them (see below) |
| `--plain` | auto | Plain line output instead of the TUI |
| `--version` | — | Print the version and the Go toolchain that built it, and exit |

`--explain-dry-run` is the way to calibrate thresholds and to run in CI: it surfaces
every would-be escalation and, crucially, builds no backend and no worker pool — so no
request *can* be made.

**Reasoning models need more `--llm-max-tokens`.** A thinking model (e.g. `qwen3`,
`deepseek-r1`) can spend the whole default 300-token budget on its chain of thought and
return **empty** content with `finish_reason: length` — the escalation shows as
unavailable rather than explained. Raise `--llm-max-tokens` (say `1024`) for such models.
Non-reasoning instruct models like the default `gemma2:2b` are fine at 300.

A full annotated config lives at [`examples/logscry.yaml`](https://github.com/maxie7/logscry/blob/main/examples/logscry.yaml). Run
`./bin/logscry -h` for every flag.

## journald (`--journald`, Linux only)

`--journald` follows the systemd journal, so logscry can triage the host itself — units,
the kernel, the boot — and not only what runs inside a container. It works by running
`journalctl -f -o json --all` and decoding one entry per line, which is why the binary stays
pure Go and `CGO_ENABLED=0`: binding libsystemd would need cgo and would break the
cross-compiled darwin/windows builds. It needs `journalctl` on `PATH`, and journald
exists only on Linux.

Journal `PRIORITY` becomes the level severity scoring uses, so a unit that records a real
priority is scored honestly even when its text says nothing resembling a level token:

| PRIORITY | 0 emerg | 1 alert | 2 crit | 3 err | 4 warning | 5 notice | 6 info | 7 debug |
|---|---|---|---|---|---|---|---|---|
| level | `FATAL` | `FATAL` | `CRITICAL` | `ERROR` | `WARN` | `INFO` | *from the text* | `DEBUG` |

Entries at priority 3 and below are also tagged as **stderr**, matching how systemd
forwards a unit's stderr at 3 and its stdout at 6 — the same severity weight a container
line on stderr picks up. Because the journal's priority is structured metadata, it wins
over any level token in the message text: a unit that prints `INFO: shutting down` but
was recorded at priority 3 scores as the error it is.

Priority 6 is the exception, and it is the reason the column above says *from the text*.
Only services speaking the journal protocol set a priority themselves; a service that
merely prints to stdout has systemd record **everything** it says at 6, `ERROR:` lines
included. At 6 the journal is telling us where a line came from, not how bad it is — so
that is the one priority logscry does not treat as a level, falling back to reading the
message instead. Everywhere else the priority still wins.

> **What reading the message does and does not recover.** The same reading applies to every
> source, since stdin, subprocess and Docker supply no level of their own. It finds a level:
>
> - at the *start* of a line: `ERROR: ...`, `[ERROR] ...`, `level=error ...`, `ERROR - ...`;
> - after the line's own header columns (a timestamp, a pid, a `[thread]`, a source position, a
>   logger name). That covers the default plain-text layouts of Spring Boot
>   (`2026-01-15 10:23:45.123 ERROR 12345 --- [http-nio-8080] com.example.Foo : ...`), Logback,
>   Log4j2, Python's `asctime` formats, Celery, gunicorn, loguru, Go's `log` and `slog`, Ruby's
>   `Logger` (Rails), nginx (`[error]`), PostgreSQL and klog (`E0713 10:00:00.123456 ...`). The
>   line is not shortened, so its template is the one it always had;
> - under any of `level`, `lvl`, `severity`, or `log.level`, inside a JSON payload or anywhere
>   in a logfmt line (`time="…" level=error msg="…"`, the shape dockerd, containerd and Go's
>   slog write). A line counts as logfmt only if all of it is `key=value` pairs. In JSON,
>   `log.level` is read in both of ECS's spellings: the dotted key (`"log.level": "ERROR"`) and,
>   since `v0.12.40`, the nested one Spring Boot's structured logging writes
>   (`"log": {"level": "ERROR"}`). When a line carries both, the dotted key decides; logfmt has
>   only `log.level=`;
> - since `v0.12.41`, from the line a runtime opens a trace with, when nothing above gave a
>   level: Python's `Traceback (most recent call last):` and Java's `Exception in thread "…" `
>   are `ERROR`, Go's `fatal error:` is `FATAL`. A raised exception may have been caught and
>   logged by a service that is still up, so a new one escalates and a repeat stays quiet; after
>   `fatal error:` the Go runtime exits, so it escalates on its own, as `panic:` always has (it reads
>   as a leading `LVL:` token). Only the very start of the event's first line counts: Django's
>   `Internal Server Error: /…` line stays unread, and the traceback under it is its own event,
>   a chained one included, read as `ERROR`. A goroutine header on its own (`debug.Stack()`, a
>   `SIGQUIT` dump) gets no level.
>
> It does **not** read a level out of prose: a line that starts with an ordinary word gets
> none, whatever follows (the three trace openers above are fixed lines the runtimes print,
> not prose), and a bare upper-case level as a line's first word needs a separator
> after it (`ERROR - disk full` has a level, `PANIC button pressed` has none). The rule still
> takes a few prose shapes for a level: a level word that is the first word after numbers,
> brackets or a timestamp (`42 ERROR rows skipped`, `[cache] WARN threshold`), after a
> `word - ` column, or closing a bracket (`[see error]`).
>
> Left unread, deliberately:
>
> - **Chromium's level**, glued inside its bracket by colons
>   (`[pid:tid:time:ERROR:file.cc(N)] ...`). On a desktop it is browser chatter: on ten boots of
>   one laptop, reading it would take dry-run escalations from 59 to 141. Whether such lines
>   should count is a scoring decision, not a parsing one.
> - **ANSI-coloured lines.** An escape sequence ends the header, so a coloured level is not
>   read, even inside a bracket.
> - **Level words logscry does not know:** java.util.logging's `SEVERE`, `CONFIG` and `FINE`,
>   nginx's `alert` and `emerg`, .NET's `fail:` and `dbug:`, PostgreSQL's `LOG` and `DEBUG1`–`5`.
> - **A level after a word that is not a column:** a syslog file's host name
>   (`Jul 13 10:00:00 web app[42]: ERROR: ...`), Apache's `[core:error]`, a quoted `"ERROR"`, or
>   a lower-case `error` with nothing to set it apart.
> - **JSON levels in other shapes:** a number (pino's and bunyan's `"level": 50`), or a level
>   nested anywhere but ECS's `log` object (`"event": {"level": …}`, `"log": {"severity": …}`).
> - **Other runtimes' traces:** Ruby's `app.rb:3:in 'post': … (RuntimeError)`, .NET's
>   `Unhandled exception. …` and Node.js's `TypeError: …` get a level only from a token or the
>   source.
>
> Configure such a service to log JSON with a string level and it is read correctly. Levels at
> priority **5** (notice) and **7** (debug) are also left alone: both are non-default, so both
> are taken at their word, and a unit logging at either still loses a level its text reports.

Lines are tagged `journald:<unit>` (`journald:nginx`, `journald:kernel`), and `--journald`
composes with the other sources — `logscry --journald --docker-all` follows both.

> **Journal access.** Reading the **system** journal requires membership of the
> `systemd-journal` group, or root. Without it `journalctl` still runs and still
> streams — but only *your own session's* logs, with nothing from any system service.
> Nothing errors; you just see far less than you expected. Grant access once with
> this, then log out and back in:
>
> ```sh
> sudo usermod -aG systemd-journal $USER
> ```
>
> logscry checks for this at startup and says so in the status bar (or on stderr with
> `--plain`) when it detects a reduced view, but the check stays quiet when it cannot
> tell — so if `--journald` looks unexpectedly thin, this is the first thing to check.

## Streaming (`--llm-stream`)

By default logscry waits for the whole answer and the card flips from "explaining…" to
explained in one step. `--llm-stream` asks the provider for the answer as it is generated,
so each card field appears the moment the model finishes writing it — usually the summary
first, then the cause and the check.

**What it does not do: make the model faster.** The final explanation is identical either
way, parsed by the same code; only the moment fields appear changes. What you get is a
summary a few seconds earlier and a visible sign that a slow model is producing something
rather than hanging.

Two honest caveats. Intermediate updates depend on the model actually emitting the JSON
object it was asked for: a model that answers in prose has no completed *fields* to show, so
the card simply stays "explaining…" until the end (the final answer is unaffected). And if
the stream dies partway, logscry keeps whatever fields arrived and marks the card **`answer
incomplete`** — a half-finished verdict is worth reading, but not worth mistaking for the
model's final word.

`--plain` prints only the finished answer: a line-oriented consumer cannot rewrite a line it
has already printed.

It is off by default because support for streaming alongside `response_format` varies
between OpenAI-compatible servers. If yours rejects the combination logscry notices, drops
streaming, and retries without it, so the explanation still arrives.

## Exit status

| Status | When |
|---|---|
| `0` | The run finished: its sources ended, or it was stopped with Ctrl-C or `SIGTERM`. A source that failed along the way (`-- ./app` exiting non-zero, a Docker daemon that cannot be reached at startup) is reported on stderr or in the status bar, not in the status, and so are a line cut at 64 KiB, templates evicted at the table's bound (see [How it works](../README.md#how-it-works)) and a Docker events stream that breaks and is reconnected. |
| `1` | logscry could not run as asked (a bad flag or config file, `-h`, no log source, an export file it could not open, a TUI that failed), **or** the export lost records (see [When the file cannot keep up](export.md#when-the-file-cannot-keep-up)). |

The status is the same in `--plain` and the TUI: it describes the run and the file, not the
renderer, so a job checking it sees an incomplete export whichever way the output went.
