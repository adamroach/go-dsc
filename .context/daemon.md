# The daemon

`cmd/dscd`: `serve` (`--listen`, `--grpc-listen`), `config validate`, `config print` (redacted YAML), `version`.

## `internal/config`

- `Load(path, flags)`: file, then `DSC_*` env (`.`→`_`), then flags (`FlagKeys`).
- Every scalar key needs a default, or Viper's AutomaticEnv won't see it.
- Unknown keys are errors, so a mistyped section can't silently do nothing. Unquoted access codes are too: YAML reads 012345 as
  octal.
- `finish` reads `*_file` secrets and fills per-hook defaults. `Validate` reports every problem at once.
- `Redacted()` and `Map()` back `config print`.
- SIGHUP applies names, access codes, hooks, HTTP and gRPC tokens, and the log level. `RestartNeeded` lists changes that need
  a restart: serial/tcp, time sync, virtual keypad, state file, log format, listeners and certificates, `mcp`, `mqtt`, `tailscale`,
  `hooks.max_concurrent`. Add new settings to one side or the other.
- A reload can't remove the token of a listener that started on a public address or on Tailscale, or make
  it shorter than that listener needs (`tokenOK`), as listeners only change at a restart.

## `internal/daemon`

- Wires client → `panel.Apply` → `eventbus.New` → log + publish. Answers Code Required from `access_codes`.
- `Reload` publishes a message-less event carrying rename changes, so new names reach MQTT, SSE and gRPC.
- `panel.state_file` (`state.go`): loads `panel.History` at startup (missing or corrupt means no history); saves it 2s after
  changes that touch it and on shutdown, atomically (temp + rename).
- Log levels: alarms, troubles and errors are warn; LED/LCD/ack/labels and status-report restatements are debug.

## `internal/tailnet`

- Runs `tsnet` in-process. Failures are logged and retried (5s to 2m) with a new `tsnet.Server`; `Run` never returns an error.
- `check` tests MagicDNS, HTTPS and the Funnel policy itself, as tsnet's errors don't say what to do. Only the owner can change them.
- `watch` polls the device's status. It logs sign-in links and asks for one when signed out without one: tsnet doesn't when the
  key expires, nor always at a restart after that.
- `watch` also ends the session when the device's name changes, as Funnel only accepts the name it was started with.
- `ListenFunnel` also accepts tailnet connections; `Public` tells them apart. `funnelListener` gives public ones the caller's
  address as `RemoteAddr`; tsnet's have the relay's.
- tsnet clears the saved Funnel setting when it first connects, so a crash doesn't leave a public address behind.
- Log upload to Tailscale is off unless `log_upload`. `auth_key_file` may be missing: it isn't needed after joining.

## `internal/eventbus`

- `Event` holds a message (or a `Link` up/down, or `LeftOpen`), its panel changes, resolved names, and `Report`.
- `Publish` never blocks; a full subscriber drops events and counts them.
- `Report` is true for messages that only restate or first establish state (the status report after every connect). Alarms and
  faults are never reports, so one already in progress at connect still fires.
- Severity (debug/info/trouble/alarm) is shared by log levels and the activity feed.

## `internal/hooks`

- Exec hooks: argv only, JSON `Payload` on stdin, `DSC_*` env vars (`DSC_EVENT`, `DSC_ZONE_NAME`, `DSC_FIELD_<NAME>`).
  Output is capped at 4KB and logged.
  They don't inherit the variables in `config.SecretEnv`; add new secret variables there.
- Webhooks retry 5xx/429/network errors with doubling delay, without holding a slot; other 4xx fail at once. Only the scheme and
  host of their URLs are logged (`config.RedactURL`): the rest often holds a key.
- The runner filters events as they arrive and queues them itself, so slow hooks don't fill the bus buffer. Alarms go first and
  are never dropped.
- Filters: events (snake-case names or codes), zones, `exclude_zones`, partitions, and `status_reports` (default false, so a
  reconnect doesn't fire 64 `zone_restored` hooks). `max_concurrent` bounds running hooks.
  Events without a zone or partition (duress, panic keys) pass those filters if `events` lists them, or if they are alarms.
- `zone_left_open` (`leftopen.go`) is dscd's own event, not an IT-100 message (`Event.LeftOpen`, code 0, severity info).
  - `LeftOpen` follows zone changes on the bus and publishes back to it, so its events reach the log and activity feed too.
  - It fires once per distinct (`after`, `repeat`) for zones some such hook wants; `matches` pairs events with hooks by schedule.
  - Times count from the zone's `Changed`, so they survive restarts with `state_file`.
  - Each zone tracks `checked`, the time up to which schedules were handled. Times before dscd saw the zone open, or before a
    reload, don't fire, so restarts don't repeat alerts.
  - Paused while the link is down and for `LinkSettle` (30s) after it returns. A missed time then fires once, late.

## `init/dscd.service`

- Static `dscd` user (+ dialout), `Restart=always`, `StateDirectory=dscd` for `/var/lib/dscd/state.json`.
- Not DynamicUser: systemd doesn't chown `ConfigurationDirectory`, so a dynamic user couldn't read a root:dscd 0640 config.
- Hooks that mail through Postfix need a drop-in (`NoNewPrivileges=no` for setgid postdrop, and write access to
  `/var/spool/postfix/maildrop`); the unit's header shows it.
