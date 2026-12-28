# Status

- The original plan is done, in this order: protocol, transport/it100/it100test, panel, config + `dscd serve` + hooks,
  HTTP/SSE + keypad, gRPC + `dsc`, MQTT, `it100sim`. Added since: PWA, saved history, MCP, sounds, `zone_left_open`.
- `make check` passed on macOS on 2026-12-27.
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

- How an armed partition reports after a reconnect: the manual's status reply doesn't list Partition Armed (652).
  Checking needs arming.
- The sign encoding of temperatures: there are no thermostats on our panel.
- Why the keypad trouble LED is on for both partitions with no trouble events (800s) reported.
