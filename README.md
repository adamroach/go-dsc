# go-dsc

> [!WARNING]
> This codebase has been written by Claude with some supervision, and the code has
> been superficially tested to work as intended; but it has not yet been reviewed
> by a human. Use your judgement regarding how you decide to use this code.

Go software for DSC PowerSeries alarm panels connected through a DSC
**IT-100** integration module. There are two parts:

- **Libraries** that other Go programs can import: the IT-100 protocol, a
  client that keeps the serial link healthy, a model of the panel's state,
  and a simulated IT-100 for tests.
- **`dscd`**, a daemon built on them. It offers a web dashboard, a REST and
  live-event API, a gRPC API with the `dsc` command-line client, an MQTT
  bridge with Home Assistant discovery, and hooks that run programs or
  call webhooks when things happen.

```
          serial / ser2net             ┌── web dashboard, REST + SSE
IT-100 ─────────────────────── dscd ───┼── gRPC ── dsc (CLI)
                                       ├── MQTT ── Home Assistant
                                       └── hooks: programs, webhooks
```

Requires Go 1.27.4 or later.

## Quick start without a panel

`it100sim` simulates an IT-100 over TCP, so you can try everything first:

```sh
make build
bin/it100sim --label 1="Front Door" --label 3="Back Door" --control 127.0.0.1:53283
```

In another terminal:

```sh
bin/dscd serve --address 127.0.0.1:53282 --listen 127.0.0.1:8080
```

Open <http://127.0.0.1:8080>, then type `open 3` into the simulator
(`help` lists its commands) and watch the dashboard. The `dsc` client
works too:

```sh
bin/dsc status
bin/dsc arm 1 stay
echo 1234 | bin/dsc disarm 1     # the simulator's default code
bin/dsc watch
```

## Running dscd with a panel

1. Connect the IT-100's serial port, directly or through a USB serial
   adapter. A network serial bridge such as ser2net also works
   (`tcp.address`).
2. Copy `configs/dscd.example.yaml` to `/etc/dscd/dscd.yaml` and edit it.
   It documents every setting. At least set `serial.device`, preferably a
   `/dev/serial/by-id/...` path, and name your zones and partitions:
   the panel's own labels are often factory defaults ("Zone 01").
3. Check the config and run it:

   ```sh
   dscd config validate -c /etc/dscd/dscd.yaml
   dscd serve -c /etc/dscd/dscd.yaml
   ```

`init/dscd.service` is a systemd unit that runs dscd as an unprivileged
`dscd` user, starts it at boot and restarts it if it exits. Installation
steps are in its header. `systemctl reload dscd` (SIGHUP) applies names,
codes, hooks, tokens and the log level without a restart; logs go to the
journal (`journalctl -u dscd`).

dscd finds the IT-100's current speed and sets it to `serial.baud`. It
asks for labels and status when it connects, keeps the panel clock in sync
(`panel.time_sync`), answers the panel's requests for an access code, and
reconnects if the device goes away. With `panel.state_file` it remembers,
across restarts, when each zone and partition last changed and who last
armed or disarmed, which the panel's status report doesn't say.

### Configuration

Settings come from the YAML file, then `DSC_*` environment variables
(`serial.device` is `DSC_SERIAL_DEVICE`), then command-line flags.
`dscd config print` shows the result, with secrets redacted.

Access codes, tokens and passwords are secrets. Each can be given in a
file (`default_file`, `token_file`, `password_file`) or an environment
variable instead of the config file. dscd never logs them. Put access codes
in quotes: YAML reads an unquoted `012345` as a different number.

### Web dashboard and REST API

`http.listen` (default `127.0.0.1:8080`) serves:

- A dashboard showing partitions with arm and disarm controls, all zones
  with open and alarm status, troubles, the keypad with its display, and
  recent activity. It works on phones, can show browser notifications,
  plays a quiet pop when a zone opens or closes (the speaker button mutes
  it), and needs no internet access.
- A JSON API under `/api/v1` (state, zones, partitions, keypad, activity,
  arm, disarm, keys, panic, outputs), and `/api/v1/events`, a Server-Sent
  Events stream of the state and every change after it. The routes are
  listed at the top of `internal/httpapi/server.go`.

Set `http.token` to require a token. It is required for any address other
than loopback, and use TLS (`cert_file`, `key_file`) or a TLS proxy when
the token crosses a network. Without a token, dscd only answers requests
addressed to `localhost` or a loopback address, so a proxy that forwards
the original `Host` header needs `http.token`.

The dashboard uses only relative URLs, so it also works behind a reverse
proxy under a path prefix. For example, with Apache (mod_proxy) at
`https://example.net/alarm/`:

```apache
RedirectMatch 301 ^/alarm$ /alarm/
ProxyPass        /alarm/ http://127.0.0.1:8080/
ProxyPassReverse /alarm/ http://127.0.0.1:8080/
```

Protect it with the proxy's own authentication, `http.token`, or both: the
dashboard can arm the system, press keypad keys and raise panic alarms.
With proxy authentication, leave the icons and the manifest public:
browsers fetch them without the login when installing the app (below), and
otherwise show a generic letter in place of the icon:

```apache
<Location /alarm/>
  AuthType Basic
  AuthName "Alarm panel"
  AuthUserFile /etc/apache2/passwd
  Require valid-user
</Location>
<LocationMatch "^/alarm/(icon[^/]*\.(png|svg)|apple-touch-icon\.png|manifest\.webmanifest)$">
  Require all granted
</LocationMatch>
```

#### Installing the dashboard as an app

The dashboard is a Progressive Web App, so it can be installed on a phone
or computer: it gets its own icon and opens in its own window without the
browser's address bar. Browsers only offer this over HTTPS (or on
`localhost`), so reach dscd through a TLS proxy or `http.cert_file` first.
Open the dashboard, then:

| Platform | How to install |
|---|---|
| Android (Chrome) | Menu (⋮) → **Install app** (or **Add to Home screen**) |
| iPhone and iPad (Safari) | Share → **Add to Home Screen** |
| Windows, macOS, Linux (Chrome or Edge) | The install icon at the right of the address bar, or menu → **Install Alarm panel** |
| macOS (Safari 17+) | File → **Add to Dock** |

Desktop Firefox doesn't install web apps; use the dashboard in a tab.

The installed app always loads the dashboard fresh from dscd, so it
updates when dscd does. If dscd can't be reached, it still opens from a
cached copy and says so. Panel state is never cached, so what it shows is
live or absent, never stale.

On iPhone and iPad, an installed app keeps its own cookies and logins,
separate from Safari, so it asks for the proxy password or the dashboard
token once more after installing.

### Mobile apps

[mobile-dsc](https://github.com/adamroach/mobile-dsc) has native clients
for iPhone, iPad and Android that connect to your own `dscd` server.

### Remote access with Tailscale

dscd can make itself reachable from anywhere through
[Tailscale](https://tailscale.com), with no port forwarding, static address
or other software on its computer. There are two ways:

| | Private (`tailscale.enabled`) | Public (`tailscale.funnel` too) |
|---|---|---|
| Who can connect | Devices in your Tailscale network (tailnet) | Anyone on the internet who has `http.token` |
| Phones need | The Tailscale app, signed in | Nothing extra |
| What they reach | The dashboard, API and MCP | Only the API (`/api/v1`), which the mobile apps use |

In public mode the token is all that protects the panel: whoever has it can
arm the system, press keypad keys and raise panic alarms. Devices in the
tailnet still reach everything, at the same address.

1. Sign up at [tailscale.com](https://tailscale.com). On the admin
   console's [DNS page](https://login.tailscale.com/admin/dns), turn on
   MagicDNS and HTTPS certificates. For public mode, also open [Access
   controls](https://login.tailscale.com/admin/acls), expand **Funnel** and
   select **Add Funnel to policy**.
2. Create a random token:

   ```sh
   openssl rand -base64 24 | sudo tee /etc/dscd/http-token >/dev/null
   sudo chown root:dscd /etc/dscd/http-token
   sudo chmod 0640 /etc/dscd/http-token
   ```

3. Turn it on in `dscd.yaml`, and restart dscd:

   ```yaml
   http:
     listen: 127.0.0.1:8080
     token_file: /etc/dscd/http-token
   tailscale:
     enabled: true
     funnel: false   # true for public mode
   ```

4. Open the sign-in link that dscd logs (`journalctl -u dscd`). If a setting
   is missing in the admin console, the log says which; dscd keeps trying.
5. On the [Machines page](https://login.tailscale.com/admin/machines), choose
   **Disable key expiry** for dscd. Otherwise it must sign in again every 180
   days (it logs a new link then).
6. Enter the `https://dscd.<tailnet>.ts.net/` address from the log, and the
   token, in the app or browser. A new public address can take 10 minutes to
   start working.

The device's name appears in public certificate logs, so expect strangers to
find a public address. If the token leaks or a phone is lost, change the
token and reload dscd: that signs out every client. Problems with Tailscale
never affect the panel, hooks or local access.

If Tailscale already runs on dscd's computer, `sudo tailscale serve --bg
8080` also gives private access, without `tailscale.enabled`. Don't confuse
it with `tailscale funnel`, which would publish the dashboard and MCP as well.

### gRPC and the dsc client

`grpc.listen` (default `127.0.0.1:53281`) serves `dsc.v1.PanelService`
(`api/dsc/v1/panel.proto`), plus standard health checking and reflection,
so tools like `grpcurl` work.

`dsc` is its command-line client:

| Command | |
|---|---|
| `dsc status` | partitions, open zones and troubles |
| `dsc zones [--all\|--open]` | zones and their state |
| `dsc activity [-n N]` | recent events |
| `dsc watch` | events as they happen |
| `dsc arm <partition> [away\|stay\|night]` | arm, and report what the panel did |
| `dsc disarm <partition>` | disarm; the code is read without echo, or from stdin or `--code-file` |
| `dsc keys <keys> [--hold]` | press keypad keys, e.g. `dsc keys '*4'` |
| `dsc panic fire\|ambulance\|police` | raise a panic alarm (asks for confirmation) |
| `dsc output <partition> <1-4>` | activate a command output |

Partitions can be given by number or name. Every command takes `--json`.
The server and token come from `DSC_SERVER` and `DSC_TOKEN` (or
`--token-file`); TLS from `--tls` and `--ca-file`.

### MQTT and Home Assistant

Set `mqtt.broker` (e.g. `mqtt://broker.lan:1883`) to publish the panel's
state as retained topics under `dsc/`: zone and partition states (and
JSON details), troubles, the keypad, dscd's and the IT-100's availability,
and each event on `dsc/activity`.

With `mqtt.homeassistant.discovery` (on by default), Home Assistant finds:

- a binary sensor for each named zone (or every zone, with `zones: all`),
  with a device class set in `zone_classes` or guessed from its name
- an alarm panel for each partition
- trouble, IT-100 link and keypad display sensors

Commands over MQTT are off by default, because anyone who can publish to
the broker could then control the panel. With `mqtt.commands: true` and
broker ACLs in place, Home Assistant's alarm panels can arm and disarm.
Home Assistant asks for the code to disarm, and the panel checks it.

### MCP for AI assistants

With `mcp.enabled: true`, dscd serves the [Model Context
Protocol](https://modelcontextprotocol.io) at `/mcp` on the HTTP listener
(Streamable HTTP transport). AI assistants such as Claude can then answer
questions like "is the house armed?" or "what has been opening today?".
It uses the HTTP listener's TLS and `http.token`, and works behind the
same reverse proxy as the dashboard.

| Tool | What it does |
|---|---|
| `get_status` | The panel at a glance: link, partitions, open zones, zones needing attention, troubles |
| `list_zones` | Zones: named (default), open, needing attention, or all |
| `get_zone` | One zone, by number or name |
| `list_partitions` | Partitions: ready, armed and how, who last armed or disarmed, and when |
| `get_activity` | Recent events, newest first, optionally for one zone |
| `get_keypad` | The keypad's display and LEDs |
| `arm`, `disarm`, `trigger_output` | Only with `mcp.commands: true` |

The resource `dsc://state` holds the full state as JSON. Clients that
subscribe to it are told when it changes.

Reading is all an assistant can do unless you set `mcp.commands: true`.
Then it can arm, disarm (with a code the user gives it) and trigger
command outputs. These tools are marked destructive, so clients ask
before using them. `arm` and `disarm` report what the panel did, not just
that the IT-100 acknowledged. Panic alarms and keypad keys are never
available over MCP.

To add it to Claude Code:

```sh
claude mcp add --transport http alarm https://example.net/alarm/mcp \
  --header "Authorization: Bearer $(cat /etc/dscd/http-token)"
```

Behind a proxy that uses HTTP Basic authentication (and no `http.token`),
send those credentials instead: `--header "Authorization: Basic $(printf
'user:password' | base64)"`.

The MCP SDK refuses requests that reach dscd on a loopback address with a
non-loopback `Host` header, to stop DNS-rebinding attacks. Proxies that
forward the original host (Apache's `ProxyPreserveHost On`, nginx's
`proxy_set_header Host $host`) trigger this, so leave that off for
`/mcp`.

### Hooks

dscd can run programs or call webhooks on events, filtered by event,
zone and partition:

```yaml
hooks:
  exec:
    - events: [zone_alarm, partition_in_alarm]
      command: [/usr/local/bin/notify-alarm]
  webhooks:
    - events: [partition_armed, partition_disarmed]
      url: https://example.com/hooks/alarm
```

Programs run directly, without a shell. They get the event as JSON on
stdin and as `DSC_*` environment variables. Webhooks POST the same JSON and
retry on failure. The status report dscd receives at every connect doesn't
fire hooks unless a hook sets `status_reports: true`.

dscd also raises `zone_left_open` when a zone stays open, so alerts for a
door left open need no cron job:

```yaml
hooks:
  exec:
    - events: [zone_left_open]
      after: 5m           # fire once a zone has been open 5 minutes
      # repeat: 30m       # and again every 30 minutes while it stays open
      exclude_zones: [11]
      command: [/usr/local/bin/notify-left-open]
```

Use one hook per threshold (say `5m` and `15m`); each gets its own
`after` in the payload (`fields.After`, in seconds, or `DSC_FIELD_AFTER`).
Times count from when the zone opened, so they survive restarts with
`panel.state_file`; a restart doesn't repeat an alert that already fired.
Nothing fires while the IT-100 is disconnected, or for 30 seconds after it
reconnects, until its status report has said which zones are still open.

## Using the libraries

| Package | |
|---|---|
| `protocol` | The IT-100 protocol: frames, checksums, and a typed struct for every message. No I/O. |
| `transport` | Connections: `Serial` (with baud control) and `TCP` (e.g. ser2net). |
| `it100` | A client over any connection: one command at a time with acknowledgement timeouts, reconnection with backoff, baud detection, time sync, access-code answers. |
| `it100/it100test` | A simulated IT-100 for your tests. |
| `panel` | The panel's state (zones, partitions, keypad, troubles, labels), updated from messages, reporting each change. |
| `api/dsc/v1` | Generated gRPC client and server code for dscd's API. |

`protocol`, `it100` and `panel` use only the standard library. They log
through an optional `*slog.Logger`, and redact access codes when messages
are printed or logged.

```go
p := panel.New(panel.WithNames(panel.Names{Zones: map[int]string{3: "Back Door"}}))
c := it100.New(transport.Serial{Device: "/dev/ttyUSB0"}, it100.WithBaudRate(115200))
c.OnMessage(func(m protocol.Message) {
	for _, ch := range p.Apply(m) {
		if z, ok := ch.(panel.ZoneChange); ok && z.Old.Seen {
			fmt.Printf("%s open=%v\n", z.New.Name, z.New.Open)
		}
	}
})
err := c.Run(ctx) // until ctx is done
```

`protocol`, `it100` and `panel` have runnable examples in their documentation.

## Development

`make help` lists the tasks. The main ones:

- `make`: every check, then build `bin/dscd`, `bin/dsc` and `bin/it100sim`.
- `make check`: formatting, `go fix`, vet, tidiness, proto lint, and the
  tests with the race detector. CI should run this.
- `make generate`: regenerate the protocol messages from
  `protocol/messages.spec` and the gRPC code from `api/`.
- `make fuzz FUZZTIME=5m`: fuzz the protocol decoder.

The protocol reference is DSC's *IT-100 Data Interface Module Developer's
Guide*.

## License

BSD 2-Clause; see `LICENSE`.
