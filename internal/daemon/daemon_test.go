package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/adamroach/go-dsc/internal/config"
	"github.com/adamroach/go-dsc/internal/hooks"
	"github.com/adamroach/go-dsc/it100/it100test"
	"github.com/adamroach/go-dsc/protocol"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func testConfig(t *testing.T, hookOut string) *config.Config {
	t.Helper()
	return &config.Config{
		TCP: config.TCP{Address: "unused:0"},
		Panel: config.Panel{
			VirtualKeypad: true,
			AccessCodes:   config.AccessCodes{Default: "1234"},
			Names: config.Names{
				Zones:      map[int]string{3: "Back Door"},
				Partitions: map[int]string{1: "House"},
			},
		},
		Log: config.Log{Level: "info", Format: "json"},
		Hooks: config.Hooks{MaxConcurrent: 2, Exec: []config.ExecHook{{
			Events:  []string{"zone_open"},
			Command: []string{"sh", "-c", `cat > "$0"`, hookOut},
			Timeout: 10 * time.Second,
		}, {
			Events:  []string{"zone_restored"},
			Command: []string{"sh", "-c", `cat > "$0"`, hookOut + ".restored"},
			Timeout: 10 * time.Second,
		}}},
	}
}

// waitFor polls f until it is true or a few seconds pass.
func waitFor(t *testing.T, what string, f func() bool) {
	t.Helper()
	for range 500 {
		if f() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestEndToEnd(t *testing.T) {
	out := filepath.Join(t.TempDir(), "hook.json")
	cfg := testConfig(t, out)
	sim := it100test.New()
	core, logs := observer.New(zap.DebugLevel)
	level := zap.NewAtomicLevelAt(zap.InfoLevel)
	log := zap.New(core, zap.IncreaseLevel(level))
	d, err := New(cfg, Options{Dialer: sim, Log: log, Level: level})
	if err != nil {
		t.Fatal(err)
	}
	events := d.Bus().Subscribe("test", 1024)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error)
	go func() { done <- d.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run = %v", err)
		}
	}()

	// The link comes up and the status report populates the panel.
	waitFor(t, "status report", func() bool {
		z, _ := d.Panel().Zone(64)
		return z.Seen
	})
	if p, _ := d.Panel().Partition(1); !p.Present || p.Name != "House" {
		t.Errorf("partition 1 = %+v", p)
	}
	sawLinkUp := false
	for len(events.C) > 0 {
		if e := <-events.C; e.Link != nil && e.Link.Up {
			sawLinkUp = true
		}
	}
	if !sawLinkUp {
		t.Error("no link-up event")
	}

	// The status report's 64 "zone restored" messages don't run hooks.
	time.Sleep(200 * time.Millisecond)
	if _, err := os.Stat(out + ".restored"); err == nil {
		t.Error("status report ran the zone_restored hook")
	}
	if logs.FilterMessage("Zone Restored").FilterLevelExact(zap.InfoLevel).Len() != 0 {
		t.Error("status report logged at info")
	}

	// A zone opening reaches the exec hook with its configured name.
	if err := sim.OpenZone(3); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "exec hook", func() bool { _, err := os.Stat(out); return err == nil })
	waitFor(t, "hook output", func() bool { b, _ := os.ReadFile(out); return json.Valid(b) && len(b) > 0 })
	var p hooks.Payload
	b, _ := os.ReadFile(out)
	if err := json.Unmarshal(b, &p); err != nil || p.ZoneName != "Back Door" || p.Event != "zone_open" {
		t.Errorf("hook payload = %s (%v)", b, err)
	}
	if logs.FilterMessage("Zone Open").Len() != 1 {
		t.Errorf("zone open not logged at info: %v", logs.FilterMessage("Zone Open").All())
	}
	if logs.FilterMessage("LED Status").Len() != 0 {
		t.Error("LED status logged at info")
	}
	// Closing it again is a real change, so the restored hook runs.
	if err := sim.CloseZone(3); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "zone_restored hook", func() bool { _, err := os.Stat(out + ".restored"); return err == nil })

	// The panel asks for a code; the daemon answers from config.
	sim.ClearReceived()
	if err := sim.Send(protocol.CodeRequired{Partition: 1, Length: 4}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "code send", func() bool {
		r := sim.Received()
		return len(r) == 1 && r[0] == protocol.CodeSend{Partition: 1, AccessCode: "1234"}
	})

	// Reload renames the zone and raises the log level.
	next := testConfig(t, out)
	next.Panel.Names.Zones[3] = "Kitchen Door"
	next.Log.Level = "warn"
	renamed := d.Bus().Subscribe("renames", 64)
	d.Reload(next)
	select {
	case e := <-renamed.C:
		if len(e.Changes) != 1 || e.Message != nil {
			t.Errorf("rename event = %+v", e)
		}
	case <-time.After(time.Second):
		t.Error("reload published no rename")
	}
	if z, _ := d.Panel().Zone(3); z.Name != "Kitchen Door" {
		t.Errorf("zone 3 after reload = %q", z.Name)
	}
	if level.Enabled(zap.InfoLevel) {
		t.Error("log level not raised")
	}

	// Commands go through the client.
	if err := d.Client().ArmStay(t.Context(), 1); err != nil {
		t.Errorf("ArmStay: %v", err)
	}
}

func TestLinkDownEvent(t *testing.T) {
	sim := it100test.New()
	d, err := New(testConfig(t, filepath.Join(t.TempDir(), "x")), Options{Dialer: sim})
	if err != nil {
		t.Fatal(err)
	}
	events := d.Bus().Subscribe("test", 1024)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go d.Run(ctx)

	var got []bool
	waitFor(t, "link up then down", func() bool {
		for len(events.C) > 0 {
			if e := <-events.C; e.Link != nil {
				got = append(got, e.Link.Up)
				if e.Link.Up {
					sim.Disconnect()
				}
			}
		}
		return len(got) >= 2
	})
	if !got[0] || got[1] {
		t.Errorf("link events = %v", got)
	}
}

func TestLevels(t *testing.T) {
	for c, want := range map[protocol.Code]string{
		protocol.CodeZoneAlarm:          "warn",
		protocol.CodeZoneOpen:           "info",
		protocol.CodePartitionArmed:     "info",
		protocol.CodeLEDStatus:          "debug",
		protocol.CodeCommandAcknowledge: "debug",
	} {
		if got := level(c).String(); got != want {
			t.Errorf("level(%v) = %s, want %s", c, got, want)
		}
	}
}

func TestReloadKeepsTokenOfPublicListener(t *testing.T) {
	const token = "0123456789abcdef01234567"
	for _, tc := range []struct {
		name      string
		listen    string
		tailscale config.Tailscale
		next      string // a token too weak for the running listener
	}{
		{"address", "0.0.0.0:0", config.Tailscale{}, ""},
		{"tailnet", "", config.Tailscale{Enabled: true}, ""},
		{"funnel", "", config.Tailscale{Enabled: true, Funnel: true}, ""},
		{"funnel, short token", "", config.Tailscale{Enabled: true, Funnel: true}, "0123456789abcdef"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig(t, filepath.Join(t.TempDir(), "out"))
			cfg.HTTP = config.Listener{Listen: tc.listen, Token: token}
			cfg.Tailscale = tc.tailscale
			d, err := New(cfg, Options{Dialer: it100test.New()})
			if err != nil {
				t.Fatal(err)
			}
			status := func(token string) int {
				req := httptest.NewRequest("GET", "http://127.0.0.1/api/v1/state", nil)
				req.Header.Set("Authorization", "Bearer "+token)
				rec := httptest.NewRecorder()
				d.HTTPHandler().ServeHTTP(rec, req)
				return rec.Code
			}

			// The new listener only applies after a restart, so the token
			// stays. A second reload doesn't lift it either.
			next := *cfg
			next.HTTP = config.Listener{Listen: "127.0.0.1:0", Token: tc.next}
			next.Tailscale = config.Tailscale{}
			for i := range 2 {
				d.Reload(&next)
				if got := status(tc.next); got != http.StatusUnauthorized {
					t.Errorf("reload %d: the weak token gives HTTP %d, want 401", i+1, got)
				}
				if got := status(token); got != http.StatusOK {
					t.Errorf("reload %d: the old token gives HTTP %d, want 200", i+1, got)
				}
			}
		})
	}
}
