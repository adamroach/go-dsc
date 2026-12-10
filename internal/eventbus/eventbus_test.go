package eventbus

import (
	"testing"
	"time"

	"github.com/adamroach/go-dsc/panel"
	"github.com/adamroach/go-dsc/protocol"
	"go.uber.org/zap"
)

func TestFanOutAndDrop(t *testing.T) {
	b := NewBus(zap.NewNop())
	fast := b.Subscribe("fast", 10)
	slow := b.Subscribe("slow", 1)

	for z := 1; z <= 3; z++ {
		b.Publish(Event{Message: protocol.ZoneOpen{Zone: z}})
	}
	if len(fast.C) != 3 || fast.Dropped() != 0 {
		t.Errorf("fast: %d queued, %d dropped", len(fast.C), fast.Dropped())
	}
	if len(slow.C) != 1 || slow.Dropped() != 2 {
		t.Errorf("slow: %d queued, %d dropped", len(slow.C), slow.Dropped())
	}
	if e := <-slow.C; e.Message != (protocol.ZoneOpen{Zone: 1}) {
		t.Errorf("slow got %v, want the oldest event", e.Message)
	}

	slow.Close()
	slow.Close() // idempotent
	if _, ok := <-slow.C; ok {
		t.Error("closed subscription still delivers")
	}
	b.Publish(Event{}) // must not panic on the closed subscription

	b.Close()
	if _, ok := <-fast.C; !ok {
		t.Error("buffered events lost on Close")
	}
	late := b.Subscribe("late", 1)
	if _, ok := <-late.C; ok {
		t.Error("subscription after Close is open")
	}
}

func TestNewResolvesNames(t *testing.T) {
	p := panel.New(panel.WithNames(panel.Names{
		Zones:      map[int]string{3: "Back Door"},
		Partitions: map[int]string{1: "House"},
		Users:      map[int]string{2: "Adam"},
	}))
	now := time.Now()

	e := New(now, protocol.ZoneAlarm{Partition: 1, Zone: 3}, nil, p)
	if e.Zone != 3 || e.ZoneName != "Back Door" || e.Partition != 1 || e.PartitionName != "House" || e.User != 0 {
		t.Errorf("zone alarm event = %+v", e)
	}
	e = New(now, protocol.UserOpening{Partition: 1, User: 2}, nil, p)
	if e.UserName != "Adam" || e.ZoneName != "" {
		t.Errorf("user opening event = %+v", e)
	}
	if e.Name() != "user_opening" {
		t.Errorf("Name = %q", e.Name())
	}

	e = New(now, protocol.PartitionDisarm{Partition: 1, AccessCode: "123456"}, nil, p)
	if e.Fields()["AccessCode"] == "123456" {
		t.Error("Fields leaks the access code")
	}
}

func TestSnakeCase(t *testing.T) {
	for in, want := range map[string]string{
		"ZoneOpen":             "zone_open",
		"TLMLine1Trouble":      "tlm_line1_trouble",
		"PanelACTrouble":       "panel_ac_trouble",
		"LCDUpdate":            "lcd_update",
		"FTCTrouble":           "ftc_trouble",
		"KeybusFaultRestore":   "keybus_fault_restore",
		"PartitionArmWithCode": "partition_arm_with_code",
	} {
		if got := SnakeCase(in); got != want {
			t.Errorf("SnakeCase(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLinkEvent(t *testing.T) {
	e := Event{Link: &Link{Up: false, Error: "EOF"}}
	if e.Name() != "link_down" || e.Code() != 0 || len(e.Fields()) != 0 {
		t.Errorf("link event: %q %v %v", e.Name(), e.Code(), e.Fields())
	}
}

func TestReport(t *testing.T) {
	p := panel.New()
	now := time.Now()
	apply := func(m protocol.Message) Event { return New(now, m, p.Apply(m), p) }

	// A status report: first reports and restatements.
	for _, m := range []protocol.Message{
		protocol.SoftwareVersion{Version: "010102"},
		protocol.KeybusFaultRestore{},
		protocol.PartitionReady{Partition: 1},
		protocol.TroubleLEDOff{Partition: 1},
		protocol.ZoneRestored{Zone: 3},
		protocol.ZoneRestored{Zone: 3},
	} {
		if e := apply(m); !e.Report {
			t.Errorf("%v: Report = false", m)
		}
	}
	// Real changes, and alarms even when first reported.
	for _, m := range []protocol.Message{
		protocol.ZoneOpen{Zone: 3},
		protocol.PartitionNotReady{Partition: 1},
		protocol.PartitionInAlarm{Partition: 2},
		protocol.ZoneAlarm{Partition: 2, Zone: 9},
		protocol.KeybusFault{},
		protocol.InvalidAccessCode{Partition: 1},
	} {
		if e := apply(m); e.Report {
			t.Errorf("%v: Report = true", m)
		}
	}
}

func TestSeverity(t *testing.T) {
	for _, tc := range []struct {
		e    Event
		want Severity
	}{
		{Event{Message: protocol.ZoneAlarm{Zone: 1}}, SeverityAlarm},
		{Event{Message: protocol.PanelACTrouble{}}, SeverityTrouble},
		{Event{Message: protocol.ZoneOpen{Zone: 1}}, SeverityInfo},
		{Event{Message: protocol.ZoneOpen{Zone: 1}, Report: true}, SeverityDebug},
		{Event{Message: protocol.LEDStatus{}}, SeverityDebug},
		{Event{Link: &Link{Up: false}}, SeverityTrouble},
		{Event{Link: &Link{Up: true}}, SeverityInfo},
	} {
		if got := tc.e.Severity(); got != tc.want {
			t.Errorf("%s: Severity = %v, want %v", tc.e.Name(), got, tc.want)
		}
	}
}
