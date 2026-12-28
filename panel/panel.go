// Package panel tracks the state of a DSC PowerSeries panel from the
// messages an IT-100 reports.
//
// Feed every message to [Panel.Apply], usually from an it100.Client
// handler. Apply updates the state and returns what changed, as
// [ZoneChange], [PartitionChange] and so on. [Panel.Snapshot] returns a
// copy of the whole state at any time.
//
//	p := panel.New(panel.WithNames(panel.Names{Zones: map[int]string{1: "Front Door"}}))
//	client.OnMessage(func(m protocol.Message) {
//		for _, ch := range p.Apply(m) {
//			if zc, ok := ch.(panel.ZoneChange); ok && zc.New.Open {
//				fmt.Println(zc.New.Name, "opened")
//			}
//		}
//	})
//
// The IT-100 reports state changes as they happen, plus a full status
// report on request (it100.Client requests one after every connect). Until
// that report arrives, Seen and Present are false.
package panel

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/adamroach/go-dsc/protocol"
)

// Names maps numbers to names, overriding the panel's labels.
type Names struct {
	Zones      map[int]string
	Partitions map[int]string
	Users      map[int]string
}

// Option configures a Panel.
type Option func(*Panel)

// WithNames sets names that override the panel's labels.
func WithNames(n Names) Option {
	return func(p *Panel) { p.names = cloneNames(n) }
}

// WithClock sets the clock used for Changed times. The default is time.Now.
func WithClock(now func() time.Time) Option {
	return func(p *Panel) { p.now = now }
}

// Panel is the state of one panel. Its methods are safe for concurrent use.
type Panel struct {
	mu          sync.RWMutex
	now         func() time.Time
	names       Names
	labels      map[int]string
	zones       [MaxZones]Zone
	parts       [MaxPartitions]Partition
	keypad      Keypad
	troubles    Troubles
	thermostats [MaxThermostats]Thermostat
	firmware    string

	// armedKnown records which partitions have reported whether they are
	// armed. restore* hold WithHistory entries not yet matched by a report.
	armedKnown   [MaxPartitions]bool
	restoreZones map[int]ZoneHistory
	restoreParts map[int]PartitionHistory
}

// New returns a Panel with nothing reported yet.
func New(opts ...Option) *Panel {
	p := &Panel{now: time.Now, labels: map[int]string{}}
	for i := range p.zones {
		p.zones[i].Number = i + 1
	}
	for i := range p.parts {
		p.parts[i].Number = i + 1
	}
	for i := range p.thermostats {
		p.thermostats[i].Number = i + 1
	}
	blank := strings.Repeat(" ", 16)
	p.keypad.LCD = [2]string{blank, blank}
	for _, opt := range opts {
		opt(p)
	}
	return p
}

func cloneNames(n Names) Names {
	return Names{Zones: maps.Clone(n.Zones), Partitions: maps.Clone(n.Partitions), Users: maps.Clone(n.Users)}
}

// Apply updates the state from m and returns what changed, if anything.
// Messages that don't describe state (acknowledgements, InvalidAccessCode,
// alarms on keys, ...) change nothing; act on those directly.
func (p *Panel) Apply(m protocol.Message) []Change {
	p.mu.Lock()
	defer p.mu.Unlock()
	before := p.viewLocked()
	p.applyLocked(m)
	return diff(before, p.viewLocked())
}

// SetNames replaces the name overrides and returns the zones and
// partitions whose names changed. Use it to reload configuration.
func (p *Panel) SetNames(n Names) []Change {
	p.mu.Lock()
	defer p.mu.Unlock()
	before := p.viewLocked()
	p.names = cloneNames(n)
	return diff(before, p.viewLocked())
}

// Snapshot returns a copy of the whole state.
func (p *Panel) Snapshot() State {
	p.mu.RLock()
	defer p.mu.RUnlock()
	v := p.viewLocked()
	return State{
		Zones:           v.zones,
		Partitions:      v.parts,
		Keypad:          v.keypad,
		Troubles:        v.troubles,
		Thermostats:     v.thermostats,
		Labels:          maps.Clone(p.labels),
		FirmwareVersion: p.firmware,
	}
}

// Zone returns zone n (1-64).
func (p *Panel) Zone(n int) (Zone, bool) {
	if n < 1 || n > MaxZones {
		return Zone{}, false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.zoneLocked(n - 1), true
}

// Partition returns partition n (1-8).
func (p *Panel) Partition(n int) (Partition, bool) {
	if n < 1 || n > MaxPartitions {
		return Partition{}, false
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.partitionLocked(n - 1), true
}

// UserName returns the configured name of user u, or "User u".
func (p *Panel) UserName(u int) string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.userNameLocked(u)
}

func (p *Panel) userNameLocked(u int) string {
	if name := p.names.Users[u]; name != "" {
		return name
	}
	return fmt.Sprintf("User %d", u)
}

// view is the state with names resolved, used for snapshots and diffs.
type view struct {
	zones       []Zone
	parts       []Partition
	keypad      Keypad
	troubles    Troubles
	thermostats []Thermostat
}

func (p *Panel) viewLocked() view {
	v := view{
		zones:       make([]Zone, MaxZones),
		parts:       make([]Partition, MaxPartitions),
		keypad:      p.keypad,
		thermostats: slices.Clone(p.thermostats[:]),
		troubles:    p.troubles,
	}
	v.troubles.WirelessKeysLowBattery = slices.Clone(p.troubles.WirelessKeysLowBattery)
	v.troubles.HandheldKeypadsLowBattery = slices.Clone(p.troubles.HandheldKeypadsLowBattery)
	for i := range v.zones {
		v.zones[i] = p.zoneLocked(i)
	}
	for i := range v.parts {
		v.parts[i] = p.partitionLocked(i)
	}
	return v
}

func diff(old, new view) []Change {
	var out []Change
	for i := range old.zones {
		if old.zones[i] != new.zones[i] {
			out = append(out, ZoneChange{Old: old.zones[i], New: new.zones[i]})
		}
	}
	for i := range old.parts {
		if old.parts[i] != new.parts[i] {
			out = append(out, PartitionChange{Old: old.parts[i], New: new.parts[i]})
		}
	}
	if old.keypad != new.keypad {
		out = append(out, KeypadChange{Old: old.keypad, New: new.keypad})
	}
	if !old.troubles.equal(new.troubles) {
		out = append(out, TroublesChange{Old: old.troubles, New: new.troubles})
	}
	for i := range old.thermostats {
		if old.thermostats[i] != new.thermostats[i] {
			out = append(out, ThermostatChange{Old: old.thermostats[i], New: new.thermostats[i]})
		}
	}
	return out
}

func (p *Panel) zoneLocked(i int) Zone {
	z := p.zones[i]
	n := i + 1
	z.Name, z.Named = resolveName(p.names.Zones[n], p.labels[n],
		fmt.Sprintf("Zone %d", n), fmt.Sprintf("Zone %02d", n))
	return z
}

func (p *Panel) partitionLocked(i int) Partition {
	pt := p.parts[i]
	n := i + 1
	defaults := []string{fmt.Sprintf("Partition %d", n)}
	if n == 1 {
		defaults = append(defaults, "System")
	}
	pt.Name, pt.Named = resolveName(p.names.Partitions[n], p.labels[100+n], defaults[0], defaults[1:]...)
	if pt.LastUser != 0 {
		pt.LastUserName = p.userNameLocked(pt.LastUser)
	}
	return pt
}

// resolveName picks the configured name, else a label that isn't a factory
// default, else fallback. named reports whether the result is a real name.
func resolveName(configured, label, fallback string, otherDefaults ...string) (name string, named bool) {
	if configured != "" {
		return configured, true
	}
	if label == "" || label == fallback || slices.Contains(otherDefaults, label) {
		return fallback, false
	}
	return label, true
}

// normalizeLabel collapses the space padding in panel labels.
func normalizeLabel(s string) string { return strings.Join(strings.Fields(s), " ") }

func (p *Panel) zone(n int) *Zone {
	if n < 1 || n > MaxZones {
		return nil
	}
	return &p.zones[n-1]
}

func (p *Panel) partition(n int) *Partition {
	if n < 1 || n > MaxPartitions {
		return nil
	}
	pt := &p.parts[n-1]
	pt.Present = true
	return pt
}

func (p *Panel) thermostat(n int) *Thermostat {
	if n < 1 || n > MaxThermostats {
		return nil
	}
	t := &p.thermostats[n-1]
	t.Seen = true
	return t
}

func (p *Panel) setOpen(n int, open bool) {
	z := p.zone(n)
	if z == nil {
		return
	}
	if !z.Seen {
		p.restoreZone(z, open)
	} else if z.Open != open {
		z.Changed = p.now()
	}
	z.Seen, z.Open = true, open
}

func (p *Panel) setZoneFlag(n int, set func(*Zone)) {
	if z := p.zone(n); z != nil {
		set(z)
	}
}

func (p *Panel) setPartition(n int, set func(*Partition)) {
	if pt := p.partition(n); pt != nil {
		set(pt)
	}
}

func (p *Panel) setArmed(pt *Partition, armed bool) {
	first := !p.armedKnown[pt.Number-1]
	p.armedKnown[pt.Number-1] = true
	if !(first && p.restorePartition(pt, armed)) && pt.Armed != armed {
		pt.Changed = p.now()
	}
	pt.Armed = armed
	pt.ExitDelay, pt.EntryDelay = false, false
	if armed {
		pt.Ready, pt.ReadyToForceArm = false, false
	} else {
		pt.Alarm = false
	}
}

// clearTroubles drops every trouble once no partition's trouble LED is on.
// A trouble that ended while the IT-100 was disconnected has no restore
// message, and FTCTrouble and BufferNearFull never have one, but the LED
// is part of every status report. Keybus has its own message there.
func (p *Panel) clearTroubles() {
	for _, pt := range p.parts {
		if pt.Present && pt.TroubleLED {
			return
		}
	}
	p.troubles = Troubles{Keybus: p.troubles.Keybus}
	for i := range p.zones {
		z := &p.zones[i]
		z.Tamper, z.Fault, z.LowBattery = false, false, false
	}
}

// setMember adds or removes n from a sorted set.
func setMember(set []int, n int, present bool) []int {
	i, found := slices.BinarySearch(set, n)
	switch {
	case present && !found:
		return slices.Insert(set, i, n)
	case !present && found:
		return slices.Delete(set, i, i+1)
	}
	return set
}

func (p *Panel) applyLocked(msg protocol.Message) {
	t := &p.troubles
	switch m := msg.(type) {
	// Zones.
	case protocol.ZoneOpen:
		p.setOpen(m.Zone, true)
	case protocol.ZoneRestored:
		p.setOpen(m.Zone, false)
	case protocol.ZoneAlarm:
		p.setZoneFlag(m.Zone, func(z *Zone) { z.Alarm = true })
	case protocol.ZoneAlarmRestore:
		p.setZoneFlag(m.Zone, func(z *Zone) { z.Alarm = false })
	case protocol.ZoneTamper:
		p.setZoneFlag(m.Zone, func(z *Zone) { z.Tamper = true })
	case protocol.ZoneTamperRestore:
		p.setZoneFlag(m.Zone, func(z *Zone) { z.Tamper = false })
	case protocol.ZoneFault:
		p.setZoneFlag(m.Zone, func(z *Zone) { z.Fault = true })
	case protocol.ZoneFaultRestore:
		p.setZoneFlag(m.Zone, func(z *Zone) { z.Fault = false })
	case protocol.DeviceLowBattery:
		p.setZoneFlag(m.Zone, func(z *Zone) { z.LowBattery = true })
	case protocol.DeviceLowBatteryRestore:
		p.setZoneFlag(m.Zone, func(z *Zone) { z.LowBattery = false })

	// Partitions.
	case protocol.PartitionReady:
		// Ready means it can be armed now, so it isn't armed.
		p.setPartition(m.Partition, func(pt *Partition) {
			p.setArmed(pt, false)
			pt.Ready, pt.ReadyToForceArm, pt.Lockout = true, false, false
		})
	case protocol.PartitionNotReady:
		p.setPartition(m.Partition, func(pt *Partition) {
			pt.Ready, pt.ReadyToForceArm, pt.Lockout = false, false, false
		})
	case protocol.PartitionReadyToForceArm:
		p.setPartition(m.Partition, func(pt *Partition) {
			p.setArmed(pt, false)
			pt.Ready, pt.ReadyToForceArm = false, true
		})
	case protocol.PartitionArmed:
		p.setPartition(m.Partition, func(pt *Partition) {
			p.setArmed(pt, true)
			pt.ArmMode = m.Mode
		})
	case protocol.PartitionDisarmed:
		p.setPartition(m.Partition, func(pt *Partition) {
			p.setArmed(pt, false)
			pt.Lockout = false
		})
	case protocol.PartitionInAlarm:
		p.setPartition(m.Partition, func(pt *Partition) { pt.Alarm = true })
	case protocol.ExitDelayInProgress:
		p.setPartition(m.Partition, func(pt *Partition) { pt.ExitDelay = true })
	case protocol.EntryDelayInProgress:
		p.setPartition(m.Partition, func(pt *Partition) { pt.EntryDelay = true })
	case protocol.KeypadLockout:
		p.setPartition(m.Partition, func(pt *Partition) { pt.Lockout = true })
	case protocol.TroubleLEDOn:
		p.setPartition(m.Partition, func(pt *Partition) { pt.TroubleLED = true })
	case protocol.TroubleLEDOff:
		p.setPartition(m.Partition, func(pt *Partition) { pt.TroubleLED = false })
		p.clearTroubles()
	case protocol.UserClosing:
		p.setPartition(m.Partition, func(pt *Partition) { pt.LastUser = m.User })
	case protocol.UserOpening:
		p.setPartition(m.Partition, func(pt *Partition) { pt.LastUser = m.User })

	// Troubles.
	case protocol.PanelBatteryTrouble:
		t.PanelBattery = true
	case protocol.PanelBatteryTroubleRestore:
		t.PanelBattery = false
	case protocol.PanelACTrouble:
		t.PanelAC = true
	case protocol.PanelACRestore:
		t.PanelAC = false
	case protocol.SystemBellTrouble:
		t.Bell = true
	case protocol.SystemBellTroubleRestore:
		t.Bell = false
	case protocol.TLMLine1Trouble:
		t.TLMLine1 = true
	case protocol.TLMLine1TroubleRestore:
		t.TLMLine1 = false
	case protocol.TLMLine2Trouble:
		t.TLMLine2 = true
	case protocol.TLMLine2TroubleRestore:
		t.TLMLine2 = false
	case protocol.FTCTrouble:
		t.FTC = true
	case protocol.BufferNearFull:
		t.BufferNearFull = true
	case protocol.SystemTamper:
		t.SystemTamper = true
	case protocol.SystemTamperRestore:
		t.SystemTamper = false
	case protocol.HomeAutomationTrouble:
		t.HomeAutomation = true
	case protocol.HomeAutomationTroubleRestore:
		t.HomeAutomation = false
	case protocol.FireTroubleAlarm:
		t.Fire = true
	case protocol.FireTroubleAlarmRestore:
		t.Fire = false
	case protocol.KeybusFault:
		t.Keybus = true
	case protocol.KeybusFaultRestore:
		t.Keybus = false
	case protocol.WirelessKeyLowBattery:
		t.WirelessKeysLowBattery = setMember(t.WirelessKeysLowBattery, m.Key, true)
	case protocol.WirelessKeyLowBatteryRestore:
		t.WirelessKeysLowBattery = setMember(t.WirelessKeysLowBattery, m.Key, false)
	case protocol.HandheldKeypadLowBattery:
		t.HandheldKeypadsLowBattery = setMember(t.HandheldKeypadsLowBattery, m.Keypad, true)
	case protocol.HandheldKeypadLowBatteryRestore:
		t.HandheldKeypadsLowBattery = setMember(t.HandheldKeypadsLowBattery, m.Keypad, false)

	// Virtual keypad.
	case protocol.LCDUpdate:
		p.writeLCD(m.Line, m.Column, m.Text)
	case protocol.LCDCursor:
		p.keypad.Cursor, p.keypad.CursorLine, p.keypad.CursorColumn = m.Type, m.Line, m.Column
	case protocol.LEDStatus:
		if m.LED >= protocol.LEDReady && m.LED <= protocol.LEDAC {
			p.keypad.LEDs[m.LED-1] = m.State
		}

	// Thermostats.
	case protocol.IndoorTemperatureBroadcast:
		if th := p.thermostat(m.Thermostat); th != nil {
			th.Indoor = m.Temperature
		}
	case protocol.OutdoorTemperatureBroadcast:
		if th := p.thermostat(m.Thermostat); th != nil {
			th.Outdoor = m.Temperature
		}
	case protocol.ThermostatSetPoints:
		if th := p.thermostat(m.Thermostat); th != nil {
			th.CoolPoint, th.HeatPoint = m.Cool, m.Heat
		}

	// Module information.
	case protocol.BroadcastLabel:
		p.labels[m.Label] = normalizeLabel(m.Text)
	case protocol.SoftwareVersion:
		p.firmware = m.Version
	}
}

// writeLCD writes text at line, column of the 2x16 display. Text that runs
// past the end of line 0 continues on line 1, as the IT-100 sends a full
// 32-character screen as one update at 0, 0.
func (p *Panel) writeLCD(line, column int, text string) {
	screen := []byte(p.keypad.LCD[0] + p.keypad.LCD[1])
	off := line*16 + column
	if off < 0 || off >= len(screen) {
		return
	}
	copy(screen[off:], text)
	p.keypad.LCD = [2]string{string(screen[:16]), string(screen[16:])}
}
