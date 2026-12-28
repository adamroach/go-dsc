package mqttbridge_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/adamroach/go-dsc/internal/config"
	"github.com/adamroach/go-dsc/internal/daemon"
	"github.com/adamroach/go-dsc/internal/mqttbridge"
	"github.com/adamroach/go-dsc/it100/it100test"
	"github.com/adamroach/go-dsc/protocol"
	mqtt "github.com/mochi-mqtt/server/v2"
	"github.com/mochi-mqtt/server/v2/hooks/auth"
	"github.com/mochi-mqtt/server/v2/listeners"
	"github.com/mochi-mqtt/server/v2/packets"
)

// broker runs an in-process MQTT broker and returns its URL.
func broker(t *testing.T) (*mqtt.Server, string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	s, _ := newBroker(t, addr)
	return s, "mqtt://" + addr
}

// newBroker starts a broker on addr. The returned function closes it; so
// does the test's cleanup.
func newBroker(t *testing.T, addr string) (*mqtt.Server, func()) {
	t.Helper()
	s := mqtt.New(&mqtt.Options{InlineClient: true, Logger: slog.New(slog.DiscardHandler)})
	if err := s.AddHook(new(auth.AllowHook), nil); err != nil {
		t.Fatal(err)
	}
	if err := s.AddListener(listeners.NewTCP(listeners.Config{ID: "t", Address: addr})); err != nil {
		t.Fatal(err)
	}
	if err := s.Serve(); err != nil {
		t.Fatal(err)
	}
	closeIt := sync.OnceFunc(func() { s.Close() })
	t.Cleanup(closeIt)
	return s, closeIt
}

func mqttConfig(url string) config.MQTT {
	return config.MQTT{
		Broker: url, ClientID: "dscd-test", TopicPrefix: "dsc",
		HomeAssistant: config.HomeAssistant{
			Discovery: true, Prefix: "homeassistant", NodeID: "dscd", DeviceName: "Alarm panel", Zones: "named",
			ZoneClasses: map[int]string{5: "window"},
		},
	}
}

// run starts dscd with the bridge against a simulated panel. It returns a
// function that stops it and waits.
func run(t *testing.T, m config.MQTT) (*it100test.Sim, func()) {
	t.Helper()
	cfg := &config.Config{
		TCP: config.TCP{Address: "unused:0"},
		Panel: config.Panel{Names: config.Names{
			Zones:      map[int]string{3: "Back Door", 5: "Kitchen"},
			Partitions: map[int]string{1: "House"},
		}},
		Log:   config.Log{Level: "info", Format: "json"},
		Hooks: config.Hooks{MaxConcurrent: 1},
		MQTT:  m,
	}
	sim := it100test.New()
	d, err := daemon.New(cfg, daemon.Options{Dialer: sim})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { d.Run(ctx); close(done) }()
	stop := sync.OnceFunc(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("dscd didn't stop")
		}
	})
	t.Cleanup(stop)
	return sim, stop
}

// retained waits until topic's retained payload satisfies ok.
func retained(t *testing.T, s *mqtt.Server, topic string, ok func(string) bool) string {
	t.Helper()
	var last string
	for range 300 {
		if pk, found := s.Topics.Retained.Get(topic); found {
			last = string(pk.Payload)
			if ok(last) {
				return last
			}
		} else {
			last = "<none>"
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s = %s", topic, last)
	return ""
}

func is(want string) func(string) bool { return func(s string) bool { return s == want } }

func TestStateAndDiscovery(t *testing.T) {
	s, url := broker(t)
	sim, stop := run(t, mqttConfig(url))

	retained(t, s, "dsc/status", is("online"))
	retained(t, s, "dsc/link", is("connected"))
	retained(t, s, "dsc/partition/1/state", is("disarmed"))
	retained(t, s, "dsc/zone/3/state", is("closed"))

	cfg := retained(t, s, "homeassistant/binary_sensor/dscd/zone_3/config", func(string) bool { return true })
	var disc map[string]any
	if err := json.Unmarshal([]byte(cfg), &disc); err != nil {
		t.Fatal(err)
	}
	if disc["name"] != "Back Door" || disc["device_class"] != "door" || disc["state_topic"] != "dsc/zone/3/state" || disc["unique_id"] != "dscd_zone_3" {
		t.Errorf("zone 3 discovery = %v", disc)
	}
	if c := retained(t, s, "homeassistant/binary_sensor/dscd/zone_5/config", func(string) bool { return true }); !strings.Contains(c, `"device_class":"window"`) {
		t.Errorf("zone 5 class not from config: %s", c)
	}
	if _, found := s.Topics.Retained.Get("homeassistant/binary_sensor/dscd/zone_7/config"); found {
		t.Error("unnamed zone 7 was exposed")
	}
	if c := retained(t, s, "homeassistant/alarm_control_panel/dscd/partition_1/config", func(string) bool { return true }); strings.Contains(c, "command_topic") {
		t.Errorf("commands are off, but discovery offers them: %s", c)
	}
	for _, o := range []string{"sensor/dscd/keypad_display", "binary_sensor/dscd/trouble", "binary_sensor/dscd/link"} {
		retained(t, s, "homeassistant/"+o+"/config", func(string) bool { return true })
	}

	sim.OpenZone(3)
	retained(t, s, "dsc/zone/3/state", is("open"))
	sim.CloseZone(3)
	retained(t, s, "dsc/zone/3/state", is("closed"))

	stop()
	retained(t, s, "dsc/status", is("offline"))
	retained(t, s, "dsc/link", is("disconnected"))
}

func TestCommands(t *testing.T) {
	s, url := broker(t)
	m := mqttConfig(url)
	m.Commands = true
	_, _ = run(t, m)
	retained(t, s, "dsc/partition/1/state", is("disarmed"))
	c := retained(t, s, "homeassistant/alarm_control_panel/dscd/partition_1/config", func(string) bool { return true })
	if !strings.Contains(c, `"command_topic":"dsc/partition/1/set"`) || !strings.Contains(c, `"code":"REMOTE_CODE"`) {
		t.Errorf("discovery without commands: %s", c)
	}

	var mu sync.Mutex
	var results, activity []string
	if err := s.Subscribe("dsc/command/result", 1, func(_ *mqtt.Client, _ packets.Subscription, pk packets.Packet) {
		mu.Lock()
		defer mu.Unlock()
		results = append(results, string(pk.Payload))
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Subscribe("dsc/activity", 2, func(_ *mqtt.Client, _ packets.Subscription, pk packets.Packet) {
		mu.Lock()
		defer mu.Unlock()
		activity = append(activity, string(pk.Payload))
	}); err != nil {
		t.Fatal(err)
	}
	waitResult := func(n int) string {
		t.Helper()
		for range 300 {
			mu.Lock()
			if len(results) >= n {
				r := results[n-1]
				mu.Unlock()
				return r
			}
			mu.Unlock()
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("no command result %d", n)
		return ""
	}
	time.Sleep(100 * time.Millisecond) // let the bridge subscribe

	s.Publish("dsc/partition/1/set", []byte("ARM_HOME"), false, 1)
	if r := waitResult(1); !strings.Contains(r, `"ok":true`) {
		t.Errorf("arm: %s", r)
	}
	retained(t, s, "dsc/partition/1/state", is("armed_home"))

	s.Publish("dsc/partition/1/set", []byte(`{"action":"DISARM","code":"9999"}`), false, 1)
	// The IT-100 acknowledges the command; the panel's refusal follows
	// as activity.
	if r := waitResult(2); !strings.Contains(r, `"ok":true`) {
		t.Errorf("disarm with a wrong code: %s", r)
	}
	rejected := false
	for range 300 {
		mu.Lock()
		rejected = strings.Contains(strings.Join(activity, "\n"), `"event":"invalid_access_code"`)
		mu.Unlock()
		if rejected {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !rejected {
		t.Error("no invalid_access_code activity")
	}
	s.Publish("dsc/partition/1/set", []byte(`{"action":"DISARM","code":"`+it100test.DefaultAccessCode+`"}`), false, 1)
	waitResult(3)
	retained(t, s, "dsc/partition/1/state", is("disarmed"))

	s.Publish("dsc/partition/1/set", []byte("SELF_DESTRUCT"), false, 1)
	if r := waitResult(4); !strings.Contains(r, "ARM_AWAY") || !strings.Contains(r, `"ok":false`) {
		t.Errorf("bad action: %s", r)
	}
	s.Publish("dsc/keypad/set", []byte("*4"), false, 1)
	if r := waitResult(5); !strings.Contains(r, `"ok":true`) {
		t.Errorf("keys: %s", r)
	}
}

func TestStaleDiscoveryRemoved(t *testing.T) {
	defer func(d time.Duration) { mqttbridge.StaleDelay = d }(mqttbridge.StaleDelay)
	mqttbridge.StaleDelay = 200 * time.Millisecond
	s, url := broker(t)
	// Left by an earlier run, when zone 9 had a name.
	stale := "homeassistant/binary_sensor/dscd/zone_9/config"
	other := "homeassistant/binary_sensor/otherpanel/zone_9/config"
	s.Publish(stale, []byte(`{"name":"Old"}`), true, 1)
	s.Publish(other, []byte(`{"name":"Not ours"}`), true, 1)
	_, _ = run(t, mqttConfig(url))
	retained(t, s, "dsc/zone/3/state", is("closed"))
	for range 300 {
		if _, found := s.Topics.Retained.Get(stale); !found {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, found := s.Topics.Retained.Get(stale); found {
		t.Error("stale discovery config wasn't removed")
	}
	if _, found := s.Topics.Retained.Get(other); !found {
		t.Error("another node's discovery config was removed")
	}
}

func TestBrokerRestart(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	s, closeBroker := newBroker(t, addr)
	sim, _ := run(t, mqttConfig("mqtt://"+addr))
	retained(t, s, "dsc/zone/3/state", is("closed"))

	// A broker that lost its retained messages gets them all back.
	closeBroker()
	sim.OpenZone(3) // while the broker is down
	s2, _ := newBroker(t, addr)
	retained(t, s2, "dsc/status", is("online"))
	retained(t, s2, "dsc/zone/3/state", is("open"))
	retained(t, s2, "homeassistant/binary_sensor/dscd/zone_3/config", func(string) bool { return true })
}

func TestRetainedCommandIgnored(t *testing.T) {
	s, url := broker(t)
	// Published once, long ago, with the retain flag.
	s.Publish("dsc/partition/1/set", []byte("ARM_HOME"), true, 1)
	cfg := mqttConfig(url)
	cfg.Commands = true
	sim, _ := run(t, cfg)
	retained(t, s, "dsc/zone/3/state", is("closed"))

	var results atomic.Int32
	if err := s.Subscribe("dsc/command/result", 3, func(*mqtt.Client, packets.Subscription, packets.Packet) {
		results.Add(1)
	}); err != nil {
		t.Fatal(err)
	}
	// A normal command still works. Commands run in order, so by then the
	// retained one would have run too.
	for range 100 {
		s.Publish("dsc/keypad/set", []byte("1"), false, 1)
		if results.Load() > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if results.Load() == 0 {
		t.Fatal("the bridge isn't running commands")
	}
	if slices.Contains(sim.Received(), protocol.Message(protocol.PartitionArmStay{Partition: 1})) {
		t.Error("a retained command armed the panel")
	}
}
