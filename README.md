<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/logo-dark.svg">
    <img src="docs/logo-light.svg" alt="logscry" width="440">
  </picture>
</p>

# logscry

<p align="center">
  <img src="https://img.shields.io/github/go-mod/go-version/maxie7/logscry?label=go%20%E2%89%A5" alt="Minimum Go version">
  <img src="https://img.shields.io/github/license/maxie7/logscry" alt="License: Apache-2.0">
  <a href="https://github.com/maxie7/logscry/releases/latest"><img src="https://img.shields.io/github/v/release/maxie7/logscry" alt="Latest release"></a>
  <a href="https://github.com/maxie7/logscry/actions/workflows/ci.yml"><img src="https://img.shields.io/github/actions/workflow/status/maxie7/logscry/ci.yml?label=CI" alt="CI status"></a>
  <a href="https://codecov.io/gh/maxie7/logscry"><img src="https://img.shields.io/codecov/c/github/maxie7/logscry" alt="Coverage"></a>
  <img src="https://img.shields.io/github/last-commit/maxie7/logscry" alt="Last commit">
  <img src="https://img.shields.io/github/languages/code-size/maxie7/logscry" alt="Code size">
</p>

**Real-time, AI-assisted log triage. Silent on noise, speaks on signal.**

When a local stack breaks, say a `docker compose` of half a dozen services, you scroll through
thousands of routine lines to find the one that matters.

logscry tails a log or event stream as it happens, does cheap local scoring to tell
routine noise from genuine anomalies, and escalates **only** the anomalies to an LLM for
a short, structured explanation — while staying quiet on everything else.

logscry is not a log store or a dashboard (Loki, SigNoz, Graylog): it stores and indexes none of your
logs, it watches the stream while you do.

## Demo

![logscry demo](docs/demo.gif)

> _The GIF is added separately — see [RECORDING.md](https://github.com/maxie7/logscry/blob/main/RECORDING.md). To watch it live in
> ~30 seconds, run the [demo compose](https://github.com/maxie7/logscry/tree/main/examples/demo)._

Healthy traffic scrolls on the left. One real fault — a worker that can't reach Postgres
— escalates and lands as an explained card on the right, while the routine chatter around
it stays unremarked.

## What it is

logscry is a single-binary CLI/TUI for **dev-time log triage**. Point it at a running
local stack — a piped log file, a subprocess, or your Docker containers — and it watches
the stream in real time. Most log lines are routine; logscry collapses them into
templates and scores them locally. When something is genuinely novel, bursting, or
fatal, it sends that one event (with surrounding context) to an LLM and shows you a
concise **what happened / likely cause / what to check** card.

It is **not** an "LLM observability" product (those monitor AI applications — prompts,
tokens, output quality). It is the inverse: an LLM used as a tool to make *any* system's
logs understandable.

## How it's different

- **Real-time / streaming-native** — a live tail that flags anomalies as they appear, not
  a scan-on-demand report you run after the fact.
- **Source-agnostic** — stdin, a subprocess, Docker containers, or the systemd journal
  (NATS/Kafka later). Not tied to Kubernetes.
- **Local-first** — runs offline against a local [Ollama](https://ollama.com); your logs
  stay on your machine. No cluster, no SaaS, no account.

The closest comparable, [k8sgpt](https://github.com/k8sgpt-ai/k8sgpt), proves the demand
for AI-explained errors but is Kubernetes-specific and scan-based. logscry deliberately
takes the real-time, source-agnostic, dev-time lane it leaves open.

## Installation

**Download a binary** — no Go toolchain needed. Grab the archive for your OS and
architecture from the [latest release](https://github.com/maxie7/logscry/releases/latest)
and put `logscry` on your `PATH`. These commands fetch the latest release for `linux_amd64`;
for another machine, change that to `linux_arm64`, `darwin_amd64` or `darwin_arm64`. To pin a
version, replace the first line with `VERSION=X.Y.Z`.

```sh
VERSION=$(curl -fsSLI -o /dev/null -w '%{url_effective}' https://github.com/maxie7/logscry/releases/latest) &&
VERSION=${VERSION##*/v} &&
ARCHIVE=logscry_${VERSION}_linux_amd64.tar.gz &&
curl -fsSLO "https://github.com/maxie7/logscry/releases/download/v${VERSION}/${ARCHIVE}" &&
tar xzf "$ARCHIVE" logscry &&
chmod +x logscry &&
./logscry --version
```

Windows archives are `.zip`; macOS and Linux are `.tar.gz`. Every release also carries a
`checksums.txt`. Optionally confirm a download really came from this repo's release
pipeline — the archives ship with keyless GitHub build provenance:
`gh attestation verify "$ARCHIVE" --repo maxie7/logscry`.

**With Go** — if you already have a toolchain:

```sh
go install github.com/maxie7/logscry/cmd/logscry@latest
```

This builds with your own Go, 1.26.1 or newer, so the binary carries that toolchain's standard
library. The release archives are built with the toolchain `go.mod`'s `toolchain` line names, the
latest 1.26 patch release.

**From source** — for contributors, or to build a specific commit. The binary lands in `./bin/logscry`:

```sh
git clone https://github.com/maxie7/logscry.git && cd logscry
make build
```

## Quick start

These commands use `logscry` from your `PATH`; from a source build, type `./bin/logscry` instead.
Start with the built-in demo. It needs no Docker and no model:

```sh
logscry --demo --explain-dry-run
```

Two made-up services log routine lines, and about 17 seconds in, one card appears: the `worker` cannot
reach Postgres. Nothing else is flagged; `q` quits.

Then a dry run on the containers you already have running, which needs no model either:

```sh
logscry --docker-all --explain-dry-run
```

The stream scrolls on the left. On the right (below it, in a terminal under 100 columns), each kind of
line logscry would have asked a model about gets one card, with its score and the reasons; no cards means
nothing crossed the threshold. A new `ERROR` counts only after a warmup of 30 seconds and 100 lines; a
`FATAL` counts at once. Containers started later are followed too. Docker Engine must be 19.03 or newer
(API 1.40); an older daemon fails at once with `docker: list: … client version … is too new`.

Explanations use a local Ollama by default (`http://localhost:11434/v1`, model `gemma2:2b`). Pull the
model, then run the same command without `--explain-dry-run`:

```sh
ollama pull gemma2:2b
logscry --docker-all
```

The other sources work the same way, with or without a model. Run a program and watch its stdout and
stderr:

```sh
logscry -- ./myapp
```

Tail a log file (keys come from `/dev/tty`, so stdin stays free for logs):

```sh
tail -f /var/log/app.log | logscry
```

Follow the systemd journal, on Linux; without the right group you see only your own session's logs (see
[Journal access](docs/configuration.md#journald---journald-linux-only)). For one unit at warning and
above, use `--journald-unit nginx --journald-priority 4`; repeat `--journald-unit` for more:

```sh
logscry --journald
```

Point it at any OpenAI-compatible endpoint (OpenAI, Groq, …) with `--llm-url` and
`--llm-model`; the API key comes from the environment, never a flag or the config file:

```sh
export LOGSCRY_API_KEY=sk-...
logscry --docker-all \
  --llm-url https://api.openai.com/v1 --llm-model gpt-4o-mini
```

In the TUI: `Tab` moves focus between the two panes, `Enter` expands the selected card,
`t` toggles the live stream against the aggregated template table, `p` pauses rendering
while ingestion continues, and `q` quits. logscry falls back to plain line output on its
own when stdout is not a terminal, so piping and redirecting never see escape codes
(force it with `--plain`).

To see the same demo followed from real containers, use the
**[demo compose](https://github.com/maxie7/logscry/tree/main/examples/demo)**: one `docker compose up` and one
`logscry --docker-all`.

### From an AI coding agent

[`skills/logscry/SKILL.md`](https://github.com/maxie7/logscry/blob/main/skills/logscry/SKILL.md) teaches an agent (Claude Code, Cursor,
Codex and others that read the `SKILL.md` format) to run logscry itself: pick the source,
start with `--explain-dry-run`, bound a follow with `timeout`, read the `--export` file
instead of the screen, and ask before sending anything to a remote model. Copy the
`skills/logscry` folder into your agent's skills directory, for Claude Code
`~/.claude/skills/` or a project's `.claude/skills/`.

## How it works

```mermaid
flowchart TD
    subgraph SRC["Sources"]
        A1["stdin<br/>e.g. tail -f file"]
        A2["subprocess<br/>logscry -- ./app"]
        A3["Docker logs<br/>ContainerLogs + Events<br/>stdcopy demux"]
        A4["journald<br/>journalctl -f -o json --all<br/>PRIORITY to level"]
    end

    subgraph CORE["Pipeline core — single goroutine, owns state"]
        NORM["normalize<br/>detect JSON, level, message"]
        TMPL["template<br/>mask variables to a signature"]
        DEDUP["dedup + count<br/>template state map"]
        SCORE["score engine<br/>novelty / burst / severity"]
        DECIDE{"escalate?"}
        NORM --> TMPL --> DEDUP --> SCORE --> DECIDE
    end

    subgraph LLMS["LLM stage — async, never blocks ingest"]
        ESCQ["escalation channel"]
        POOL["LLM worker pool"]
        BACKEND["Backend<br/>OpenAI-compatible / Ollama"]
        EXPL["explanation<br/>summary / cause / suggestion"]
        ESCQ --> POOL --> BACKEND --> EXPL
    end

    subgraph TUIS["TUI — Bubble Tea"]
        TSTATE["TUI state"]
        RENDER["render"]
        PANE1["live stream pane"]
        PANE2["flagged-event cards"]
        TSTATE --> RENDER
        RENDER --> PANE1
        RENDER --> PANE2
    end

    ING["ingest goroutines<br/>one per source"]
    RING[("global ring buffer<br/>last M lines")]
    RL["global rate limiter<br/>token bucket"]
    CACHE[("explanation cache<br/>by template hash")]

    A1 --> ING
    A2 --> ING
    A3 --> ING
    A4 --> ING
    ING -->|chan LogLine| NORM
    NORM -. feeds context .-> RING
    RL -. gate .-> DECIDE
    CACHE -. gate .-> DECIDE
    DECIDE -->|no| TSTATE
    DECIDE -->|yes| ESCQ
    RING -. context .-> POOL
    EXPL --> TSTATE
```

**A line is at most 64 KiB.** Every source reads its lines through the same reader. A longer
line keeps its first 64 KiB, less a character the cut would split, so it is cut to *at most*
its first 64 KiB. The rest of it, up to its newline, is read and discarded without being held,
so one runaway line costs neither memory nor pipeline time. The cut line is then processed like
any other, by its head; nothing marks it in the text. The first time a line is cut, logscry says
so once: on stderr with `--plain`, in the status bar in the TUI. The total is printed at exit,
and the exit status is not affected. A Docker line's timestamp counts toward its 64 KiB. A
journald entry is cut before it is decoded, so a cut entry is no longer JSON and shows as its
raw text, with no unit or priority, and in a replay with no timestamp. No real capture has come
close: the longest of 70,783 journal entries was 4.2 KiB.

**The template table is bounded too.** logscry holds at most 50,000 templates, and at most 64 MiB
of their masked patterns and recent-occurrence times. Past either it evicts the least recently
seen, so a stream of distinct lines levels off at about 23 MiB of table with short lines and about
66 MiB with lines at the 64 KiB cap. Until `v0.12.38` the table grew for as long as the stream
ran (#126). Lines held in flight are separate: a stream of one template repeated at the cap levels
off at about 160 MiB. Ten real boots reached at most 3,108 templates and about 250 KiB of patterns,
so an ordinary host stays far from either number.

A template is never evicted while an answer is on its way to it, while it has a card, or inside
its explanation cache TTL. One that could burst right now (it has a baseline and was seen inside
the burst window) is held as well, unless the table is full of such templates and new ones keep
arriving, where the bound wins.

An evicted template that returns counts as new: its count, first-seen time, baseline and flag
history start again, and `count_at_flag` in the [export](docs/export.md#export---export-path) restarts with them.
New alone never escalates, however often it happens. An ERROR that returns scores 1.05 and does:
that is at most one more explanation per template per `cache_ttl`, and `rate_limit` still caps the
total. Inside its TTL a flagged error stays quiet, as it always has.

The first eviction is said once: on stderr with `--plain`, in the status bar in the TUI. The total
is printed at exit, and the exit status is not affected. The `templates` figure in the TUI counts
the templates held, not all those ever seen. There is no flag.

You can't call an LLM on every log line in real time — cost, latency, and noise all
forbid it. The interesting part is the pipeline that avoids doing so:

1. **Normalize** each line (JSON, logfmt or plain text) into a level and a message. A
   plain-text level is read at the start of the line or after the line's own timestamp and
   columns, or from the line a Python, Java or Go runtime opens a trace with; never out of prose.
2. **Template** it — mask the variable parts (`<NUM>`, `<IP>`, `<UUID>`, …) down to a
   signature, so `user 4821 failed` and `user 9933 failed` become one pattern. A JSON or
   logfmt line is templated on its keys: field names stay, the message (and logfmt's
   `error`) is masked like any other text, and other values become placeholders, so
   `level=error msg="disk full"` and `level=error msg="connection refused"` stay two
   templates.
3. **Dedup and count** by that signature, tracking first/last seen and recent rate.
4. **Score** it from independent signals — **novelty** (unseen, or unseen past a
   cooloff), **burst** (rate spiking above the template's own baseline), and **severity**
   (stderr / `ERROR|FATAL|PANIC|CRITICAL`).

Most of those signals are **boosters, not triggers**: they are weighted *below* the
threshold, so they raise a score without crossing it on their own. Only a burst and a
fatal-class level fire by themselves. That distinction is the whole calibration:

| | score | escalates? |
|---|---|---|
| A template nobody has seen before | 0.45 | no — a working host emits new benign templates all day |
| Routine `stderr` + `ERROR` chatter | 0.90 | no |
| A new template, at `WARN`, on stderr | 0.95 | no — the loudest a merely-*new* line gets |
| **A new template at `ERROR`** | **1.05** | **yes** — a new *failure* is the real signal |
| 25+ of one template in 10s, at 5× its own baseline | 1.00 | yes — a *change* in rate |
| `FATAL` / `PANIC` | 1.00 | yes — even during warmup |

A burst needs the count as well as the ratio. A template that appears every few minutes
has a baseline near zero, so *any* clustering of it reads as a huge multiple — and
event-driven systems log in clusters by construction: a CI job starts ten containers
inside a second. Ten lines in ten seconds is not a flood. At the default multiplier the
count gate is the same statement as *"don't trust a ratio measured against a baseline
below 0.5/s"*; templates busier than that are unaffected by it.

The baseline forgets: each occurrence counts half as much after `--baseline-half-life`
(default `30m`). A template that was chatty for hours and then went quiet can burst again
when it comes back at a multiple of its *recent* rate. A lifetime average never let it.
A template resuming at its own former rate is not a burst unless it was silent for about
70 minutes. A template younger than the half-life is scored exactly as by a lifetime
average, and `--baseline-half-life 0` restores that average everywhere.

Every number is a knob (`--weight-novelty`, `--threshold`, `--burst-min-count`, or the
`score:` block in `logscry.yaml`); nothing is hardcoded. Turn novelty back up to `1.0` if
you want every unseen template escalated on sight.

Only events at or above the threshold escalate — and even then only if they aren't
already explained (an **explanation cache** keyed by template hash) and a **global rate
limiter** allows it. That token bucket caps LLM calls per minute *regardless of log
volume*, so cost is bounded no matter how loud the stream gets. The LLM stage is an async
worker pool: a slow or dead model degrades one card to "explanation unavailable" and
never stalls the tail.

The design bias is deliberate: **fewer, higher-confidence escalations.** A tool that
cries wolf gets uninstalled after a day.

## Configuration

See [docs/configuration.md](docs/configuration.md#configuration).

### journald (`--journald`, Linux only)

See [docs/configuration.md](docs/configuration.md#journald---journald-linux-only).

### Streaming (`--llm-stream`)

See [docs/configuration.md](docs/configuration.md#streaming---llm-stream).

### Anonymization (`--llm-anonymize`)

See [docs/anonymization.md](docs/anonymization.md#anonymization---llm-anonymize).

### Export (`--export <path>`)

See [docs/export.md](docs/export.md#export---export-path).

#### Schema

See [docs/export.md](docs/export.md#schema).

#### When the file cannot keep up

See [docs/export.md](docs/export.md#when-the-file-cannot-keep-up).

### Replay (`--replay <file>`)

See [docs/replay.md](docs/replay.md#replay---replay-file).

### Exit status

See [docs/configuration.md](docs/configuration.md#exit-status).

## Known limitations (v1)

See [docs/known-limitations.md](docs/known-limitations.md#known-limitations-v1).

## Security

Report a vulnerability privately, never in a public issue: above all, a value that reaches the
model although `--llm-anonymize` is documented to mask it. [SECURITY.md](https://github.com/maxie7/logscry/blob/main/SECURITY.md) says how,
what is in scope, and what to leave out of the report.

## License

[Apache-2.0](https://github.com/maxie7/logscry/blob/main/LICENSE). See also [NOTICE](https://github.com/maxie7/logscry/blob/main/NOTICE).

Contributions are welcome — see [CONTRIBUTING.md](https://github.com/maxie7/logscry/blob/main/CONTRIBUTING.md).
