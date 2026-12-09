# Known limitations (v1)

- **Multi-line grouping is heuristic.** logscry folds stack traces and goroutine dumps
  into one event before templating — Python, Java, and Go traces each collapse to a
  single template, so a traceback no longer explodes into dozens of "novel" frames. The
  heuristic (indentation, frame markers, language cues) errs toward under-grouping, so an
  unusual continuation style may still split. A buffered event is flushed after
  `--group-timeout` (`group.timeout`, default `200ms`) of idle; set it to `0` to disable
  grouping entirely. A Go frame cue is a line that holds nothing but a source position: a
  path ending in `file.go:N`, optionally followed by the runtime's <code> +0x…</code> offset and the
  `fp= sp= pc=` that `GOTRACEBACK=system` appends, or an assembly frame's path ending in
  `file.s:N`, which always carries the offset. Such a line continues the event before it
  even with its indentation stripped. A line that cites a position among other text is an
  ordinary log line, so slog's `source=server.go:99`, logrus's `file="main.go:42"` and
  `log`'s `Lshortfile` prefix stay one event per line. Since `v0.12.42`, a chained Python
  traceback is one event (#171). Its two separator lines, `During handling of the above
  exception, another exception occurred:` and `The above exception was the direct cause of the
  following exception:`, continue a block that `Traceback (most recent call last):` opened, and
  the next `Traceback (most recent call last):` continues it when the last non-blank line was a
  separator. Each counts only as the whole line and only in that place: a separator after any
  other line, or with other text on its line, is its own event, and so are two tracebacks with no
  separator between them. A chain is still cut at 200 lines or 64 KiB, the bound on any one
  grouped event.
- **`--journald` needs `journalctl`, and journal access is a permission thing.** The
  source is Linux-only and shells out to `journalctl`, so it fails at startup on a host
  without it. More often it does something subtler: a user outside the `systemd-journal`
  group gets a *working* follow of their own session only, with no system-service logs
  and no error to explain why. See [journald](configuration.md#journald---journald-linux-only) for the
  one-line fix. There is no cursor: `-f` picks up from roughly now, so an event
  further back won't appear until it recurs. Record with `journalctl -o json --all` and use
  [`--replay`](replay.md#replay---replay-file) to score history.
- **Three IPv6 shapes are deliberately not masked in the pipeline's `<IP>` template mask.**
  The template mask requires a boundary before the match and at least two hex groups, because
  without that a C++ scope resolution operator reads as an address — `CNSSCertStore::CNSSCertStore` used to template as
  `CNSSCertStor<IP>NSSCertStore`, naming a function that does not exist. Three real shapes pay
  for that: single-group prefixes (`fe80::/64` templates as `fe<NUM>::/<NUM>`), the bare
  loopback (`::1` → `::<NUM>`), and an address glued straight onto the token before it
  (`peer:2001:db8::1` → `peer:<NUM>:db<NUM>::<NUM>`, which fragments per address rather than
  collapsing). All three mask *less* than ideal; none corrupts an identifier, which is the
  trade being made. The third was measured rather than assumed: in a 612-record journald
  capture from a host running Docker, a VPN client and a desktop session, all 38
  address-shaped tokens were preceded by a space, bracket or comma and none was glued to the
  token before it — so that gap is one no run has yet shown us paying, rather than a known
  cost we accepted. Expanded addresses, compressed addresses after a space or bracket,
  bracketed `[addr]:port`, CIDR suffixes, and all IPv4 are unaffected. **This is the template
  mask only.** The `--llm-anonymize` anonymizer is a separate detector set and masks all three
  shapes in full on the raw trigger and context lines — it must, because there under-masking is
  disclosure rather than fragmentation. By the time it reads the Template field, the pipeline has
  turned these shapes' digits into `<NUM>`; since `v0.12.37` it reads them there too (#135),
  unless a word character or other punctuation follows (#137). An address ending in a dotted quad (`::ffff:192.168.1.1`)
  is masked whole on the raw lines since `v0.12.25`, by a rule of its own beside the
  anonymizer's IPv6 pattern rather than inside it; until then it was masked only as far as
  `::ffff:192` and the remaining three octets were sent. On the Template field it arrives as
  `<IP>.<NUM>.<NUM>`, with nothing of the value left. The two IPv6 patterns stay two on purpose
  (#42), because each fails in the other's cheap direction;
  `internal/anonymize/ipv6_compare_test.go` runs both over one table and names every place they
  differ.
- **With `--llm-anonymize`, a C++ scope operator is redacted as an IPv6 address.**
  `CDBusNMHelper::GetDNSConfig failed` reaches the model as
  `CDBusNMHelper<IP_1>GetDNSConfig failed`. Where the name has hex letters next to the `::`, the
  placeholder takes them too: `CNSSCertStore::CNSSCertStore` goes as
  `CNSSCertStor<IP_1>NSSCertStore`. The card is not affected, because `Restore` puts the real name
  back. The cost lands on the model, which is asked about a symbol that does not exist and may
  explain the fault worse. This is a deliberate trade in the disclosure direction, and a sharper
  pattern cannot undo it: `e::C` inside `CNSSCertStore::CNSSCertStore` is a valid IPv6 address
  glued to a word character on both sides, so any rule that refuses it also refuses an address
  written the same way, and would send it. The template mask refuses these shapes, because there
  an over-match corrupts the card; here an under-match is disclosure. Decided in #42.
- **#137 — with `--llm-anonymize`, an address that begins with `::` and is glued to the
  token before it by `:`, or that ends in a dotted quad, is still sent when a word character or
  other punctuation follows it.**
  `peer:::ffff:0:0-y down` reaches the model as `peer<IP_1>:ffff:0:0-y down`, which sends the
  whole address. A match ending in `::` starts one colon early and takes the first colon of the
  address's own `::`, and what is left is a shape no rule matches, so the re-scan reads it as
  clean. Since v0.4.0. `v0.12.24` masks the address whole when a boundary follows it: a space,
  closing punctuation, `/`, `%`, a sentence dot, or the end of the line. It does not mask it when
  `-`, `_`, a letter, a dot inside a word, or other punctuation follows, because each of those can
  continue a value a later rule owns (a hostname, a key, a field separator). `v0.12.25` masks an
  address ending in a dotted quad whole on the same terms, glued or not, so it stops at the same
  characters: `peer ::ffff:10.0.0.5-x down` reaches the model as `peer <IP_1>.0.0.5-x down`, and
  a fifth octet, a dotted name or an address glued on by `:` after the quad leave it to the rules as
  they were. On the Template field an address the template mask leaves uncollapsed stops at the same
  characters: `peer:2001:db8::1-x` reaches the model as `peer:<NUM>:db<NUM><IP_1><NUM>-x`, which sends
  `db`. Affected: a `::`-led address written straight after a `:`, or an address ending in a
  dotted quad, followed by one of those characters. Not affected: every other address, and the same
  addresses followed by a boundary.
- **With `--llm-anonymize`, four shapes of a raw `/` in a URL userinfo are still sent, by
  design.** These are credential leaks. Since `v0.12.26` the authority is masked whole when the
  text shows that the `/` is inside a userinfo (#59). In these four shapes it cannot: each is also a
  legal URI, a host and a path, and masking it would mean masking every URL path that holds an `@`.
  They are sent exactly as before, since v0.4.0, and the fail-closed check reads them as clean:

  | shape | reaches the model as | sent | the legal URI it cannot be told from |
  |---|---|---|---|
  | a password that is all digits before the `/`: `postgres://user:1234/5@db` | `postgres://<HOST_1>:1234/5@db` | the password and the host | host `user`, port `1234`, path `/5@db` |
  | a username with a `/` and no password: `postgres://us/er@db` | `postgres://<HOST_1>/er@db` | the username's tail and the host | host `us`, path `/er@db`, as in `https://h/users/bob@corp.com` |
  | an `@` before the `/`: `postgres://user:p@s/s@db` | `postgres://<TOKEN_1>@<HOST_1>/s@db` | the password's tail and the host | userinfo `user:p`, host `s`, path `/s@db` |
  | a password that starts with `/`: `postgres://user:/ss@db` | `postgres://<HOST_1>:/ss@db` | the password and the host | host `user`, an empty port, path `/ss@db` |

  Percent-encode the `/` as `%2F`, as RFC 3986 requires, and each of the four is masked whole:
  `postgres://user:1234%2F5@db` goes as `postgres://<TOKEN_1>@<HOST_1>`. Affected: these four
  shapes. Not affected: every other raw `/` in a userinfo, and a percent-encoded `/`.
- **With `--llm-anonymize`, an escaped `:` or `@` is not read on the Template field of a
  plain-text or logfmt line.** These are credential leaks. Since `v0.12.27` a URL whose `/`, `:`
  or `@` is JSON-escaped is masked as if it were written raw (GHSA-p47p-xrhj-3x7p). On those lines
  the pipeline's template mask rewrites `\u003a` and `\u0040` to `\u<NUM>a` and `\u<NUM>`.
  `\u<NUM>` is also what it makes of `\u0022`, `\u0027` and `\u0026`, the quote, apostrophe and
  ampersand .NET escapes by default, so reading it as `@` would be a guess.
  `dsn=postgres:\/\/user\u003apass\u0040db\/app` sends the password and the host on the Template
  field. Affected: the Template field of a plain-text or logfmt line whose userinfo escapes `:` or
  `@`. Not affected: the raw trigger, source and context lines, where it is masked, and a JSON
  line, whose message field the pipeline decodes before templating.
- **With `--llm-anonymize`, a `\u` escape of any other URL character is not read.** No known
  encoder writes one. A host whose dots are written `\u002e` is masked up to its first one, and the
  rest is sent: `https:\/\/api\u002eacme\u002ecom\/v1` sends `acme` and `com`. The same goes for a
  userinfo that escapes a character other than `/`, `:` and `@`. Since v0.4.0. Not affected:
  `\/`, and the `\u` escapes of `/`, `:` and `@`.
- **With `--llm-anonymize`, an AWS secret access key with nothing beside it to identify it is
  sent.** These are credential leaks. The key has no prefix: forty characters of base64, which a bare
  run cannot tell from a hash or an identifier. Since `v0.12.29` it is masked after its name or
  after its access key id. It is sent:
  - alone, or beside anything else (`key …`);
  - after a name outside the list: `secret_key=`, `AWS_SECRET_KEY=`, Terraform's `secret_key`;
  - beside its key id when the field is not exactly forty characters, or when something other than
    a comma, `;`, `:`, `|` or whitespace separates them.

  The session token of temporary credentials (`AWS_SESSION_TOKEN=…`) is sent too. Since v0.4.0.
- **With `--llm-anonymize`, GitLab tokens are masked by an inferred shape.** GitLab documents the
  prefixes, and a minimum of twenty characters for a personal access token, but not the body's
  alphabet or length for the others. A body shorter than twenty characters is sent.
  `_gitlab_session=` is a session cookie, not a token, and is not masked.
- **With `--llm-anonymize`, only Twilio's SIDs are masked.** A Twilio Auth Token and an API key's
  secret have no prefix: thirty-two hex characters, sent as any hash is. A SID with a hex letter
  glued straight after it (`SK…deadline`) is a hex run longer than a SID, and is sent on the raw
  line. Since v0.4.0.
- **With `--llm-anonymize`, three kinds of webhook URL are sent.** Their path goes in the clear:
  - Slack's workflow and trigger webhooks (`hooks.slack.com/workflows/…`, `…/triggers/…`);
  - GovSlack's `hooks.slack-gov.com`;
  - a webhook URL percent-encoded inside another (`redirect=https%3A%2F%2Fhooks…`).

  A webhook path run straight into another URL's scheme (`…/services/T…/B…/<secret>x_https://…`)
  sends its last segment, which carries the scheme the URL-host rule reads. Since v0.4.0.
- **There are two "first seen"s, on two clocks, and they can disagree.** The card's `first`
  time and `--export`'s `first_seen` are **logscry's** clock: when logscry first processed
  the template. The age the model is told ("first seen N ago") is the **source's** clock: the
  trigger line's own timestamp minus the earliest one logscry has read for that template. On
  a backlog these diverge by design. Six lines a container logged over the last hour arrive
  in milliseconds on attach, so the model may say "for the past hour" while the card's
  `first` time is the moment logscry attached, two minutes ago. That is not a bug: the card
  says when logscry saw it; the model is told how long the source has been logging it. The
  age is a **lower bound**. It covers only what logscry read (`--docker-tail` history, the
  entries `journalctl -f` prints first), and it is left out for a first occurrence. On stdin
  and subprocess the source time *is* the read time, so a file piped in reports how long the
  read took. A template seen from sources with different clocks (a remote `DOCKER_HOST`
  beside local journald) is off by their skew. Before #72 the age subtracted one clock from
  the other.
- **If Docker's event stream breaks, logscry reconnects, and a few things can still be
  missed.** logscry learns about container starts, restarts and stops from the daemon's event
  stream. When that stream ends or fails (Docker Desktop restarting, a laptop waking up, a
  remote `DOCKER_HOST` behind a proxy or SSH tunnel that closes the idle connection), logscry
  says `docker: events lost, reconnecting (attempt N, next in Ds): <cause>`, on stderr with
  `--plain` and in the status bar in the TUI. It retries after 1 s, doubling to 30 s, for as long
  as it runs, and says `docker: events reconnected, M container(s) re-attached` once the daemon
  answers. It asks the daemon to replay the events it missed, re-lists the running containers,
  and resumes each from the last line it read: no line arrives twice, and lines logged during
  the gap arrive late rather than not at all. It also lists every container, stopped ones
  included, to forget the position of each one removed during the gap, which the replay may no
  longer hold. Other sources keep running throughout. If these
  notices come faster than they can be shown (a paused pager, a stalled terminal), the surplus
  is dropped rather than waited for, and the count is printed at exit. What can still be missed:
  - **A container that starts and exits during a long gap.** The daemon keeps only its last 256
    events, of every kind (healthchecks and `docker exec` included), so on a busy host that may
    be well under a minute. A container still running when logscry reconnects is always found.
  - **A `--rm` container that starts and exits during the gap**, however short: its log is
    removed with it.
  - **Lines written while the daemon itself is down or restarting.** They may never reach the
    container's log, and logscry can only read the log.
  - **With a remote `DOCKER_HOST` whose clock is off**, a container that started and exited
    during the gap: logscry tells the gap's events from new ones by its own clock.

  A daemon that cannot be reached when logscry starts is not retried: the error is shown at
  once and the Docker source ends.
- **`--docker-tail` defaults to 100 lines** of history per container on first attach. An
  event further back than that won't appear until it recurs — use `--docker-tail all` for
  the full backlog. A restarted container is not read from its tail again: logscry resumes
  after the last line it read. One edge: a container that delivered nothing before it
  restarted is re-attached like a first attach, so with `--docker-tail 0` the lines it logs
  between the restart and the re-attach (milliseconds) are lost. logscry keeps that position
  for as long as the container exists, stopped or not, and forgets it once the container is
  removed (`docker rm`, or `--rm` as it exits), since a removed container can never restart.
  Until `v0.12.44` it kept one position per container ID for the whole run, about 210 bytes
  each, so a host churning containers (`docker run --rm` loops, CI runners) grew it without
  end (#165).
- **The status bar's source list grew with each distinct name until `v0.12.39`.** From
  `v0.1.0` it kept every name seen for the whole run and sorted it on each snapshot (#163). A
  subprocess or stdin adds one name. Docker adds one per distinct container name, so Compose stays
  small while `docker run --rm` with generated names adds a `docker:<name>` per container. A
  journald entry names its own source, so a program logging under many identifiers could grow the
  list at will: 200,000 names held 11 MiB and cost 32 ms a snapshot. The list now holds the 4,096
  most recently seen names, and at most 256 KiB of them, which ten real boots never approached (52
  names, 1,126 bytes). That bounds this list and nothing else.

  Once a name has been dropped the TUI says `4,096+ sources`, and fewer under the byte bound. That
  is a lower bound: how many names a run has seen is not known, because counting them would take
  a memory of every name. The first drop is said once in the status bar. The evictions are totalled
  at exit, where a name that returns and goes again counts again, and the exit status is not
  affected. Lines, scores, cards and the export carry their own names and are not affected.
  `--plain` keeps no list, so none of this applies to it.
- **Multi-line grouping walked every buffer on each line until `v0.12.45`.** Each source and
  stream with a line pending has its own grouping buffer until it goes idle or its next event
  starts, and each line walked and sorted all of them (#166). A journald entry names its own
  source, so an invented live stream of distinct names was grouped at about 14,400 lines/s, against
  about 1.1 million from one source. A `--replay` capture with many names on one timestamp never
  goes idle, so every buffer lasted to the end of the file: 57 s for 80,000 names. A line now costs
  the same however many buffers are held: 1.5 million lines/s for that live stream, and 0.72 s for
  that capture, against 0.69 s with grouping off (`--group-timeout 0`).

  The buffers are bounded too: at most 4,096, holding at most 16 MiB of text and source names.
  Ten real boots held at most 20 buffers and 17,544 bytes at once. Past either bound the buffer
  touched longest ago is flushed early. No line is lost, but a stack trace still arriving on that
  stream continues as a second event. The first early flush is said once, on stderr with `--plain`
  and in the status bar in the TUI. The total is printed at exit, and the exit status is not
  affected.
- **A capture recorded without `--all` has lost its long journald messages.** Without
  `--all`, `journalctl -o json` writes any field over 4096 bytes as `null`, and the message is
  not in the file at all. That limit is journalctl(1)'s; systemd's `logs-show.c` applies it to
  the field's name, `=` and value together (`>= 4096`), and on a real boot a 3,604-byte field
  was printed and a 5,008-byte one written as `null`. `--replay` keeps the rest of such an entry, its `journald:<unit>`
  tag, the level from its priority and its own time, and shows
  `logscry: message not recorded (journalctl -o json prints a long field as null without --all)`
  in place of the text. The `logscry:` prefix marks the line as logscry's, not the unit's. All
  such entries share that one template, whatever their unit. Re-record with
  `journalctl -o json --all` to keep the messages. `--journald` itself runs with `--all` and is
  not affected.
- **A journald entry whose JSON line passes 64 KiB is shown as its raw JSON head.** Like any
  line, it is cut at 64 KiB and announced (see [How it works](../README.md#how-it-works)). The cut entry is
  no longer JSON, so it is tagged `journald`, gets no level from its priority, and carries the
  time logscry read it; in a replay it is counted untimed. A unit's stdout cannot reach that
  as plain text, since journald splits a stdout line at 48K, but a binary or heavily escaped
  one can: JSON writes a non-UTF-8 byte as up to four characters. A message sent through the
  journal protocol or syslog has no such split. On the one boot measured with `--all`, 4,666
  entries, the longest line was 5,646 bytes.
- **Reasoning models need a higher `--llm-max-tokens`.** A thinking model (e.g. `qwen3`,
  `deepseek-r1`) can spend the whole default budget on its chain of thought and return
  empty content with `finish_reason: length`. Prefer a plain instruct model such as
  `gemma2:2b`, or raise the cap (see [Configuration](configuration.md#configuration)).
- **On a terminal that answers nothing, the TUI waits up to 1 s before it starts.** The TUI asks
  the terminal for its background colour (OSC 11), which picks its light or dark palette. A
  terminal answers at once, and one that cannot report its colour still answers the
  cursor-position query sent with it. Only something that answers neither, such as `script` with
  no terminal behind it or a bare serial line, makes the TUI wait out the 1 s bound. It then
  assumes a dark background, or takes it from `COLORFGBG`. An answer that arrives later reaches
  the TUI as typed input, and contains no key logscry binds. `--version` and `--plain` ask the
  terminal nothing and never wait (#155).
