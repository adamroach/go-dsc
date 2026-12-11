package panel_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/adamroach/go-dsc/panel"
	"github.com/adamroach/go-dsc/protocol"
)

func TestHistoryRestore(t *testing.T) {
	// The first run: an initial status report, then real changes.
	a, ca := newPanel()
	applyAll(a,
		protocol.ZoneRestored{Zone: 3}, protocol.ZoneRestored{Zone: 4}, protocol.ZoneRestored{Zone: 5},
		protocol.PartitionReady{Partition: 1})
	ca.t = t0.Add(time.Minute)
	applyAll(a, protocol.ZoneOpen{Zone: 3}, protocol.ZoneOpen{Zone: 4})
	ca.t = t0.Add(2 * time.Minute)
	applyAll(a, protocol.ZoneRestored{Zone: 3},
		protocol.PartitionArmed{Partition: 1, Mode: protocol.ArmedAway}, protocol.UserClosing{Partition: 1, User: 7})
	ca.t = t0.Add(3 * time.Minute)
	applyAll(a, protocol.UserOpening{Partition: 1, User: 8}, protocol.PartitionDisarmed{Partition: 1})

	h := a.History()
	if len(h.Zones) != 2 || len(h.Partitions) != 1 {
		t.Fatalf("History = %+v, want zones 3 and 4 and partition 1", h)
	}
	b, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	var saved panel.History
	if err := json.Unmarshal(b, &saved); err != nil {
		t.Fatal(err)
	}

	// The second run. Zone 4 closed while nobody was watching.
	p, cp := newPanel(panel.WithHistory(saved))
	cp.t = t0.Add(time.Hour)
	if got := p.History(); len(got.Zones) != 2 || len(got.Partitions) != 1 {
		t.Errorf("History before any report = %+v, want the restored entries", got)
	}
	applyAll(p,
		protocol.PartitionReady{Partition: 1},
		protocol.ZoneRestored{Zone: 3}, protocol.ZoneRestored{Zone: 4}, protocol.ZoneRestored{Zone: 5})

	z3, _ := p.Zone(3)
	z4, _ := p.Zone(4)
	z5, _ := p.Zone(5)
	if !z3.Changed.Equal(t0.Add(2 * time.Minute)) {
		t.Errorf("zone 3 Changed = %v, want the saved time", z3.Changed)
	}
	if !z4.Changed.IsZero() {
		t.Errorf("zone 4 Changed = %v, want zero (it changed while down)", z4.Changed)
	}
	if !z5.Changed.IsZero() {
		t.Errorf("zone 5 Changed = %v, want zero (never changed)", z5.Changed)
	}
	pt, _ := p.Partition(1)
	if !pt.Changed.Equal(t0.Add(3*time.Minute)) || pt.LastUser != 8 {
		t.Errorf("partition 1 = Changed %v, LastUser %d; want the saved time and user 8", pt.Changed, pt.LastUser)
	}

	// Later changes use the clock as usual, and a second status report
	// restores nothing more.
	cp.t = t0.Add(2 * time.Hour)
	applyAll(p, protocol.ZoneOpen{Zone: 3})
	if z3, _ := p.Zone(3); !z3.Changed.Equal(cp.t) {
		t.Errorf("zone 3 Changed after opening = %v, want %v", z3.Changed, cp.t)
	}
	if got := p.History(); len(got.Zones) != 1 {
		t.Errorf("History zones = %v, want only zone 3", got.Zones)
	}
}

func TestHistoryArmedMismatch(t *testing.T) {
	// Saved disarmed, but the partition was armed while the program was
	// down: the restored time would be wrong, so arming uses the clock.
	p, c := newPanel(panel.WithHistory(panel.History{Partitions: map[int]panel.PartitionHistory{
		1: {Armed: false, Changed: t0, LastUser: 3},
	}}))
	c.t = t0.Add(time.Hour)
	applyAll(p, protocol.PartitionArmed{Partition: 1, Mode: protocol.ArmedStay})
	pt, _ := p.Partition(1)
	if !pt.Changed.Equal(c.t) || pt.LastUser != 0 {
		t.Errorf("partition 1 = Changed %v, LastUser %d; want %v and 0", pt.Changed, pt.LastUser, c.t)
	}
}
