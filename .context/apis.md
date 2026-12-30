# APIs

## `internal/view`: behavior shared by every API

- `Service` owns state, activity history (200 entries), link tracking and `Watch` (full state, then updates; optional heartbeat).
  After drops it empties the buffer, sends the activity in it, then the full state: older changes must not follow newer state.
- Commands validate, fail at once if the IT-100 is down, take at most 15s, and are logged with who asked (`WithCaller`).
  Keys may be an access code, so only their count is logged.
- Errors are `*view.Error` with a `Kind`:

| Kind | Meaning | HTTP | gRPC |
|---|---|---|---|
| `Invalid` | malformed request | 400 | InvalidArgument |
| `NotFound` | no such zone, partition or output | 404 | NotFound |
| `Unavailable` | IT-100 not connected | 503 | Unavailable |
| `Timeout` | no acknowledgement | 504 | DeadlineExceeded |
| `Rejected` | the IT-100 or panel refused | 502 | Aborted |

- Limits: codes are 4 or 6 digits; a code when arming only with mode `away`; at most 32 keys per call; `hold` takes one key.
- `ArmAndWait`/`DisarmAndWait` subscribe before sending and return the panel's outcome: confirmed, refused (`refusals` or a
  System Error, both `Rejected`), or unconfirmed after 10s. They settle for 400ms, as the panel reports disarmed and then ready.

## What clients rely on

`../mobile-dsc` and other clients depend on these; its `.context/dscd-api.md` is a client's view. Don't break them casually:
- 202 means the IT-100 acknowledged, not that the panel obeyed. The outcome arrives as events.
- SSE sends `state` first, and again after drops; a comment ping every 25s when idle.
- JSON field names, event names, errors as `{"error": "..."}`, and zero times omitted.
- dscd's 401 says `WWW-Authenticate: Bearer`, which tells it apart from a Basic proxy's.
- Everything works under a path prefix.

## `internal/httpapi`

- Routes are in the package doc in `server.go`. JSON is `view`'s snake_case model (`model.go`), not `panel` structs.
- SSE event names: `state`, `zone`, `partition`, `keypad`, `troubles`, `thermostat`, `link`, `activity`.
- With `http.token`, `/api/v1` needs a Bearer token or the cookie from `POST /api/v1/login`. The cookie holds an HMAC of the
  token, is HttpOnly and SameSite=Strict; changing the token ends sessions and streams.
  Wrong tokens aren't limited: guessing one is infeasible, and a shared limit would let strangers lock out the owner.
- Without a token, only loopback Host values are accepted (except `/healthz` and `/readyz`), against DNS rebinding. A proxy that
  preserves Host therefore needs `http.token`.
- `ServeTailnet` serves the Tailscale listener, which does its own TLS. Connections that came through Funnel only reach
  `/api/v1`. What strangers send is logged at debug and cut short, so they can't flood the log. Panic alarms stay available there: the author decided the token suffices.
- Hardening: `http.CrossOriginProtection` guards writes, POSTs must be JSON, and a strict CSP means no inline script or style.

## `internal/grpcapi` and `cmd/dsc`

- `dsc.v1.PanelService` (default `127.0.0.1:53281`), plus standard health and reflection, both without auth so `grpcurl` works.
- Health reports `dsc.v1.PanelService` SERVING only while the IT-100 is connected.
- Interceptors check the token against `authorization: Bearer`. Watch streams end with the server's ctx, so GracefulStop
  doesn't hang.
- `dsc`: `status`, `zones`, `activity`, `watch`, `arm`, `disarm`, `keys`, `panic`, `output`, `version`; `--json` everywhere.
  Partitions by number or name. Settings: `DSC_SERVER`, `DSC_TOKEN`/`--token-file`, `--tls`/`--ca-file`.
- Secrets never go on argv: the disarm code comes from a no-echo prompt, stdin or `--code-file`.
- `arm`/`disarm` open a watch *before* sending, then report the panel's outcome. `panic` needs `--yes` or typing the type.

## `internal/mqttbridge`

- MQTT 5 on `view.Watch`. Topics are documented at the top of `topics.go` and in the example config.
- One loop owns the published state: it computes every retained topic, publishes what changed, clears topics that went away,
  and republishes all on reconnect (a broker may lose retained messages) and when Home Assistant sends `online`.
- The will is `dsc/status` = `offline`. Entities need `dsc/status` online and `dsc/link` connected to be available.
- Discovery configs go out before state. Zones: `named` (default) or `all`. Device classes come from `zone_classes`, else are
  guessed from the name (life-safety words first), else `opening`.
- Discovery configs left by an earlier run (this `node_id` only) are cleared `StaleDelay` (15s) after they are seen, once the
  IT-100 is connected, so a not-yet-reported zone isn't deleted and re-added.
- Commands are off by default. Retained ones are ignored, as the broker repeats them on every connect. `command/result` `ok` means the IT-100 acknowledged; the panel's answer arrives as activity.

## `internal/mcpapi`

- Built on `github.com/modelcontextprotocol/go-sdk`. httpapi mounts it at `/mcp` behind the same authentication
  (`httpapi.Options.MCP`), so `mcp.enabled` needs `http.listen`.
- Read tools always; `arm`/`disarm`/`trigger_output` only with `mcp.commands`; panic and keypad keys never. The commands use
  the `*AndWait` methods.
- Outputs reuse `view`'s model. The SDK validates output against schemas from `jsonschema.For` with `schemaOptions`. A type that
  marshals differently from its Go kind (`eventbus.Severity` is an int, but a string in JSON) must be added there.
- A handler's error becomes a tool error (`IsError`) that the model sees; a `view.Error` message reads well as one.
- Audit caller: "mcp <client name> from <addr>". The address travels in `X-Dscd-Remote-Addr`, which `Handler` overwrites on
  every request.
- The resource `dsc://state` is the full State. `Run` calls `ResourceUpdated` at most once a second.
- Only the SDK's warnings and errors are logged: it logs every resource update at info.
- The SDK's DNS-rebinding protection rejects loopback connections with a non-loopback Host, so proxies must not preserve Host.
