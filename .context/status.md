# Status

- The original plan is done, in this order: protocol, transport/it100/it100test, panel, config + `dscd serve` + hooks,
  HTTP/SSE + keypad, gRPC + `dsc`, MQTT, `it100sim`. Added since: PWA, saved history, MCP, sounds, `zone_left_open`, Tailscale.
- `make check` passed on macOS on 2026-12-27. That day's review fixes haven't run on the real panel yet.
- The code was written by Claude with some supervision and hasn't been reviewed by a human.
- `../mobile-dsc` (iOS and Android apps) is a client of the HTTP API: see "What clients rely on" in apis.md.
- There is no CI configuration in the repo; `make check` is what it should run.

## Verified on the real panel (2026-12-10)

Setup: IT-100 firmware `010102` on `/dev/ttyUSB0`, already at 115200. The legacy daemon is offline, so we can use the board.

- All frames decode with valid checksums and no warnings. What the panel sends is in it100-protocol.md.
- `dscd serve` connects at 115200, the status report runs no hooks, and a door open/close runs the
  `zone_open`/`zone_restored` and partition ready hooks.
- USB unplug: reads fail with "Port has been closed", dials with "no such file" while it's out, CPU stays at 0%, and dscd
  reconnects and reloads state after replugging. The reconnect waits for the next backoff retry (up to 1m).

## Unverified

- Tailscale on a real tailnet: sign-in, certificates, Funnel, the mobile apps over cellular, an event stream open for hours,
  recovery after losing the internet, and that `funnel: false` after a crash leaves nothing public. Use `it100sim`.
- How an armed partition reports after a reconnect; see the test below.
- The sign encoding of temperatures: there are no thermostats on our panel.
- Why the keypad trouble LED is on for both partitions with no trouble events (800s) reported.

## To do on the machine with the panel: the armed-reconnect test

Why: the manual's status reply doesn't list Partition Armed (652). `panel` keeps `Armed`, `Alarm`, `EntryDelay` and `ExitDelay`
through a Partition Not Ready (651), because we don't know what 651 means for an armed partition. So if someone disarms during
an outage and leaves a door open, dscd shows "armed" or "alarm" until the partition is next ready.

Ask the author first: this arms the real alarm, and a mistake can sound it or call the monitoring station.
1. Run `dscd serve` with `--log-level debug` (codes are redacted), and keep the log.
2. Armed, everything closed: arm in stay mode, wait for the exit delay to end, restart dscd, and note every 65x message for
   the partition in the status reply.
3. Armed with a zone open: the same, with a zone open that doesn't set off the alarm in stay mode (an interior or bypassed one).
4. Disarmed with a door open: restart dscd and compare. This should give a plain 651.
5. Also note whether 650, 651 or 653 arrives during an exit delay (650 and 653 clear `ExitDelay` early), and when 652 arrives.

Then:
- If armed partitions report 652, treat a 651 in the first status reply of a session as disarmed (`panel.applyLocked`).
- If they report 651, armed and disarmed can't be told apart: show the state as unknown after a reconnect.
- Record the answer in it100-protocol.md, make `it100test.Sim` match, and delete this section.
