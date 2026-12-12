package hooks

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/adamroach/go-dsc/internal/config"
	"github.com/adamroach/go-dsc/internal/eventbus"
	"github.com/adamroach/go-dsc/panel"
	"github.com/adamroach/go-dsc/protocol"
	"go.uber.org/zap"
)

// leftOpenRig runs a LeftOpen in a synctest bubble and records what it
// publishes.
type leftOpenRig struct {
	t   *testing.T
	bus *eventbus.Bus
	lo  *LeftOpen
	mu  sync.Mutex
	got []eventbus.Event
}

func newLeftOpenRig(t *testing.T, cfg config.Hooks) *leftOpenRig {
	r := &leftOpenRig{t: t, bus: eventbus.NewBus(zap.NewNop())}
	r.lo = NewLeftOpen(cfg, func(e eventbus.Event) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.got = append(r.got, e)
	}, zap.NewNop())
	ctx, cancel := context.WithCancel(t.Context())
	sub := r.bus.Subscribe("left-open", 16)
	done := make(chan struct{})
	go func() { r.lo.Run(ctx, sub); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return r
}

func (r *leftOpenRig) publish(e eventbus.Event) {
	e.Time = time.Now()
	r.bus.Publish(e)
	synctest.Wait()
}

func (r *leftOpenRig) link(up bool) { r.publish(eventbus.Event{Link: &eventbus.Link{Up: up}}) }

// connect brings the link up and waits out LinkSettle.
func (r *leftOpenRig) connect() {
	r.link(true)
	r.sleep(LinkSettle)
}

// zone reports zone n opening or closing. oldSeen false makes it the
// first report (a status report), with changed as the restored time.
func (r *leftOpenRig) zone(n int, open, oldSeen bool, changed time.Time) {
	r.publish(eventbus.Event{Changes: []panel.Change{panel.ZoneChange{
		Old: panel.Zone{Number: n, Seen: oldSeen, Open: oldSeen && !open},
		New: panel.Zone{Number: n, Name: "Zone", Seen: true, Open: open, Changed: changed},
	}}})
}

func (r *leftOpenRig) open(n int)  { r.zone(n, true, true, time.Now()) }
func (r *leftOpenRig) close(n int) { r.zone(n, false, true, time.Now()) }

func (r *leftOpenRig) sleep(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

// take returns and forgets what was published.
func (r *leftOpenRig) take() []eventbus.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	got := r.got
	r.got = nil
	return got
}

// expect checks the published events' zones and afters, in any order.
func (r *leftOpenRig) expect(what string, want ...[2]any) []eventbus.Event {
	r.t.Helper()
	got := r.take()
	if len(got) != len(want) {
		r.t.Fatalf("%s: got %d events, want %d: %+v", what, len(got), len(want), got)
	}
	for _, w := range want {
		found := false
		for _, e := range got {
			if e.Zone == w[0].(int) && e.LeftOpen.After == w[1].(time.Duration) {
				found = true
			}
		}
		if !found {
			r.t.Errorf("%s: no event for zone %d after %v in %+v", what, w[0], w[1], got)
		}
	}
	return got
}

func execLeftOpen(after, repeat time.Duration, zones, exclude []int) config.ExecHook {
	return config.ExecHook{
		Events: []string{eventbus.EventZoneLeftOpen}, After: after, Repeat: repeat,
		Zones: zones, ExcludeZones: exclude, Command: []string{"/bin/true"}}
}

func TestLeftOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newLeftOpenRig(t, config.Hooks{
			Exec: []config.ExecHook{
				execLeftOpen(5*time.Minute, 0, nil, []int{11}),
				execLeftOpen(15*time.Minute, 0, nil, []int{11}),
			},
			Webhooks: []config.Webhook{{
				Events: []string{eventbus.EventZoneLeftOpen}, After: 5 * time.Minute, Zones: []int{11}, URL: "https://x"}},
		})
		r.connect()
		r.open(3)
		r.open(12)
		r.sleep(4 * time.Minute)
		r.expect("4m")
		r.close(12)
		r.sleep(time.Minute)
		got := r.expect("5m", [2]any{3, 5 * time.Minute})
		f := got[0].Fields()
		if f["OpenFor"] != 300 || f["After"] != 300 || f["SinceKnown"] != true || got[0].Name() != "zone_left_open" {
			t.Errorf("fields = %v", f)
		}
		r.sleep(10 * time.Minute)
		r.expect("15m", [2]any{3, 15 * time.Minute})
		r.sleep(time.Hour)
		r.expect("later")

		// Zone 11 is excluded by the exec hooks, but the webhook wants it.
		r.open(11)
		r.sleep(5 * time.Minute)
		r.expect("zone 11", [2]any{11, 5 * time.Minute})
		r.sleep(time.Hour)
		r.expect("zone 11 later")
	})
}

func TestLeftOpenRepeat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newLeftOpenRig(t, config.Hooks{Exec: []config.ExecHook{execLeftOpen(10*time.Minute, 30*time.Minute, nil, nil)}})
		r.connect()
		r.open(4)
		for _, at := range []string{"10m", "40m", "70m"} {
			r.sleep(time.Minute)
			r.expect("before " + at)
			if at == "10m" {
				r.sleep(9 * time.Minute)
			} else {
				r.sleep(29 * time.Minute)
			}
			r.expect(at, [2]any{4, 10 * time.Minute})
		}
		r.close(4)
		r.sleep(2 * time.Hour)
		r.expect("closed")
	})
}

func TestLeftOpenRestored(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newLeftOpenRig(t, config.Hooks{Exec: []config.ExecHook{execLeftOpen(5*time.Minute, 0, nil, nil)}})
		r.link(true)
		// The status report after connecting: zone 1 opened 4m ago (saved
		// state), zone 2 20m ago, zone 3 at an unknown time.
		r.zone(1, true, false, time.Now().Add(-4*time.Minute))
		r.zone(2, true, false, time.Now().Add(-20*time.Minute))
		r.zone(3, true, false, time.Time{})
		// Zone 1 reaches 5m a minute later; zone 2 passed it before dscd
		// saw it, so it doesn't fire.
		r.sleep(time.Minute - time.Second)
		r.expect("59s")
		r.sleep(time.Second)
		r.expect("1m", [2]any{1, 5 * time.Minute})
		r.sleep(4 * time.Minute)
		got := r.expect("5m", [2]any{3, 5 * time.Minute})
		if f := got[0].Fields(); f["SinceKnown"] != false {
			t.Errorf("zone 3 since known = %v", f["SinceKnown"])
		}
		r.sleep(time.Hour)
		r.expect("later")
	})
}

func TestLeftOpenLinkDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newLeftOpenRig(t, config.Hooks{Exec: []config.ExecHook{execLeftOpen(5*time.Minute, 0, nil, nil)}})
		r.connect()
		r.open(1)
		r.open(2)
		r.sleep(2 * time.Minute)
		r.link(false)
		r.sleep(10 * time.Minute)
		r.expect("down")
		r.link(true)
		r.zone(2, false, true, time.Now()) // closed while down
		r.sleep(LinkSettle - time.Second)
		r.expect("settling")
		r.sleep(time.Second)
		got := r.expect("settled", [2]any{1, 5 * time.Minute})
		if f := got[0].Fields(); f["OpenFor"] != 750 {
			t.Errorf("open for %v, want 750", f["OpenFor"])
		}
	})
}

func TestLeftOpenReload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newLeftOpenRig(t, config.Hooks{})
		r.connect()
		r.open(1)
		r.sleep(time.Minute)
		r.lo.SetConfig(config.Hooks{Exec: []config.ExecHook{
			execLeftOpen(5*time.Minute, 0, nil, nil),
			execLeftOpen(30*time.Second, 0, nil, nil), // already passed
		}})
		synctest.Wait()
		r.sleep(4 * time.Minute)
		r.expect("5m", [2]any{1, 5 * time.Minute})
	})
}

func TestLeftOpenMatches(t *testing.T) {
	lo := execLeftOpen(5*time.Minute, 0, nil, []int{11}).Filter
	plain := config.Filter{Events: []string{"zone_open"}}
	all := config.Filter{}
	ev := func(zone int, after time.Duration) eventbus.Event {
		return eventbus.Event{Zone: zone, LeftOpen: &eventbus.LeftOpen{After: after}}
	}
	open := event(protocol.ZoneOpen{Zone: 3})
	for _, c := range []struct {
		name string
		f    config.Filter
		e    eventbus.Event
		want bool
	}{
		{"left-open hook, its schedule", lo, ev(3, 5*time.Minute), true},
		{"left-open hook, other schedule", lo, ev(3, 15*time.Minute), false},
		{"left-open hook, excluded zone", lo, ev(11, 5*time.Minute), false},
		{"left-open hook, zone_open", lo, open, false},
		{"zone_open hook, left open", plain, ev(3, 5*time.Minute), false},
		{"catch-all hook, left open", all, ev(3, 5*time.Minute), false},
		{"zone_open hook, zone_open", plain, open, true},
	} {
		if got := matches(c.f, c.e); got != c.want {
			t.Errorf("%s: matches = %v", c.name, got)
		}
	}
}
