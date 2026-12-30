# Development

- Go: 1.27.4 minimum (Tailscale requires it), toolchain pinned to 1.27.5 in `go.mod`. An older system Go switches by itself (`GOTOOLCHAIN=auto`).
- Use the `Makefile`, not ad-hoc `go` commands (`make help` lists targets). Add recurring tasks to it, with a `## description`.
  - `make`: every check, then build into `bin/` (gitignored). `make check`: the checks alone.
  - `make fmt` and `make fix` after writing code, so `check` passes. `make tidy` after changing dependencies.
  - `make release-check VERSION=v0.2.0`: see releasing.md.
  - `make run CMD=<name> ARGS="..."`, `make cover`, `make fuzz FUZZTIME=5m`.
- Write modern Go: `go fix`'s modernizers are enforced (`for range n`, `min`/`max`, `any`, `errors.AsType`).
- `.local/` is gitignored, for machine-specific config and secrets.
- `README.md` is for humans, `.context/` is for agents. Keep them separate: neither links to or relies on the other.
  Keep both, and `configs/dscd.example.yaml`, in step with the code. The README's library example is only compile-checked by hand.

## Generated code (committed; never edit)

- `make generate` writes `protocol/messages_gen.go` from `protocol/messages.spec`, and `api/dsc/v1/*.pb.go` with buf.
  `TestGeneratedCodeIsCurrent` and `make proto-check` (buf lint STANDARD) fail if they are stale.
- The tools are in `tools/go.mod` (`go tool -modfile=tools/go.mod ...`), so importers of the libraries don't inherit buf's
  dependencies.
- buf is pinned to v1.74.0: newer versions need a protobuf release candidate.
- Don't use `clean: true` in `buf.gen.yaml`: with `out: .` it would delete the `.proto`.

## Testing

- Tests with timeouts, backoff or schedules run in `testing/synctest` bubbles on a fake clock; no real sleeps.
- `it100test.Sim` runs on `net.Pipe` with a simulated baud rate (mismatched traffic is garbled).
- `panel/testdata/it100-capture.txt` is a real capture (status, labels, time-stamped frames), replayed by `TestReplayCapture`.
- MQTT tests use an in-process mochi-mqtt broker (test-only dependency); MCP tests the SDK's client over `httptest`.
- `tailnet.TestSignIn` runs the real tsnet against Tailscale's `testcontrol` and a local relay. A device without a relay never
  reports Running.
- Guards worth knowing: `TestSecretsRedacted`, `TestDashboardPathsRelative`, `TestPWAAssets`, `FuzzDecode` (round trips).
- Dashboard visual checks: headless Firefox through geckodriver, with the simulator behind a TCP listener. On the Linux
  machine Firefox is a snap and can't read `/tmp`.

## Simulator (`cmd/it100sim`)

- `it100test.Sim` over TCP, default `127.0.0.1:53282`.
- Console on stdin; with `--control`, the same line commands over TCP (answers `ok`, output, or `error: ...`), for scripts.
  `console.go` has the command list (`help`). `--label n=text` and `--code` set it up.
- Logs what the client sends through `Sim.OnReceive`, redacted.
- Limits: one client at a time, one partition, no real exit delay; it acks key presses but doesn't simulate keypad menus.
- Port 8080 is taken on the Linux dev machine; use another `--listen` port for manual runs there.
