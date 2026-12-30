// Package daemon wires dscd together: the IT-100 client feeds the panel
// state model, every message becomes an event on the bus, and subscribers
// (hooks, HTTP, gRPC and MQTT) consume them.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/adamroach/go-dsc/internal/config"
	"github.com/adamroach/go-dsc/internal/eventbus"
	"github.com/adamroach/go-dsc/internal/grpcapi"
	"github.com/adamroach/go-dsc/internal/hooks"
	"github.com/adamroach/go-dsc/internal/httpapi"
	"github.com/adamroach/go-dsc/internal/logging"
	"github.com/adamroach/go-dsc/internal/mcpapi"
	"github.com/adamroach/go-dsc/internal/mqttbridge"
	"github.com/adamroach/go-dsc/internal/tailnet"
	"github.com/adamroach/go-dsc/internal/view"
	"github.com/adamroach/go-dsc/it100"
	"github.com/adamroach/go-dsc/panel"
	"github.com/adamroach/go-dsc/protocol"
	"github.com/adamroach/go-dsc/transport"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"golang.org/x/sync/errgroup"
)

// Options holds dependencies that tests replace.
type Options struct {
	// Dialer overrides the connection from the config (serial or tcp).
	Dialer it100.Dialer
	// Log is the logger; Level controls it. Zero values mean a no-op logger.
	Log   *zap.Logger
	Level zap.AtomicLevel
	// HTTP builds the HTTP API without listening, for tests to serve
	// HTTPHandler themselves.
	HTTP bool
	// Version is reported to MCP clients.
	Version string
}

// Daemon is a running dscd.
type Daemon struct {
	cfg atomic.Pointer[config.Config]
	// started is the configuration at startup, which listeners keep.
	started *config.Config
	log     *zap.Logger
	level   zap.AtomicLevel
	panel   *panel.Panel
	client  *it100.Client
	bus     *eventbus.Bus
	hooks   *hooks.Runner
	// leftOpen raises zone_left_open events for the hooks that ask for them.
	leftOpen *hooks.LeftOpen
	view     *view.Service
	http     *httpapi.Server    // nil when http.listen is empty and Tailscale is off
	grpc     *grpcapi.Server    // nil when grpc.listen is empty
	mqtt     *mqttbridge.Bridge // nil when mqtt.broker is empty
	mcp      *mcpapi.Server     // nil when mcp.enabled is false
	tailnet  *tailnet.Server    // nil when tailscale.enabled is false
	// stateDirty signals saveState; nil when panel.state_file is empty.
	stateDirty chan struct{}
}

// New builds a daemon from cfg. Call Run to start it.
func New(cfg *config.Config, opts Options) (*Daemon, error) {
	d := &Daemon{started: cfg, log: opts.Log, level: opts.Level}
	if d.log == nil {
		d.log = zap.NewNop()
		d.level = zap.NewAtomicLevel()
	}
	d.cfg.Store(cfg)
	panelOpts := []panel.Option{panel.WithNames(names(cfg))}
	if path := cfg.Panel.StateFile; path != "" {
		h, err := loadState(path)
		if err != nil {
			// The history is a convenience; run without it.
			d.log.Warn("can't load state; starting without it", zap.Error(err))
		} else {
			d.log.Info("loaded state", zap.String("file", path),
				zap.Int("zones", len(h.Zones)), zap.Int("partitions", len(h.Partitions)))
		}
		panelOpts = append(panelOpts, panel.WithHistory(h))
		d.stateDirty = make(chan struct{}, 1)
	}
	d.panel = panel.New(panelOpts...)
	d.bus = eventbus.NewBus(d.log.Named("bus"))
	d.hooks = hooks.New(cfg.Hooks, d.log.Named("hooks"))
	d.leftOpen = hooks.NewLeftOpen(cfg.Hooks, d.bus.Publish, d.log.Named("hooks"))

	dialer := opts.Dialer
	clientOpts := []it100.Option{
		it100.WithLogger(logging.Slog(d.log.Named("it100"))),
		it100.WithTimeSync(cfg.Panel.TimeSync, nil),
		it100.WithVirtualKeypad(cfg.Panel.VirtualKeypad),
		it100.WithAccessCode(d.accessCode),
		it100.WithConnStateHandler(d.linkChanged),
	}
	switch {
	case dialer != nil:
	case cfg.Serial.Device != "":
		dialer = transport.Serial{Device: cfg.Serial.Device, Baud: cfg.Serial.Baud}
		clientOpts = append(clientOpts, it100.WithBaudRate(cfg.Serial.Baud))
	case cfg.TCP.Address != "":
		dialer = transport.TCP{Addr: cfg.TCP.Address}
	default:
		return nil, errors.New("no serial.device or tcp.address")
	}
	d.client = it100.New(dialer, clientOpts...)
	d.client.OnMessage(d.handle)
	d.view = view.New(view.Options{Panel: d.panel, Commands: d.client, Bus: d.bus, Log: d.log.Named("view")})
	if cfg.HTTP.Listen != "" || cfg.Tailscale.Enabled || opts.HTTP {
		hopts := httpapi.Options{
			View: d.view, Log: d.log.Named("http"), Token: cfg.HTTP.Token, Listen: cfg.HTTP.Listen,
			CertFile: cfg.HTTP.CertFile, KeyFile: cfg.HTTP.KeyFile,
		}
		if cfg.MCP.Enabled {
			d.mcp = mcpapi.New(mcpapi.Options{
				View: d.view, Log: d.log.Named("mcp"), Commands: cfg.MCP.Commands, Version: opts.Version,
			})
			hopts.MCP = d.mcp.Handler()
		}
		d.http = httpapi.New(hopts)
	}
	if cfg.Tailscale.Enabled {
		d.tailnet = tailnet.New(tailnet.Options{
			Config: cfg.Tailscale, Log: d.log.Named("tailscale"),
			Serve: func(ctx context.Context, ln net.Listener) error {
				return d.http.ServeTailnet(ctx, ln, tailnet.Public)
			},
		})
	}
	if cfg.GRPC.Listen != "" {
		d.grpc = grpcapi.New(grpcapi.Options{
			View: d.view, Log: d.log.Named("grpc"), Token: cfg.GRPC.Token, Listen: cfg.GRPC.Listen,
			CertFile: cfg.GRPC.CertFile, KeyFile: cfg.GRPC.KeyFile,
		})
	}
	if cfg.MQTT.Broker != "" {
		var err error
		d.mqtt, err = mqttbridge.New(mqttbridge.Options{View: d.view, Config: cfg.MQTT, Log: d.log.Named("mqtt")})
		if err != nil {
			return nil, err
		}
	}
	return d, nil
}

func names(cfg *config.Config) panel.Names {
	n := cfg.Panel.Names
	return panel.Names{Zones: n.Zones, Partitions: n.Partitions, Users: n.Users}
}

// Panel returns the panel state.
func (d *Daemon) Panel() *panel.Panel { return d.panel }

// Client returns the IT-100 client, for sending commands.
func (d *Daemon) Client() *it100.Client { return d.client }

// HTTPHandler returns the HTTP API's handler, or nil if it is off.
func (d *Daemon) HTTPHandler() http.Handler {
	if d.http == nil {
		return nil
	}
	return d.http.Handler()
}

// View returns the clients' view of the panel.
func (d *Daemon) View() *view.Service { return d.view }

// Bus returns the event bus.
func (d *Daemon) Bus() *eventbus.Bus { return d.bus }

// Run runs the daemon until ctx is cancelled.
func (d *Daemon) Run(ctx context.Context) error {
	cfg := d.cfg.Load()
	d.log.Info("starting", zap.String("device", cfg.Serial.Device), zap.String("address", cfg.TCP.Address),
		zap.Int("exec_hooks", len(cfg.Hooks.Exec)), zap.Int("webhooks", len(cfg.Hooks.Webhooks)))

	g, ctx := errgroup.WithContext(ctx)
	hookEvents := d.bus.Subscribe("hooks", 256)
	g.Go(func() error { return d.hooks.Run(ctx, hookEvents) })
	leftOpenEvents := d.bus.Subscribe("left-open", 256)
	g.Go(func() error { return d.leftOpen.Run(ctx, leftOpenEvents) })
	g.Go(func() error { return d.client.Run(ctx) })
	g.Go(func() error { return d.view.Run(ctx) })
	if d.stateDirty != nil {
		g.Go(func() error { return d.saveState(ctx, cfg.Panel.StateFile, d.stateDirty) })
	}
	if d.http != nil && d.cfg.Load().HTTP.Listen != "" {
		g.Go(func() error { return d.http.Run(ctx) })
	}
	if d.tailnet != nil {
		g.Go(func() error { return d.tailnet.Run(ctx) })
	}
	if d.grpc != nil {
		g.Go(func() error { return d.grpc.Run(ctx) })
	}
	if d.mqtt != nil {
		g.Go(func() error { return d.mqtt.Run(ctx) })
	}
	if d.mcp != nil {
		g.Go(func() error { return d.mcp.Run(ctx) })
	}
	err := g.Wait()
	d.bus.Close()
	d.log.Info("stopped")
	return err
}

// Reload applies a new configuration: names, access codes, hooks and log
// level change at once. Other changes are logged as needing a restart.
func (d *Daemon) Reload(next *config.Config) {
	prev := d.cfg.Swap(next)
	if lvl, err := zapcore.ParseLevel(next.Log.Level); err == nil {
		d.level.SetLevel(lvl)
	}
	changes := d.panel.SetNames(names(next))
	if len(changes) > 0 {
		// Renames reach clients as state changes with no message.
		d.bus.Publish(eventbus.Event{Time: time.Now(), Changes: changes})
	}
	d.hooks.SetConfig(next.Hooks)
	d.leftOpen.SetConfig(next.Hooks)
	if d.http != nil && d.tokenOK("http", minHTTPToken(d.started), next.HTTP.Token) {
		d.http.SetToken(next.HTTP.Token)
	}
	if d.grpc != nil && d.tokenOK("grpc", minToken(d.started.GRPC), next.GRPC.Token) {
		d.grpc.SetToken(next.GRPC.Token)
	}
	d.log.Info("configuration reloaded", zap.Int("renamed", len(changes)))
	if restart := prev.RestartNeeded(next); len(restart) > 0 {
		d.log.Warn("some changes need a restart", zap.Strings("settings", restart))
	}
}

// tokenOK reports whether a listener can take a new token. The listener
// stays where it started until a restart, so the token must stay good enough
// for that, whatever the new configuration would allow.
func (d *Daemon) tokenOK(key string, minLength int, token string) bool {
	if len(token) < minLength {
		d.log.Warn("keeping the old "+key+".token until a restart: the listener is reachable by others, and the new token is missing or too short",
			zap.Int("min_length", minLength))
		return false
	}
	return true
}

// minHTTPToken is the shortest token the HTTP listeners in c can have.
func minHTTPToken(c *config.Config) int {
	switch {
	case c.Tailscale.Enabled && c.Tailscale.Funnel:
		return config.MinFunnelTokenLength
	case c.Tailscale.Enabled:
		return config.MinTokenLength
	}
	return minToken(c.HTTP)
}

func minToken(l config.Listener) int {
	if l.Public() {
		return config.MinTokenLength
	}
	return 0
}

func (d *Daemon) accessCode(_ context.Context, partition int) (string, error) {
	if code := d.cfg.Load().Panel.AccessCodes.For(partition); code != "" {
		return string(code), nil
	}
	return "", fmt.Errorf("no access code configured for partition %d", partition)
}

func (d *Daemon) linkChanged(up bool, err error) {
	link := &eventbus.Link{Up: up}
	if err != nil {
		link.Error = err.Error()
	}
	d.bus.Publish(eventbus.Event{Time: time.Now(), Link: link})
}

// handle runs on the IT-100 read goroutine for every message.
func (d *Daemon) handle(m protocol.Message) {
	changes := d.panel.Apply(m)
	if d.stateDirty != nil && historyChanged(changes) {
		select {
		case d.stateDirty <- struct{}{}:
		default: // a save is already pending
		}
	}
	e := eventbus.New(time.Now(), m, changes, d.panel)
	d.logEvent(e)
	d.bus.Publish(e)
}

func (d *Daemon) logEvent(e eventbus.Event) {
	lvl := level(e.Code())
	if e.Report && lvl == zapcore.InfoLevel {
		lvl = zapcore.DebugLevel
	}
	if ce := d.log.Check(lvl, e.Code().Title()); ce != nil {
		fields := []zap.Field{logging.Message("msg", e.Message)}
		if e.ZoneName != "" {
			fields = append(fields, zap.String("zone_name", e.ZoneName))
		}
		if e.PartitionName != "" {
			fields = append(fields, zap.String("partition_name", e.PartitionName))
		}
		if e.UserName != "" {
			fields = append(fields, zap.String("user_name", e.UserName))
		}
		ce.Write(fields...)
	}
}

// level picks how loudly to log a message from the panel.
func level(c protocol.Code) zapcore.Level {
	switch eventbus.SeverityOf(c) {
	case eventbus.SeverityAlarm, eventbus.SeverityTrouble:
		return zapcore.WarnLevel
	case eventbus.SeverityDebug:
		return zapcore.DebugLevel
	}
	return zapcore.InfoLevel
}
