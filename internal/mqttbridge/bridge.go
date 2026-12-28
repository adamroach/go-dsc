// Package mqttbridge publishes the panel's state to an MQTT broker, with
// optional Home Assistant discovery, and optionally takes commands from
// it. Topics are listed in topics.go.
package mqttbridge

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/adamroach/go-dsc/internal/config"
	"github.com/adamroach/go-dsc/internal/view"
	"github.com/eclipse/paho.golang/autopaho"
	"github.com/eclipse/paho.golang/paho"
	"go.uber.org/zap"
)

// Options configures a Bridge.
type Options struct {
	View   *view.Service
	Config config.MQTT
	Log    *zap.Logger
}

// Bridge connects the panel to an MQTT broker.
type Bridge struct {
	view *view.Service
	cfg  config.MQTT
	log  *zap.Logger
	url  *url.URL
	tls  *tls.Config
}

// StaleDelay is how long after finding an earlier run's discovery configs
// the bridge decides which are stale. It is a variable for tests.
var StaleDelay = 15 * time.Second

const (
	publishTimeout = 10 * time.Second
	keepAlive      = 30 // seconds
)

// New returns a bridge for opts.Config, which Validate has checked.
func New(opts Options) (*Bridge, error) {
	if opts.Log == nil {
		opts.Log = zap.NewNop()
	}
	u, err := url.Parse(opts.Config.Broker)
	if err != nil {
		return nil, fmt.Errorf("mqtt.broker: %w", err)
	}
	b := &Bridge{view: opts.View, cfg: opts.Config, log: opts.Log, url: u}
	switch u.Scheme {
	case "mqtts", "ssl", "tls", "wss":
		b.tls = &tls.Config{MinVersion: tls.VersionTLS12}
		if f := opts.Config.CAFile; f != "" {
			pem, err := os.ReadFile(f)
			if err != nil {
				return nil, fmt.Errorf("mqtt.ca_file: %w", err)
			}
			b.tls.RootCAs = x509.NewCertPool()
			if !b.tls.RootCAs.AppendCertsFromPEM(pem) {
				return nil, fmt.Errorf("mqtt.ca_file: no certificates in %s", f)
			}
		}
	}
	if u.Scheme == "mqtts" {
		// autopaho knows mqtts; be explicit about the default port.
		if u.Port() == "" {
			u.Host += ":8883"
		}
	}
	if (u.Scheme == "mqtt" || u.Scheme == "tcp") && u.Port() == "" {
		u.Host += ":1883"
	}
	return b, nil
}

// signals from paho's goroutines to the bridge's loop.
type signals struct {
	up       chan struct{}      // the broker connection came up
	haOnline chan struct{}      // Home Assistant restarted
	retained chan string        // a retained discovery config we may not want
	commands chan *paho.Publish // a command to run
}

func notify(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

// Run connects and publishes until ctx is done, reconnecting as needed.
func (b *Bridge) Run(ctx context.Context) error {
	p := b.cfg.TopicPrefix + "/"
	sig := signals{
		up:       make(chan struct{}, 1),
		haOnline: make(chan struct{}, 1),
		retained: make(chan string, 256),
		commands: make(chan *paho.Publish, 16),
	}
	connCtx, stopConn := context.WithCancel(context.WithoutCancel(ctx))
	defer stopConn()
	cfg := autopaho.ClientConfig{
		ServerUrls:                    []*url.URL{b.url},
		TlsCfg:                        b.tls,
		KeepAlive:                     keepAlive,
		CleanStartOnInitialConnection: true,
		ConnectUsername:               b.cfg.Username,
		ConnectPassword:               []byte(b.cfg.Password),
		ReconnectBackoff:              autopaho.NewExponentialBackoff(time.Second, time.Minute, time.Second, 2),
		WillMessage:                   &paho.WillMessage{Topic: p + "status", Payload: []byte("offline"), QoS: 1, Retain: true},
		OnConnectionUp: func(cm *autopaho.ConnectionManager, _ *paho.Connack) {
			b.log.Info("connected to the broker", zap.String("broker", b.url.Redacted()))
			notify(sig.up)
		},
		OnConnectionDown: func() bool {
			b.log.Warn("lost the broker connection; reconnecting")
			return true
		},
		OnConnectError: func(err error) {
			b.log.Warn("can't connect to the broker", zap.String("broker", b.url.Redacted()), zap.Error(err))
		},
		ClientID: b.cfg.ClientID,
		OnPublishReceived: []func(paho.PublishReceived) (bool, error){
			func(r paho.PublishReceived) (bool, error) {
				b.received(r.Packet, sig)
				return true, nil
			},
		},
	}
	if b.cfg.Username == "" {
		cfg.ConnectPassword = nil
	}
	cm, err := autopaho.NewConnection(connCtx, cfg)
	if err != nil {
		return fmt.Errorf("mqtt: %w", err)
	}

	updates := make(chan any, 256)
	go b.view.Watch(ctx, "mqtt", 0, func(u view.Update) error {
		select {
		case updates <- u.Value:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	go b.runCommands(ctx, cm, sig.commands)

	b.loop(ctx, cm, updates, sig)

	// Say goodbye, so subscribers see offline at once rather than after
	// the broker notices.
	bye, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	b.publish(bye, cm, p+"link", []byte("disconnected"), true)
	b.publish(bye, cm, p+"status", []byte("offline"), true)
	_ = cm.Disconnect(bye)
	stopConn()
	<-cm.Done()
	return nil
}

// loop owns the published state: it applies updates, publishes what
// changed, and republishes everything when the connection comes back.
func (b *Bridge) loop(ctx context.Context, cm *autopaho.ConnectionManager, updates <-chan any, sig signals) {
	p := b.cfg.TopicPrefix + "/"
	var (
		state      *view.State
		published  = map[string][]byte{} // retained topics as last set
		hinted     bool
		stale      = map[string]bool{} // discovery configs found on the broker
		staleTimer *time.Timer
		staleC     <-chan time.Time
	)
	sync := func() {
		if state == nil {
			return
		}
		want := b.topics(*state)
		// Discovery configs go first, so Home Assistant has the entity
		// before its state.
		for _, t := range sortedTopics(want, b.isDiscoveryTopic) {
			if !bytes.Equal(published[t], want[t]) {
				published[t] = want[t]
				b.publish(ctx, cm, t, want[t], true)
			}
		}
		for t := range published {
			if _, ok := want[t]; !ok {
				delete(published, t)
				b.publish(ctx, cm, t, nil, true) // clears the retained message
			}
		}
		if !hinted && b.cfg.HomeAssistant.Discovery && b.cfg.HomeAssistant.Zones == "named" && len(b.haZones(*state)) == 0 {
			hinted = true
			b.log.Info("no zones have names, so none are exposed to Home Assistant; " +
				"set panel.names.zones or mqtt.homeassistant.zones: all")
		}
	}
	republish := func() {
		for _, t := range sortedTopics(published, b.isDiscoveryTopic) {
			b.publish(ctx, cm, t, published[t], true)
		}
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-sig.up:
			b.publish(ctx, cm, p+"status", []byte("online"), true)
			b.subscribe(ctx, cm)
			republish()
		case <-sig.haOnline:
			b.log.Info("Home Assistant restarted; republishing discovery")
			republish()
		case t := <-sig.retained:
			// A discovery config left by an earlier run. Judge it once
			// the panel has reported its zones.
			stale[t] = true
			if staleTimer == nil {
				staleTimer = time.NewTimer(StaleDelay)
				staleC = staleTimer.C
			}
		case <-staleC:
			if state == nil || !state.Link.Connected {
				staleTimer.Reset(StaleDelay)
				continue
			}
			for t := range stale {
				if _, ok := published[t]; !ok && b.isDiscoveryTopic(t) {
					b.log.Info("removing a stale Home Assistant entity", zap.String("topic", t))
					b.publish(ctx, cm, t, nil, true)
				}
			}
			clear(stale)
			staleTimer, staleC = nil, nil
		case v := <-updates:
			switch v := v.(type) {
			case view.State:
				state = &v
			case view.Activity:
				b.publish(ctx, cm, p+"activity", mustJSON(v), false)
				continue
			default:
				if state == nil {
					continue
				}
				apply(state, v)
			}
			sync()
		}
	}
}

// apply updates s with one change from the view.
func apply(s *view.State, v any) {
	switch v := v.(type) {
	case view.Zone:
		if v.Number >= 1 && v.Number <= len(s.Zones) {
			s.Zones[v.Number-1] = v
		}
	case view.Partition:
		i := slices.IndexFunc(s.Partitions, func(p view.Partition) bool { return p.Number == v.Number })
		if i < 0 {
			s.Partitions = append(s.Partitions, v)
			slices.SortFunc(s.Partitions, func(a, b view.Partition) int { return a.Number - b.Number })
		} else {
			s.Partitions[i] = v
		}
	case view.Keypad:
		s.Keypad = v
	case view.Troubles:
		s.Troubles = v
	case view.Thermostat:
		i := slices.IndexFunc(s.Thermostats, func(t view.Thermostat) bool { return t.Number == v.Number })
		if i < 0 {
			s.Thermostats = append(s.Thermostats, v)
		} else {
			s.Thermostats[i] = v
		}
	case view.Link:
		s.Link = v
	}
}

// sortedTopics returns m's topics, those matching first first.
func sortedTopics(m map[string][]byte, first func(string) bool) []string {
	ts := slices.Sorted(maps.Keys(m))
	slices.SortStableFunc(ts, func(a, b string) int {
		switch fa, fb := first(a), first(b); {
		case fa && !fb:
			return -1
		case fb && !fa:
			return 1
		}
		return 0
	})
	return ts
}

func (b *Bridge) publish(ctx context.Context, cm *autopaho.ConnectionManager, topic string, payload []byte, retain bool) {
	qos := byte(0)
	if retain {
		qos = 1
	}
	ctx, cancel := context.WithTimeout(ctx, publishTimeout)
	defer cancel()
	_, err := cm.Publish(ctx, &paho.Publish{Topic: topic, Payload: payload, QoS: qos, Retain: retain})
	if err != nil && !errors.Is(err, autopaho.ConnectionDownError) && ctx.Err() == nil {
		b.log.Warn("publishing", zap.String("topic", topic), zap.Error(err))
	}
	// While the connection is down, retained state is republished when it
	// comes back; activity is dropped.
}

func (b *Bridge) subscribe(ctx context.Context, cm *autopaho.ConnectionManager) {
	p := b.cfg.TopicPrefix + "/"
	var subs []paho.SubscribeOptions
	if b.cfg.Commands {
		subs = append(subs,
			paho.SubscribeOptions{Topic: p + "partition/+/set", QoS: 1},
			paho.SubscribeOptions{Topic: p + "keypad/set", QoS: 1})
	}
	if ha := b.cfg.HomeAssistant; ha.Discovery {
		subs = append(subs,
			paho.SubscribeOptions{Topic: ha.Prefix + "/status", QoS: 1},
			// Retained configs from earlier runs, to remove stale ones.
			paho.SubscribeOptions{Topic: ha.Prefix + "/+/" + ha.NodeID + "/+/config", QoS: 1, NoLocal: true})
	}
	if len(subs) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, publishTimeout)
	defer cancel()
	if _, err := cm.Subscribe(ctx, &paho.Subscribe{Subscriptions: subs}); err != nil {
		b.log.Warn("subscribing", zap.Error(err))
	}
}

// received sorts an incoming message. It runs on paho's goroutine, so it
// only hands work off.
func (b *Bridge) received(m *paho.Publish, sig signals) {
	ha := b.cfg.HomeAssistant
	switch {
	case ha.Discovery && m.Topic == ha.Prefix+"/status":
		if string(m.Payload) == "online" {
			notify(sig.haOnline)
		}
	case ha.Discovery && b.isDiscoveryTopic(m.Topic):
		if m.Retain && len(m.Payload) > 0 {
			select {
			case sig.retained <- m.Topic:
			default:
			}
		}
	case b.cfg.Commands && strings.HasSuffix(m.Topic, "/set"):
		if m.Retain {
			// The broker repeats a retained message on every connect;
			// acting on it could disarm the house at each restart.
			b.log.Warn("ignoring a retained MQTT command; publish commands without the retain flag",
				zap.String("topic", m.Topic))
			return
		}
		select {
		case sig.commands <- m:
		default:
			b.log.Warn("too many MQTT commands at once; dropping one", zap.String("topic", m.Topic))
		}
	}
}

// Commands.

var haActions = map[string]string{
	"ARM_AWAY":  view.ArmAway,
	"ARM_HOME":  view.ArmStay,
	"ARM_NIGHT": view.ArmNight,
}

type result struct {
	Topic string `json:"topic"`
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// runCommands runs commands one at a time, and publishes each outcome to
// command/result.
func (b *Bridge) runCommands(ctx context.Context, cm *autopaho.ConnectionManager, cmds <-chan *paho.Publish) {
	for {
		select {
		case <-ctx.Done():
			return
		case m := <-cmds:
			err := b.command(view.WithCaller(ctx, "mqtt"), m)
			r := result{Topic: m.Topic, OK: err == nil}
			if err != nil {
				r.Error = err.Error()
				b.log.Warn("MQTT command failed", zap.String("topic", m.Topic), zap.Error(err))
			}
			b.publish(ctx, cm, b.cfg.TopicPrefix+"/command/result", mustJSON(r), false)
		}
	}
}

func (b *Bridge) command(ctx context.Context, m *paho.Publish) error {
	p := b.cfg.TopicPrefix + "/"
	rest := strings.TrimPrefix(m.Topic, p)
	payload := bytes.TrimSpace(m.Payload)
	if rest == "keypad/set" {
		req := struct {
			Keys string `json:"keys"`
			Hold bool   `json:"hold"`
		}{Keys: string(payload)}
		if len(payload) > 0 && payload[0] == '{' {
			if err := json.Unmarshal(payload, &req); err != nil {
				return fmt.Errorf("bad JSON: %w", err)
			}
		}
		return b.view.PressKeys(ctx, req.Keys, req.Hold)
	}
	num, ok := strings.CutPrefix(rest, "partition/")
	num, ok2 := strings.CutSuffix(num, "/set")
	n, err := strconv.Atoi(num)
	if !ok || !ok2 || err != nil {
		return fmt.Errorf("unknown command topic")
	}
	req := struct {
		Action string `json:"action"`
		Code   string `json:"code"`
	}{Action: string(payload)}
	if len(payload) > 0 && payload[0] == '{' {
		if err := json.Unmarshal(payload, &req); err != nil {
			return fmt.Errorf("bad JSON: %w", err)
		}
	}
	action := strings.ToUpper(strings.TrimSpace(req.Action))
	if action == "DISARM" {
		return b.view.Disarm(ctx, n, req.Code)
	}
	mode, ok := haActions[action]
	if !ok {
		return fmt.Errorf("action must be ARM_AWAY, ARM_HOME, ARM_NIGHT or DISARM")
	}
	// Home Assistant fills in an empty code when none is needed.
	code := strings.TrimSpace(req.Code)
	if mode != view.ArmAway {
		code = ""
	}
	return b.view.Arm(ctx, n, mode, code)
}
