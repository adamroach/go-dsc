# Architecture

- Top-level directories are public, general-purpose library packages, one per directory. No Go package at the root, no `pkg/`.
- `cmd/<name>/`: binaries. Keep them thin: wire packages together, handle flags, config and signals.
- `internal/`: shared by this repo's binaries, not part of the public API.

| Path | Role |
|---|---|
| `protocol/` | Pure codec: framing, checksum, one typed struct per message. No I/O. |
| `transport/` | Serial (`go.bug.st/serial`) and TCP dialers. |
| `it100/` | Client over any `io.ReadWriteCloser`: one-at-a-time commands with ACK timeout, reconnect with backoff, events. |
| `it100/it100test/` | In-memory simulated IT-100, for our tests and other projects'. |
| `panel/` | Panel state model (zones, partitions, keypad, labels, troubles); `Apply(msg) []Change`. |
| `api/dsc/v1/` | gRPC `.proto` and generated Go code. Public. |
| `internal/config/` | Viper: YAML file + `DSC_*` env vars + Cobra flags → typed `Config`. |
| `internal/logging/` | zap from config, slog for libraries, redacting message field. |
| `internal/daemon/` | Lifecycle (`signal.NotifyContext` + `errgroup`), wiring, reload, saved state. |
| `internal/eventbus/` | Bounded fan-out; slow subscribers lose events and never block the panel. Severity. |
| `internal/hooks/` | Exec hooks, webhooks, `zone_left_open`. |
| `internal/view/` | The panel as API clients see it: model, activity, watch, validated commands. |
| `internal/httpapi/` | REST + SSE on stdlib `ServeMux`; embedded dashboard in `web/`. |
| `internal/tailnet/` | Tailscale device in dscd (tsnet): private listener or public Funnel for httpapi. |
| `internal/grpcapi/` | gRPC `PanelService`. |
| `internal/mqttbridge/` | `eclipse/paho.golang` autopaho; Home Assistant discovery. |
| `internal/mcpapi/` | MCP (Streamable HTTP) at `/mcp` on the HTTP listener. |
| `internal/protocolgen/`, `internal/cmd/protocolgen/` | Generator for `protocol/messages_gen.go`. |
| `cmd/dscd/`, `cmd/dsc/`, `cmd/it100sim/` | Daemon, gRPC command-line client, simulator over TCP. |
| `tools/` | Separate module for buf and the protoc plugins. |
| `configs/`, `init/` | Example config (documents every setting) and systemd unit. |

Data flow: `transport` → `it100.Client` → `panel.Apply` → `eventbus` → log, hooks, `view` → HTTP, gRPC, MQTT, MCP.
Commands go back through `view.Service` to the client.

Rules:
- Dependencies only point down: `protocol` ← `it100` ← `panel` ← `internal` ← `cmd`. Third-party dependencies belong only in
  `transport`, `api`, `internal` and `cmd`.
- Only `internal/tailnet` imports Tailscale.
- Only `internal/config` touches Viper. Everything else gets typed config structs or functional options.
- API behavior goes in `internal/view`, not in one of the servers.
- Public libraries never log globally and never import zap. They take a `*slog.Logger` option (default: discard). The daemon
  hands them `slog.New(zapslog.NewHandler(logger.Core()))`, so all output goes through zap.
- Never log a `protocol.Message` with `zap.Any`: it reflects over the struct. Use `logging.Message`
  or `zap.Stringer`: pressed keys and `Raw` data are only redacted by messages' `String` and `LogValue`.
