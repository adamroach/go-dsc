# go-dsc

A modern Go interface to the DSC IT-100 serial integration module for DSC
PowerSeries alarm panels.

- Module: `github.com/adamroach/go-dsc`
- Go: `go 1.27.0` minimum, toolchain pinned to `go1.27.5` in `go.mod`. The
  system Go at `/usr/local/go` is older (1.24.2); `GOTOOLCHAIN=auto` makes the
  `go` command switch to 1.27.5 automatically inside this module.

## Goals

- Provide **reusable components** that other projects can import, not only a
  daemon. Public API design matters: keep exported surfaces small, documented,
  and free of application-specific assumptions (config files, logging setup,
  process management).

## Repository layout

- Top-level directories: public, general-purpose library packages meant for
  import by other projects, one package per directory (e.g.
  `github.com/adamroach/go-dsc/it100`). There is no Go package at the repo
  root and no `pkg/` directory.
- `cmd/<name>/`: binaries (`package main`). Keep these thin: wire library
  packages together, handle flags/config/signals.
- `internal/`: packages shared by this repo's binaries that are not part of
  the public API.

## Architecture

The original plan (all its steps are done) is summarized here:

| Path | Visibility | Role |
|---|---|---|
| `protocol/` | public | Pure codec: framing, checksum, one typed struct per message. No I/O. |
| `transport/` | public | `Dialer` interface; serial (`go.bug.st/serial`) and TCP dialers. |
| `it100/` | public | Client over any `io.ReadWriteCloser`: one-at-a-time command queue with ACK timeout, reconnect with backoff, events. |
| `it100/it100test/` | public | In-memory simulated IT-100 for tests, ours and other projects'. |
| `panel/` | public | Panel state model (zones, partitions, keypad, labels, troubles); `Apply(msg) []Change`. |
| `api/dsc/v1/` | public | gRPC `.proto` and generated Go code. |
| `internal/config/` | internal | Viper: YAML file + `DSC_*` env vars + Cobra flags → typed `Config` struct. |
| `internal/daemon/` | internal | Lifecycle: `signal.NotifyContext` + `errgroup`. |
| `internal/eventbus/` | internal | Bounded fan-out; slow subscribers are dropped, never block the panel. |
| `internal/hooks/` | internal | Exec hooks (argv only, no shell; JSON on stdin; env vars) and webhooks. |
| `internal/view/` | internal | The panel as API clients see it: model, activity, watch, validated commands. |
| `internal/httpapi/` | internal | REST + SSE on stdlib `ServeMux`; embedded web dashboard. |
| `internal/grpcapi/` | internal | gRPC `PanelService`. |
| `internal/mqttbridge/` | internal | `eclipse/paho.golang` autopaho; optional Home Assistant discovery. |
| `internal/mcpapi/` | internal | MCP (Streamable HTTP) at `/mcp` on the HTTP listener, via `modelcontextprotocol/go-sdk`. |
| `cmd/dscd/` | binary | Daemon (Cobra). |
| `cmd/dsc/` | binary | CLI client over gRPC (Cobra). |
| `cmd/it100sim/` | binary | Simulator over TCP for development without hardware. |

Rules:
- Dependencies only point down: `protocol` ← `it100` ← `panel` ← `internal` ←
  `cmd`. `protocol`, `it100` and `panel` use the standard library only.
  Third-party dependencies belong in `transport`, `api`, `internal` and `cmd`.
- Only `internal/config` touches Viper. Everything else receives typed config
  structs or functional options.
- Logging: **zap** (`go.uber.org/zap`) in `cmd/` and `internal/`; **slog** in
  public libraries.
  - Public libraries never log globally and never import zap. They take a
    `*slog.Logger` option (default: discard).
  - The daemon builds one `*zap.Logger` from config and hands libraries
    `slog.New(zapslog.NewHandler(logger.Core()))`
    (`go.uber.org/zap/exp/zapslog`), so all output goes through zap.
  - When daemon code logs a `protocol.Message` with zap directly, never use
    `zap.Any`: it reflects over the struct and would print access codes. Use
    `zap.Stringer` or a helper in `internal/` built on the message's redacting
    `String`/`LogValue`.
- Access codes are secrets. Message `String()`/`LogValue()` redact them, and
  config allows `*_file` and env-var sources.
- Don't copy `../dsc-alarm/dscd/scripts/`: they contain live IFTTT keys, email
  addresses and phone numbers.

Build order: protocol → transport/it100/it100test → panel → config + `dscd
serve` + hooks → HTTP/SSE + keypad → gRPC + `dsc` → MQTT → `it100sim`.

## Reference: the legacy implementation (`../dsc-alarm`)

An old (2009–2014), unfinished C++/Perl implementation, kept in a Subversion
checkout. We are using it as a reference, not porting it line by line.
BSD-2-Clause licensed (`COPYING.txt`), copyright Adam Roach.

- `dscd/`: the C++ daemon (`dscd`).
  - `It100.{h,cpp}`: serial link to the IT-100; command/LED/baud enums;
    framing and checksum.
  - `Command.{h,cpp}`: one class per IT-100 command/event (~5,500 lines, the bulk
    of the protocol knowledge).
  - `CommandProcessor.{h,cpp}`: local TCP socket (default port 53280) for
    command-line tools and the virtual keypad; serves alarm status.
  - `Config.{h,cpp}`, `dscd.conf.dist`: INI-style config: `[main]` (device,
    baud, sync_time, port, shell), names for zones (up to 64), partitions (up
    to 8), users (42), wireless keys and keypads; per-partition access codes;
    syslog settings; external scripts run on events.
  - `scripts/`: Perl event-handler examples (zone checks, motion lights, IFTTT,
    growl).
- `web-keypad/`: CGI virtual keypad with PK5500 keypad images.
- `TODO.txt`: known problems with the old code that are worth avoiding here:
  - sync the baud rate and drain the serial buffer on startup
  - access-code handling when the panel asks for one
  - periodic time sync with the panel
  - reload config on SIGHUP
  - 100% CPU spin when the serial device disappears (e.g. USB unplugged):
    handle device loss and reconnect cleanly
  - commands 826 and 828 were broken in the old `It100` class
- `notes.txt`: home-automation ideas (HVAC rules driven by zone and arm state).
  These are application ideas, not library scope.

## IT-100 protocol notes

- ASCII frames: 3-digit decimal command code + data + 2 hex-digit checksum +
  `\r\n`. The checksum is the sum of the bytes of command + data, truncated to
  8 bits and written as uppercase hex.
- Supported baud rates: 9600, 19200, 38400, 57600, 115200 (enum values 0–4 for
  command 080, `BAUD_RATE_CHANGE`).
- Command codes below 500 are application → IT-100; 500 and above are
  IT-100 → application (e.g. 500 ack, 501 command error, 502 system error).
  `It100.h` and `Command.h` have the full lists.
- **Reference:** `docs/it-100-user-manual-en.pdf`, the DSC IT-100 Data
  Interface Module Developer's Guide (29007363R003, 2010). It is the
  authority for codes and layouts; extract it with
  `pdftotext -layout docs/it-100-user-manual-en.pdf -`. Its appendix C worked
  examples are golden frames in `protocol/frame_test.go`. Known errata:
  - It prints `0961h=015EB`, but that checksum is for an uppercase `H`.
  - It lists Partition Ready as 626; the code is 650.
  - It describes the time-stamp prefix as "8-digit (hhmmMMDDYY)". The real
    panel sends `hh:mm:ss ` (verified 2026-12-10), which `protocol.Decode`
    skips.
- Facts from the manual that the old code got wrong or didn't know:
  - 826/828 are the wireless-key and handheld-keypad low-battery
    *restores*. The old enum called them `RESTORE`/`RESTORED`, which caused
    the bug in the old TODO.
  - 896/897 are Keybus Fault / Restore. Every status reply includes one.
  - Code Send (200) carries **partition + code**, e.g. `200112348D`. The old
    `It100::codeSend` was right.
  - Arm/disarm with code (033/040) need **6 digits**; pad 4-digit codes with
    `00`. `it100.Client` does this.
  - Each Key Pressed (070) must be followed by a break key `070^`. A long
    press holds for 1.5s before the break. `Client.PressKeys`/`LongPress` do
    this.
  - Temperatures (561/562/563 and 096) are 3 decimal digits of a byte whose
    top bit is the sign, range -127..127 (spec field kind `temp`). This is
    sign-and-magnitude per the manual's range; **unverified, as there are no
    thermostats on our panel**.
  - Ring Detected (560) carries a 10-digit `hhmmMMDDYY` time.
  - The IT-100 doesn't buffer events while the application is down; after
    reconnecting, only a status request recovers state.
  - Factory baud reset: disconnect Keybus, jumper DB9 pins 2-3, reconnect,
    wait for the LED to flash, then remove the jumper → 9600.
  - The status reply does **not** list Partition Armed (652). How an armed
    partition reports after reconnecting is **unverified** (it needs arming).
- Observed on our panel (2026-12-10; IT-100 firmware `010102` on
  `/dev/ttyUSB0`, already at 115200; the legacy daemon is offline so we can
  use the board):
  - All frames decoded with valid checksums and no warnings.
  - Status reply order: `908`, `897`, partition ready/not-ready for
    partitions **1 and 2**, trouble LED per partition, nine `903` LED states,
    `609`/`610` for **all 64 zones**.
  - Labels 1–67, 101–108 and 120–151 (107 in all), 32 characters,
    space-padded. Broadcasting them takes about 11s, and acknowledgements of
    other commands are interleaved with them.
  - **The panel's labels are factory defaults** ("Zone    01", "System",
    "Partition 2"), so real names must come from config.
  - The LCD arrives as one `901` at line 0, column 0, with all 32 characters.
  - A door open produced `651` not-ready + `609`, then `610` + `903` ready
    LED + `650` ready.
  - The keypad trouble LED is on for both partitions, though no trouble
    events (800s) were reported.
  - `panel/testdata/it100-capture.txt` is a real capture (status, labels,
    time-stamped frames) replayed by `TestReplayCapture`.

## The `protocol` package

- `protocol/messages.spec` is the single source of truth: one line per
  message with code, Go name, title, doc and field layout (format documented
  at the top of the file). `make generate` runs `internal/cmd/protocolgen`
  (logic in `internal/protocolgen`) to write `protocol/messages_gen.go`. Never
  edit the generated file. `TestGeneratedCodeIsCurrent` fails if it is stale.
- Hand-written parts: `frame.go` (Encode/Decode, checksum, errors, `Raw`),
  `fields.go` (field reader/writer used by generated code), `types.go`
  (`Code`, enums, `PanelTime`).
- Messages are comparable value structs, so tests can use `==`. An unknown
  code decodes to `Raw`. Malformed data returns `*DecodeError`, which wraps
  `ErrMalformed`.
- Fields marked `!` in the spec (access codes) are redacted by the generated
  `String` and `LogValue`. `TestSecretsRedacted` guards this.
- `FuzzDecode` checks decode → encode → decode round trips; run it with
  `make fuzz FUZZTIME=5m`.

## The `it100` and `transport` packages

- `it100` declares the interfaces it needs (`Dialer`, `BaudSetter`,
  `InputFlusher`). `transport.Serial`/`TCP` satisfy them structurally,
  without either package importing the other. This keeps `it100` on the
  standard library only (`transport` pulls in `go.bug.st/serial`).
  `transport_test.go` asserts the interfaces match.
- `Client.Run` loops over sessions: dial → flush input → startup → serve,
  with backoff that doubles from 1s to 1m and resets after a healthy session.
  A session ends on any read or write error. `bufio.Scanner` turns endless
  empty reads from a vanished USB device into `io.ErrNoProgress`, so the
  client reconnects instead of spinning (old TODO #13).
- One writer goroutine sends one command at a time and waits for `500` with a
  matching code (or `501`) or the ACK timeout. A lost ACK fails that one
  command with `ErrAckTimeout`; the queue keeps moving.
- Startup: with `WithBaudRate` on a `BaudSetter` connection, probe with `Poll`
  at the target speed, then at the others; if the module answers at another
  speed, send `BaudRateChange` and switch. This replaces `set-baud.pl`.
  Otherwise just `Poll`. Then: time stamps off, optional time sync, virtual
  keypad on/off, labels request, status request.
- Handlers (`OnMessage`) run synchronously on the read goroutine, in order.
  They must not block; the daemon's event bus does buffering.
- `it100test.Sim` is a fake panel on `net.Pipe` with a simulated baud rate
  (mismatched traffic is garbled). Client tests run in `testing/synctest`
  bubbles, so timeouts and backoff run on a fake clock with no real sleeps.

## The `panel` package

- `Panel.Apply(msg) []Change` updates state and returns diffs: `ZoneChange`,
  `PartitionChange`, `KeypadChange`, `TroublesChange`, `ThermostatChange`,
  each with `Old` and `New`. It computes changes by comparing name-resolved
  views before and after, so renames (`SetNames`, new labels) produce changes
  too. Non-state messages (InvalidAccessCode, key alarms, ...) produce none;
  daemon hooks act on protocol messages directly.
- Names: config override → panel label (whitespace collapsed) unless it is a
  factory default → "Zone N"/"Partition N"/"User N". `Named` says whether a
  real name exists, e.g. to decide which zones to expose to Home Assistant.
- The first report of a zone or partition sets `Seen`/`Present` but not
  `Changed`; `Changed` is set only by later changes in `Open`/`Armed`. A zone
  change with `Old.Seen` true is a real event; one with `Old.Seen` false is
  the initial status report.
- `History`/`WithHistory` carry what a status report can't restate (zone and
  partition `Changed`, `LastUser`) across restarts. An entry is used at the
  first report only if the reported state matches the saved one; otherwise
  the change happened while down, at an unknown time, and stays zero.
- `PartitionReady` implies disarmed (ready = can be armed now).
- `Zone`, `Partition`, `Keypad`, `Thermostat` are comparable; `Troubles`
  holds slices and has an `equal` method.

## The daemon (`cmd/dscd` and `internal/`)

- `internal/config`: `Load(path, flags)` is the only place Viper is used.
  - Precedence: file, then `DSC_*` env (`.`→`_`), then flags (`FlagKeys`).
  - Every scalar key needs a default, or AutomaticEnv won't see it.
  - `finish` reads `*_file` secrets and fills per-hook defaults.
  - `Validate` reports every problem at once.
  - `Redacted()` and `Map()` back `dscd config print`.
  - `RestartNeeded` lists changes that a SIGHUP can't apply.
- `internal/logging`: zap from config, `Slog` for libraries, and `Message`,
  a redacting zap field for protocol messages.
- `internal/eventbus`:
  - `Event` holds a message (or a `Link` up/down), its panel changes, the
    resolved zone/partition/user names, and `Report`.
  - `Publish` never blocks; a full subscriber drops events and counts them.
  - `Report` is true for messages that only restate or first establish
    state, i.e. the status report after every connect. Alarms and faults
    are never reports, so one already in progress at connect still fires.
- `internal/hooks`:
  - Exec hooks are argv only, with the JSON `Payload` on stdin and `DSC_*`
    env vars (`DSC_EVENT`, `DSC_ZONE_NAME`, `DSC_FIELD_<NAME>`, ...).
    Their output is capped at 4KB and logged.
  - Webhooks retry 5xx/429/network errors with doubling delay; other 4xx
    fail at once.
  - Filters: events (snake-case names or codes), zones, partitions, and
    `status_reports` (default false, so a reconnect doesn't fire 64
    `zone_restored` hooks).
  - `max_concurrent` bounds running hooks.
  - `exclude_zones` works on every hook.
  - `zone_left_open` (`leftopen.go`): dscd's own event, not an IT-100
    message (`eventbus.Event.LeftOpen`, code 0, info severity). A hook
    sets `after` (and optionally `repeat`). `LeftOpen` follows zone changes on
    the bus and publishes events back to it, so they also reach the log
    and activity feed. Behavior:
    - It fires once per distinct (after, repeat), for zones some such hook
      wants. `matches` then pairs each event with its hooks by schedule.
    - Times count from the zone's `Changed`, so they survive restarts with
      `state_file`.
    - Each zone tracks `checked`, the time up to which schedules have been
      handled. Times before dscd saw the zone open, or before a reload,
      don't fire, so restarts don't repeat alerts.
    - Paused while the link is down and for `LinkSettle` (30s) after it
      comes up. A missed time then fires once, late.
    - Tests run on synctest's fake clock.
- `internal/daemon`:
  - Wires client → `panel.Apply` → `eventbus.New` → log + publish.
  - Answers Code Required from `access_codes`.
  - `panel.state_file` (`state.go`): loads `panel.History` at startup (a
    missing or corrupt file just means no history), saves it 2s after
    changes that touch it and on shutdown, atomically (temp + rename).
    `init/dscd.service` has `StateDirectory=dscd` for
    `/var/lib/dscd/state.json`.
  - `Reload` applies names, codes, hooks and log level.
  - Log levels: alarms, troubles and errors are warn; LED/LCD/ack/labels are
    debug; status-report restatements are debug.
- `internal/eventbus` also classifies severity (debug/info/trouble/alarm),
  shared by the daemon's log levels and the dashboard's activity feed.
- `internal/httpapi`: REST + SSE + embedded dashboard (`web/`, vanilla
  HTML/CSS/JS, no build step). Routes are listed in the package doc.
  - JSON is its own snake_case model (`model.go`), not `panel` structs.
  - `GET /api/v1/events` sends `state` first, then `zone`, `partition`,
    `keypad`, `troubles`, `thermostat`, `link` and `activity`. If the
    subscriber dropped events, it resends `state`.
  - Auth: with `http.token`, `/api/v1` needs a Bearer token or the session
    cookie set by `POST /api/v1/login`. The cookie holds an HMAC of the
    token, is HttpOnly and SameSite=Strict, and changing the token ends
    sessions. Failed logins are rate limited globally (10/min).
  - Hardening: `http.CrossOriginProtection` guards writes, and POSTs must
    be JSON. A strict CSP means no inline script or style. Config refuses
    a non-loopback listen without a token.
  - Commands fail at once with 503 when the IT-100 is down, because
    `it100.Client.Send` waits for a reconnect, and are bounded at 15s.
    202 means the IT-100 acknowledged the command; the outcome (e.g.
    Invalid Access Code) arrives as events.
  - Disarming always needs a code from the user. The configured access
    codes only answer the panel's Code Required.
  - Dashboard features:
    - Partition cards with Stay/Away/Night and a Disarm pinpad.
    - A zone grid with All/Open/Attention filters. Unnamed zones get
      compact tiles; once any zone is named, the rest hide behind a toggle.
    - System card. When the trouble LED is on but no trouble was reported,
      it says so and points to `*2`.
    - Keypad with the LCD, LEDs, long-press, and function keys (always
      held). Panic buttons fire only after a 3s hold.
    - A closed zone that was open recently gets a cyan tint (orange means
      open). Its strength falls on a log-time scale, full until 1m and gone at
      12h (`zoneRecency`). It uses `changed`, which survives restarts only with
      `panel.state_file`.
    - Activity feed; clicking a zone filters it.
    - Installable as a PWA: `manifest.webmanifest` (loaded with
      `crossorigin="use-credentials"` so proxy HTTP auth works), PNG icons
      made from `icon.svg` with ImageMagick (`convert -background none
      -density 768 icon.svg -resize 512x512`; the maskable and apple icons
      use the same art without the rounded corners), and `sw.js`. The
      worker fetches the app shell network-first, falling back to its cache
      when offline. It never touches `api/`. `TestPWAAssets` checks the
      files it names exist.
    - Optional browser notifications. On phones, cards are reordered by
      urgency.
    - A quiet pop on zone open (higher) and close (lower), synthesized
      with Web Audio (`pop`). The speaker button mutes it; the choice is in
      `localStorage` (`dscd.muted`). Browsers allow audio only after a
      click or key press on the page (or for an installed PWA), so the
      `AudioContext` is created on the first one.
  - Every URL in `web/` is relative (`api/v1/...`, not `/api/v1/...`), so
    the dashboard works behind a proxy prefix such as `/dsc/`.
    `TestDashboardPathsRelative` enforces it.
  - Visual checks: headless Firefox through `geckodriver` WebDriver
    (Firefox is a snap and can't read `/tmp`), with the sim behind a TCP
    listener.
- `internal/view`: the one place the APIs' behavior lives.
  - `Service` owns state, activity history, link tracking and `Watch`
    (full state, then updates; resent after drops; optional heartbeat).
  - Commands do validation, the connected check, the 15s bound and audit
    logging (`WithCaller`). They return `*view.Error` with a `Kind`, which
    httpapi maps to HTTP statuses and grpcapi to gRPC codes.
  - Add API behavior here, not in either server.
- `api/dsc/v1/panel.proto` → generated `*.pb.go` (committed).
  - `make generate` runs buf; `make proto-check` (part of `check`) runs
    buf lint (STANDARD) and fails if the generated code is stale.
  - The tools are buf, protoc-gen-go and protoc-gen-go-grpc, kept in a
    separate `tools/go.mod` (`go tool -modfile=tools/go.mod ...`) so
    importers of the libraries don't inherit buf's dependencies.
  - buf is pinned to v1.74.0: newer versions need a protobuf release
    candidate. Don't use `clean: true` in `buf.gen.yaml`: with `out: .` it
    would delete the `.proto`.
- `internal/grpcapi`: `dsc.v1.PanelService` on `view.Service`, plus the
  standard health service and reflection (both without auth, so
  `grpcurl` works).
  - Health reports `dsc.v1.PanelService` SERVING only while the IT-100 is
    connected; it follows link updates.
  - The token is checked in interceptors against `authorization: Bearer`.
  - Watch streams end with the server's ctx, so GracefulStop doesn't hang.
  - `grpc.listen` defaults to `127.0.0.1:53281`.
- `cmd/dsc` is the gRPC client.
  - Commands: `status`, `zones`, `activity`, `watch`, `arm`, `disarm`,
    `keys`, `panic`, `output`, `version`; `--json` everywhere.
  - Settings: `DSC_SERVER`, `DSC_TOKEN`/`--token-file`, `--tls`/`--ca-file`.
  - Partitions are given by number or name.
  - Secrets never go on argv: the token comes from env or a file, the
    disarm code from a no-echo prompt, stdin or `--code-file`.
  - `arm`/`disarm` open a watch *before* sending, then report the panel's
    outcome (invalid code, fail to arm). After the goal state they wait
    400ms to settle, because the panel reports disarmed and then ready.
  - `panic` needs `--yes`, or typing the type at a terminal prompt.
- `internal/mqttbridge`: autopaho (MQTT 5) on `view.Watch`. Topics are
  documented at the top of `topics.go` and in the example config.
  - One loop owns the published state: it computes every retained topic
    from the state, publishes only what changed, clears topics that went
    away, and republishes everything on reconnect (a broker may have lost
    its retained messages) and when Home Assistant sends `online` to
    `homeassistant/status`.
  - Will message: `dsc/status` = `offline`. Entities need both
    `dsc/status` online and `dsc/link` connected to be available.
  - Discovery configs are published before state. Zones exposed: `named`
    (default) or `all`. Device classes come from `zone_classes`, else are
    guessed from the name (life-safety words first), else `opening`.
  - Discovery configs left by an earlier run (this `node_id` only) are
    cleared `StaleDelay` (15s) after they are seen, once the IT-100 is
    connected, so a not-yet-reported zone isn't deleted and re-added.
  - Commands are off by default. `command/result` `ok` means the IT-100
    acknowledged the command; the panel's answer arrives as activity.
  - Config reload renames reach MQTT (and SSE/gRPC): `Reload` publishes
    a message-less event carrying the rename changes.
  - Tests use an in-process mochi-mqtt broker (test-only dependency).
- `internal/mcpapi`: MCP for AI assistants, built on the official
  `github.com/modelcontextprotocol/go-sdk`.
  - Mounting: httpapi mounts `Handler()` at `/mcp` (`httpapi.Options.MCP`)
    behind `authed`, so it shares the listener, TLS and `http.token`.
  - Config: `mcp.enabled` needs `http.listen`. Changing `mcp.*` needs a
    restart.
  - Tools: read tools always. `arm`/`disarm`/`trigger_output` only with
    `mcp.commands`. **Panic and keypad keys are never exposed** (a design
    decision: keys reach installer programming).
  - Outputs reuse `view`'s JSON model. Output schemas come from
    `jsonschema.For` with `schemaOptions`, because the SDK validates
    structured output and `eventbus.Severity` is an int that marshals as
    a string. Add any new such type there.
  - Errors: a handler's error becomes a tool error (`IsError`) that the
    model sees. A `view.Error` message reads well as one.
  - `arm`/`disarm` use `view.Service.ArmAndWait`/`DisarmAndWait`, which
    subscribe before sending and return the panel's outcome. A refusal
    (wrong code, fail to arm) is a `Rejected` error.
  - Audit caller: "mcp <client name> from <addr>". The address travels
    in the `X-Dscd-Remote-Addr` header, which `Handler` overwrites on
    every request.
  - The resource `dsc://state` is the full State. `Run` watches view and
    calls `ResourceUpdated` at most once a second.
  - The SDK's DNS-rebinding protection rejects loopback connections with
    a non-loopback Host, so proxies must not preserve Host.
  - Tests drive it with the SDK's client over a real `httptest` server.
- `cmd/dscd`: `serve` (SIGHUP reloads; `--listen`, `--grpc-listen`),
  `config validate`, `config print` (redacted YAML), `version`.
- `cmd/it100sim`: `it100test.Sim` over TCP (default `127.0.0.1:53282`).
  - Console on stdin, and with `--control` the same line commands over
    TCP (answers `ok`, output, or `error: ...`), so scripts can drive it.
    `console.go` has the command list (`help`).
  - `--label n=text`, `--code`. Logs what the client sends via
    `Sim.OnReceive`, through the messages' redacting `String`.
  - One partition only; it acks key presses but doesn't simulate the
    keypad menus. The README quick start uses it.
- `it100test.Sim` forgets a session when its client goes away, so `Send`
  returns `ErrNotConnected` rather than a closed-pipe error.
- `README.md` is the user-facing overview; its library example is
  compile-checked by hand (keep it in sync with the API).
- Port 8080 is taken on the dev machine by another service; use another
  `--listen` port for manual runs.
- `init/dscd.service`: systemd unit: static `dscd` user (+ dialout),
  `Restart=always`. Not DynamicUser: systemd doesn't chown
  `ConfigurationDirectory`, so a dynamic user couldn't read a root:dscd
  0640 config. Hooks that mail through Postfix need a drop-in
  (`NoNewPrivileges=no` for setgid postdrop, and write access to
  `/var/spool/postfix/maildrop`); the header shows it.
- USB unplug verified on the panel (2026-12-10): reads fail with "Port
  has been closed", dials fail with "no such file" while it's out, CPU
  stays at 0%, and dscd reconnects and reloads state after replugging.
  The reconnect waits for the next backoff retry (up to 1m).
- Verified on the panel (2026-12-10): `dscd serve` connects at 115200, the
  status report runs no hooks, and a door open/close runs
  `zone_open`/`zone_restored` and partition ready hooks.

## Conventions

- Use the `Makefile` for routine tasks rather than ad-hoc `go` commands, and
  add new recurring tasks to it as targets (with a `## description` so they
  appear in `make help`).
  - `make` / `make all`: every check, then build.
  - `make check`: `fmt-check`, `fix-check`, `vet`, `tidy-check`, `test`. Run
    this before calling work done; it's what CI should run.
  - `make fmt`: `gofmt -s -w`. `make fix`: apply `go fix` modernizers
    (e.g. `for range n`, `min`/`max`, `any`, `errors.AsType`). Run both after
    writing code, so `check` passes.
  - `make build`: builds every `cmd/*` directory into `bin/` (gitignored).
  - `make run CMD=<name> ARGS="..."`: `go run ./cmd/<name>`.
  - `make test` uses `-race`; `make cover` writes `coverage.out`.
  - `make generate`: `go generate ./...`. `make fuzz FUZZTIME=...`: fuzz the
    protocol decoder.
- Write modern Go for the 1.27 language version: the `go fix` modernizers
  enforce this, so prefer the idioms they produce from the start.
