package view

import (
	"testing"
	"time"

	"github.com/adamroach/go-dsc/internal/eventbus"
	"github.com/adamroach/go-dsc/panel"
	"github.com/adamroach/go-dsc/protocol"
	"go.uber.org/zap"
)

func TestPartitionStatus(t *testing.T) {
	for _, tc := range []struct {
		p    panel.Partition
		want string
	}{
		{panel.Partition{Ready: true}, "ready"},
		{panel.Partition{}, "not_ready"},
		{panel.Partition{ReadyToForceArm: true}, "ready_to_force_arm"},
		{panel.Partition{Armed: true, ArmMode: protocol.ArmedStay}, "armed_stay"},
		{panel.Partition{Armed: true, ArmMode: protocol.ArmedZeroEntryAway}, "armed_zero_entry_away"},
		{panel.Partition{Armed: true, ExitDelay: true}, "exit_delay"},
		{panel.Partition{Armed: true, EntryDelay: true}, "entry_delay"},
		{panel.Partition{Armed: true, EntryDelay: true, Alarm: true}, "alarm"},
	} {
		if got := NewPartition(tc.p).Status; got != tc.want {
			t.Errorf("%+v: status %q, want %q", tc.p, got, tc.want)
		}
	}
}

func TestTroubles(t *testing.T) {
	got := NewTroubles(panel.Troubles{PanelAC: true, WirelessKeysLowBattery: []int{12}})
	if len(got.Active) != 2 || got.Active[0].ID != "ac" || got.Active[1].ID != "wireless_key_battery_12" {
		t.Errorf("troubles = %+v", got)
	}
}

type stubCommands struct{ Commands }

func (stubCommands) Connected() bool { return true }

func TestHistoryRing(t *testing.T) {
	bus := eventbus.NewBus(zap.NewNop())
	s := New(Options{Panel: panel.New(), Commands: stubCommands{}, Bus: bus, HistorySize: 3})
	now := time.Now()
	for z := 1; z <= 5; z++ {
		s.record(eventbus.Event{Time: now, Message: protocol.ZoneOpen{Zone: z}, Zone: z})
	}
	s.record(eventbus.Event{Time: now, Message: protocol.LEDStatus{}}) // not activity
	h := s.Activity()
	if len(h) != 3 || h[0].Zone != 3 || h[2].Zone != 5 {
		t.Errorf("history = %+v", h)
	}
	s.record(eventbus.Event{Time: now, Link: &eventbus.Link{Up: false, Error: "EOF"}})
	if l := s.Link(); l.Since != now || l.Error != "EOF" {
		t.Errorf("link = %+v", l)
	}
	if h := s.Activity(); h[2].Event != "link_down" || h[2].Severity != eventbus.SeverityTrouble {
		t.Errorf("link activity = %+v", h[2])
	}
}

func TestLeftOpenActivity(t *testing.T) {
	now := time.Date(2026, 12, 11, 20, 0, 0, 0, time.UTC)
	a, ok := NewActivity(eventbus.Event{
		Time: now, Zone: 3, ZoneName: "Back Door",
		LeftOpen: &eventbus.LeftOpen{Since: now.Add(-5 * time.Minute), SinceKnown: true, After: 5 * time.Minute},
	})
	if !ok || a.Event != "zone_left_open" || a.Title != "Zone Left Open" || a.Code != 0 ||
		a.Severity != eventbus.SeverityInfo || a.ZoneName != "Back Door" ||
		a.Fields["OpenFor"] != 300 || a.Fields["After"] != 300 || a.Fields["SinceKnown"] != true {
		t.Errorf("activity = %+v, %v", a, ok)
	}
}
