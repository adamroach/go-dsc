package panel_test

import (
	"bufio"
	"os"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/adamroach/go-dsc/panel"
	"github.com/adamroach/go-dsc/protocol"
)

var t0 = time.Date(2026, 12, 10, 16, 0, 0, 0, time.UTC)

// clock is a settable clock for WithClock.
type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newPanel(opts ...panel.Option) (*panel.Panel, *clock) {
	c := &clock{t: t0}
	return panel.New(append([]panel.Option{panel.WithClock(c.now)}, opts...)...), c
}

func applyAll(p *panel.Panel, msgs ...protocol.Message) []panel.Change {
	var out []panel.Change
	for _, m := range msgs {
		out = append(out, p.Apply(m)...)
	}
	return out
}

// TestReplayCapture feeds traffic captured from a real IT-100 (a status
// report, all labels, and frames with time stamps on) through a Panel.
func TestReplayCapture(t *testing.T) {
	f, err := os.Open("testdata/it100-capture.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	p, _ := newPanel(panel.WithNames(panel.Names{Zones: map[int]string{3: "Back Door"}}))
	sc := bufio.NewScanner(f)
	frames := 0
	for sc.Scan() {
		m, err := protocol.Decode(sc.Bytes())
		if err != nil {
			t.Fatalf("frame %q: %v", sc.Text(), err)
		}
		p.Apply(m)
		frames++
	}
	if frames < 250 {
		t.Fatalf("only %d frames", frames)
	}

	s := p.Snapshot()
	if s.FirmwareVersion != "010102" {
		t.Errorf("firmware = %q", s.FirmwareVersion)
	}
	for _, pt := range s.Partitions {
		wantPresent := pt.Number <= 2
		if pt.Present != wantPresent {
			t.Errorf("partition %d Present = %v", pt.Number, pt.Present)
		}
		if wantPresent && (!pt.Ready || pt.Armed || !pt.TroubleLED) {
			t.Errorf("partition %d = %+v, want ready, disarmed, trouble LED on", pt.Number, pt)
		}
	}
	if s.Partitions[0].Name != "Partition 1" || s.Partitions[0].Named {
		t.Errorf("partition 1 named %q (named=%v); its label is the default \"System\"", s.Partitions[0].Name, s.Partitions[0].Named)
	}
	for _, z := range s.Zones {
		if !z.Seen || z.Open || !z.Changed.IsZero() {
			t.Errorf("zone %+v, want seen, closed, unchanged", z)
		}
	}
	if z := s.Zones[2]; z.Name != "Back Door" || !z.Named {
		t.Errorf("zone 3 = %q, named=%v", z.Name, z.Named)
	}
	if z := s.Zones[0]; z.Name != "Zone 1" || z.Named {
		t.Errorf("zone 1 = %q, named=%v; its label is the default", z.Name, z.Named)
	}
	if len(s.Labels) != 67+8+32 { // 1-67, 101-108, 120-151
		t.Errorf("%d labels", len(s.Labels))
	}
	if s.Labels[65] != "Fire Zone" || s.Labels[1] != "Zone 01" {
		t.Errorf("labels not normalized: %q, %q", s.Labels[65], s.Labels[1])
	}
	k := s.Keypad
	if k.LED(protocol.LEDReady) != protocol.LEDOn || k.LED(protocol.LEDTrouble) != protocol.LEDOn ||
		k.LED(protocol.LEDArmed) != protocol.LEDOff {
		t.Errorf("LEDs = %v", k.LEDs)
	}
	if s.Troubles.Any() {
		t.Errorf("troubles = %+v", s.Troubles)
	}
}

func TestZoneChanges(t *testing.T) {
	p, clk := newPanel(panel.WithNames(panel.Names{Zones: map[int]string{5: "Kitchen"}}))

	// The first report of a zone is not a change in Open.
	ch := p.Apply(protocol.ZoneOpen{Zone: 5})
	if len(ch) != 1 {
		t.Fatalf("changes = %v", ch)
	}
	zc := ch[0].(panel.ZoneChange)
	if zc.Old.Seen || !zc.New.Seen || !zc.New.Open || !zc.New.Changed.IsZero() || zc.New.Name != "Kitchen" {
		t.Errorf("first report = %+v", zc)
	}

	// Repeats change nothing.
	if ch := p.Apply(protocol.ZoneOpen{Zone: 5}); len(ch) != 0 {
		t.Errorf("repeat changed %v", ch)
	}

	clk.t = t0.Add(time.Minute)
	ch = p.Apply(protocol.ZoneRestored{Zone: 5})
	zc = ch[0].(panel.ZoneChange)
	if zc.New.Open || !zc.New.Changed.Equal(clk.t) {
		t.Errorf("close = %+v", zc.New)
	}

	applyAll(p,
		protocol.ZoneAlarm{Partition: 1, Zone: 5},
		protocol.ZoneTamper{Partition: 1, Zone: 5},
		protocol.ZoneFault{Zone: 5},
		protocol.DeviceLowBattery{Zone: 5},
	)
	z, _ := p.Zone(5)
	if !z.Alarm || !z.Tamper || !z.Fault || !z.LowBattery {
		t.Errorf("flags = %+v", z)
	}
	applyAll(p,
		protocol.ZoneAlarmRestore{Partition: 1, Zone: 5},
		protocol.ZoneTamperRestore{Partition: 1, Zone: 5},
		protocol.ZoneFaultRestore{Zone: 5},
		protocol.DeviceLowBatteryRestore{Zone: 5},
	)
	z, _ = p.Zone(5)
	if z.Alarm || z.Tamper || z.Fault || z.LowBattery {
		t.Errorf("flags after restore = %+v", z)
	}

	// Out-of-range numbers are ignored.
	if ch := applyAll(p, protocol.ZoneOpen{Zone: 0}, protocol.ZoneOpen{Zone: 65}); len(ch) != 0 {
		t.Errorf("out-of-range zones changed %v", ch)
	}
	if _, ok := p.Zone(65); ok {
		t.Error("Zone(65) ok")
	}
}

func TestArmingCycle(t *testing.T) {
	p, clk := newPanel(panel.WithNames(panel.Names{Users: map[int]string{1: "Adam"}}))
	p.Apply(protocol.PartitionReady{Partition: 1})

	applyAll(p, protocol.ExitDelayInProgress{Partition: 1})
	pt, _ := p.Partition(1)
	if !pt.ExitDelay || pt.Armed {
		t.Errorf("exit delay = %+v", pt)
	}

	clk.t = t0.Add(time.Minute)
	applyAll(p,
		protocol.PartitionArmed{Partition: 1, Mode: protocol.ArmedAway},
		protocol.UserClosing{Partition: 1, User: 1},
	)
	pt, _ = p.Partition(1)
	if !pt.Armed || pt.ArmMode != protocol.ArmedAway || pt.ExitDelay || pt.Ready ||
		!pt.Changed.Equal(clk.t) || pt.LastUserName != "Adam" {
		t.Errorf("armed = %+v", pt)
	}

	applyAll(p,
		protocol.EntryDelayInProgress{Partition: 1},
		protocol.PartitionInAlarm{Partition: 1},
	)
	pt, _ = p.Partition(1)
	if !pt.EntryDelay || !pt.Alarm {
		t.Errorf("alarm = %+v", pt)
	}

	clk.t = t0.Add(2 * time.Minute)
	applyAll(p,
		protocol.UserOpening{Partition: 1, User: 2},
		protocol.PartitionDisarmed{Partition: 1},
	)
	pt, _ = p.Partition(1)
	if pt.Armed || pt.Alarm || pt.EntryDelay || !pt.Changed.Equal(clk.t) ||
		pt.LastUser != 2 || pt.LastUserName != "User 2" {
		t.Errorf("disarmed = %+v", pt)
	}

	// Ready means disarmed, even if we missed the disarm.
	applyAll(p, protocol.PartitionArmed{Partition: 1, Mode: protocol.ArmedStay}, protocol.PartitionReady{Partition: 1})
	if pt, _ = p.Partition(1); pt.Armed || !pt.Ready {
		t.Errorf("ready after armed = %+v", pt)
	}
}

func TestKeypad(t *testing.T) {
	p, _ := newPanel()
	ch := p.Apply(protocol.LCDUpdate{Line: 0, Column: 0, Text: "  Date     Time DEC 10/26  4:04p"})
	if len(ch) != 1 {
		t.Fatalf("changes = %v", ch)
	}
	k := ch[0].(panel.KeypadChange).New
	if k.LCD != [2]string{"  Date     Time ", "DEC 10/26  4:04p"} {
		t.Errorf("LCD = %q", k.LCD)
	}
	p.Apply(protocol.LCDUpdate{Line: 1, Column: 12, Text: "5:00p"})
	if s := p.Snapshot(); s.Keypad.LCD[1] != "DEC 10/26  45:00p"[:16] {
		t.Errorf("LCD line 1 = %q", s.Keypad.LCD[1])
	}
	applyAll(p,
		protocol.LEDStatus{LED: protocol.LEDArmed, State: protocol.LEDFlashing},
		protocol.LCDCursor{Type: protocol.CursorBlock, Line: 1, Column: 3},
	)
	k = p.Snapshot().Keypad
	if k.LED(protocol.LEDArmed) != protocol.LEDFlashing || k.Cursor != protocol.CursorBlock || k.CursorColumn != 3 {
		t.Errorf("keypad = %+v", k)
	}
	if ch := p.Apply(protocol.LCDUpdate{Line: 5, Text: "x"}); len(ch) != 0 {
		t.Errorf("off-screen write changed %v", ch)
	}
}

func TestTroubles(t *testing.T) {
	p, _ := newPanel()
	applyAll(p,
		protocol.PanelACTrouble{},
		protocol.KeybusFault{},
		protocol.WirelessKeyLowBattery{Key: 9},
		protocol.WirelessKeyLowBattery{Key: 2},
		protocol.WirelessKeyLowBattery{Key: 9},
		protocol.HandheldKeypadLowBattery{Keypad: 1},
	)
	tr := p.Snapshot().Troubles
	if !tr.PanelAC || !tr.Keybus || !slices.Equal(tr.WirelessKeysLowBattery, []int{2, 9}) ||
		!slices.Equal(tr.HandheldKeypadsLowBattery, []int{1}) || !tr.Any() {
		t.Errorf("troubles = %+v", tr)
	}
	ch := applyAll(p,
		protocol.PanelACRestore{},
		protocol.KeybusFaultRestore{},
		protocol.WirelessKeyLowBatteryRestore{Key: 2},
		protocol.WirelessKeyLowBatteryRestore{Key: 9},
		protocol.HandheldKeypadLowBatteryRestore{Keypad: 1},
	)
	if len(ch) != 5 {
		t.Errorf("%d changes, want 5", len(ch))
	}
	if tr := p.Snapshot().Troubles; tr.Any() {
		t.Errorf("troubles after restore = %+v", tr)
	}
}

func TestThermostats(t *testing.T) {
	p, _ := newPanel()
	applyAll(p,
		protocol.IndoorTemperatureBroadcast{Thermostat: 2, Temperature: 21},
		protocol.OutdoorTemperatureBroadcast{Thermostat: 2, Temperature: -5},
		protocol.ThermostatSetPoints{Thermostat: 2, Cool: 25, Heat: 18},
	)
	th := p.Snapshot().Thermostats[1]
	if !th.Seen || th.Indoor != 21 || th.Outdoor != -5 || th.CoolPoint != 25 || th.HeatPoint != 18 {
		t.Errorf("thermostat = %+v", th)
	}
}

func TestNames(t *testing.T) {
	p, _ := newPanel(panel.WithNames(panel.Names{Partitions: map[int]string{2: "Garage"}}))
	p.Apply(protocol.BroadcastLabel{Label: 7, Text: "Den Window                      "})
	p.Apply(protocol.BroadcastLabel{Label: 102, Text: "Shop                            "})

	if z, _ := p.Zone(7); z.Name != "Den Window" || !z.Named {
		t.Errorf("label name = %q named=%v", z.Name, z.Named)
	}
	if pt, _ := p.Partition(2); pt.Name != "Garage" {
		t.Errorf("configured name lost to label: %q", pt.Name)
	}

	ch := p.SetNames(panel.Names{Zones: map[int]string{7: "Study Window"}})
	var zoneRenamed, partRenamed bool
	for _, c := range ch {
		switch c := c.(type) {
		case panel.ZoneChange:
			zoneRenamed = c.Old.Name == "Den Window" && c.New.Name == "Study Window"
		case panel.PartitionChange:
			partRenamed = c.Old.Name == "Garage" && c.New.Name == "Shop"
		}
	}
	if len(ch) != 2 || !zoneRenamed || !partRenamed {
		t.Errorf("SetNames changes = %v", ch)
	}
	if got := p.UserName(40); got != "User 40" {
		t.Errorf("UserName = %q", got)
	}
}

func TestSnapshotIsACopy(t *testing.T) {
	p, _ := newPanel()
	p.Apply(protocol.WirelessKeyLowBattery{Key: 1})
	p.Apply(protocol.BroadcastLabel{Label: 1, Text: "Front"})
	s := p.Snapshot()
	s.Zones[0].Open = true
	s.Troubles.WirelessKeysLowBattery[0] = 99
	s.Labels[1] = "changed"

	s2 := p.Snapshot()
	if s2.Zones[0].Open || s2.Troubles.WirelessKeysLowBattery[0] != 1 || s2.Labels[1] != "Front" {
		t.Error("changing a snapshot changed the panel")
	}
}

func TestOpenZones(t *testing.T) {
	p, _ := newPanel()
	applyAll(p, protocol.ZoneOpen{Zone: 4}, protocol.ZoneOpen{Zone: 2}, protocol.ZoneRestored{Zone: 3})
	var got []int
	for z := range p.Snapshot().OpenZones() {
		got = append(got, z.Number)
	}
	if !slices.Equal(got, []int{2, 4}) {
		t.Errorf("open zones = %v", got)
	}
}

func TestConcurrentUse(t *testing.T) {
	p := panel.New()
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			for z := 1; z <= panel.MaxZones; z++ {
				p.Apply(protocol.ZoneOpen{Zone: z})
				p.Apply(protocol.ZoneRestored{Zone: (z + i) % panel.MaxZones})
			}
		})
		wg.Go(func() {
			for range 50 {
				_ = p.Snapshot()
				p.SetNames(panel.Names{})
			}
		})
	}
	wg.Wait()
}

func TestTroublesClearedByLED(t *testing.T) {
	p := panel.New()
	for _, m := range []protocol.Message{
		protocol.TroubleLEDOn{Partition: 1}, protocol.TroubleLEDOn{Partition: 2},
		protocol.PanelACTrouble{}, protocol.FTCTrouble{}, protocol.KeybusFault{},
		protocol.WirelessKeyLowBattery{Key: 3},
		protocol.ZoneTamper{Partition: 1, Zone: 4}, protocol.DeviceLowBattery{Zone: 5},
	} {
		p.Apply(m)
	}

	// One partition's LED is still on, so nothing is known to have ended.
	p.Apply(protocol.TroubleLEDOff{Partition: 1})
	if s := p.Snapshot(); !s.Troubles.PanelAC || !s.Zones[3].Tamper {
		t.Errorf("cleared with a trouble LED still on: %+v", s.Troubles)
	}

	changes := p.Apply(protocol.TroubleLEDOff{Partition: 2})
	s := p.Snapshot()
	if want := (panel.Troubles{Keybus: true}); !reflect.DeepEqual(s.Troubles, want) {
		t.Errorf("troubles = %+v, want only Keybus", s.Troubles)
	}
	if s.Zones[3].Tamper || s.Zones[4].LowBattery {
		t.Errorf("zones 4 and 5 = %+v, %+v", s.Zones[3], s.Zones[4])
	}
	// Partition 2, zones 4 and 5, and the troubles.
	if len(changes) != 4 {
		t.Errorf("changes = %+v", changes)
	}
}
