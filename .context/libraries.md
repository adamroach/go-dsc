# Libraries

## `protocol`

- `messages.spec` is the source of truth: one line per message (format at its top). To add or change a message, edit it and
  run `make generate`.
- By hand: `frame.go` (Encode/Decode, checksum, errors, `Raw`), `fields.go` (field reader/writer), `types.go` (`Code`, enums,
  `PanelTime`).
- Messages are comparable value structs, so tests can use `==`. An unknown code decodes to `Raw`. Malformed data returns
  `*DecodeError`, which wraps `ErrMalformed`.
- Fields marked `!` in the spec (access codes) are redacted by the generated `String` and `LogValue`.

## `transport` and `it100`

- `it100` declares the interfaces it needs (`Dialer`, `BaudSetter`, `InputFlusher`); `transport.Serial`/`TCP` satisfy them
  without either importing the other. `transport_test.go` asserts that they match.
- `Client.Run` loops over sessions: dial → flush input → startup → serve. Backoff doubles from 1s to 1m and resets after a
  healthy session. Any read or write error ends a session. `bufio.Scanner` turns endless empty reads from a vanished USB
  device into `io.ErrNoProgress`, so the client reconnects instead of spinning.
- One writer goroutine sends one command at a time and waits for a matching `500`, a `501`, or the ACK timeout (2s). A lost
  ACK fails that command with `ErrAckTimeout`; the queue keeps moving.
- `Send` waits for a reconnect when the link is down. Callers that shouldn't wait check `Connected` first, as `view` does.
- Startup: with `WithBaudRate` on a `BaudSetter`, `Poll` at the target speed, then at the others; if the module answers at
  another speed, send `BaudRateChange` and switch. Otherwise just `Poll`. Then: time stamps off, optional time sync, virtual
  keypad on/off, labels request, status request.
- `OnMessage` handlers run synchronously on the read goroutine, in order. They must not block; the daemon's bus buffers.
- `it100test.Sim` forgets a session when its client goes away, so its `Send` returns `ErrNotConnected`, not a pipe error.

## `panel`

- `Panel.Apply(msg) []Change` updates state and returns `ZoneChange`, `PartitionChange`, `KeypadChange`, `TroublesChange` and
  `ThermostatChange`, each with `Old` and `New`. It compares name-resolved views before and after, so renames (`SetNames`, new
  labels) are changes too. Non-state messages (InvalidAccessCode, key alarms) give none; hooks act on messages directly.
- Names: config override → panel label (whitespace collapsed) unless it is a factory default → "Zone N"/"Partition N"/"User N".
  `Named` says whether a real name exists.
- The first report of a zone or partition sets `Seen`/`Present` but not `Changed`. A zone change with `Old.Seen` true is a real
  event; with false it is the initial status report.
- `History`/`WithHistory` carry what a status report can't restate (`Changed`, `LastUser`) across restarts. An entry is used at
  the first report only if the reported state matches; otherwise the change happened at an unknown time and stays zero.
- `PartitionReady` implies disarmed (ready = can be armed now).
- `Zone`, `Partition`, `Keypad`, `Thermostat` are comparable; `Troubles` holds slices and has an `equal` method.
