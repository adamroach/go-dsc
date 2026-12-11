package daemon

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/adamroach/go-dsc/it100/it100test"
)

// runUntil runs a daemon on a fresh sim, calls f once the status report is
// in, then stops the daemon.
func runUntil(t *testing.T, stateFile string, f func(d *Daemon, sim *it100test.Sim)) {
	t.Helper()
	cfg := testConfig(t, filepath.Join(t.TempDir(), "hook"))
	cfg.Hooks.Exec = nil
	cfg.Panel.StateFile = stateFile
	sim := it100test.New()
	d, err := New(cfg, Options{Dialer: sim})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error)
	go func() { done <- d.Run(ctx) }()
	waitFor(t, "status report", func() bool { z, _ := d.Panel().Zone(64); return z.Seen })
	f(d, sim)
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run = %v", err)
	}
}

func TestStateFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	var closed time.Time
	runUntil(t, path, func(d *Daemon, sim *it100test.Sim) {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("state file not created at startup: %v", err)
		}
		if err := sim.OpenZone(3); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "zone 3 open", func() bool { z, _ := d.Panel().Zone(3); return z.Open })
		if err := sim.CloseZone(3); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "zone 3 closed", func() bool { z, _ := d.Panel().Zone(3); return !z.Open })
		z, _ := d.Panel().Zone(3)
		closed = z.Changed
	})
	h, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := h.Zones[3]; got.Open || !got.Changed.Equal(closed) {
		t.Fatalf("saved zone 3 = %+v, want closed at %v", got, closed)
	}

	// A restart restores the time, which the status report alone can't.
	runUntil(t, path, func(d *Daemon, _ *it100test.Sim) {
		if z, _ := d.Panel().Zone(3); !z.Changed.Equal(closed) {
			t.Errorf("zone 3 Changed after restart = %v, want %v", z.Changed, closed)
		}
	})
	if h, _ := loadState(path); !h.Zones[3].Changed.Equal(closed) {
		t.Errorf("second run lost zone 3: %+v", h.Zones)
	}
}

func TestStateFileBad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A corrupt file is logged and replaced, not fatal.
	runUntil(t, path, func(*Daemon, *it100test.Sim) {})
	if _, err := loadState(path); err != nil {
		t.Errorf("state file not replaced: %v", err)
	}
}
