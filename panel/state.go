package panel

import (
	"iter"
	"slices"
	"time"

	"github.com/adamroach/go-dsc/protocol"
)

// Limits of a PowerSeries panel as seen through the IT-100.
const (
	MaxZones           = 64
	MaxPartitions      = 8
	MaxUsers           = 42
	MaxThermostats     = 4
	MaxWirelessKeys    = 16
	MaxHandheldKeypads = 4
)

// State is a snapshot of everything the panel has reported. It is a deep
// copy: changing it doesn't affect the Panel.
type State struct {
	// Zones holds all 64 zones; Zones[i] is zone i+1.
	Zones []Zone
	// Partitions holds all 8 partitions; Partitions[i] is partition i+1.
	// Partitions the panel never reported have Present false.
	Partitions  []Partition
	Keypad      Keypad
	Troubles    Troubles
	Thermostats []Thermostat
	// Labels holds the panel's programmed labels by number, with runs of
	// spaces collapsed: 1-64 zones, 65-67 system messages, 101-108
	// partitions, 120-151 command outputs.
	Labels map[int]string
	// FirmwareVersion is the IT-100's version, such as "010102".
	FirmwareVersion string
}

// OpenZones yields the zones that are open, in order.
func (s State) OpenZones() iter.Seq[Zone] {
	return func(yield func(Zone) bool) {
		for _, z := range s.Zones {
			if z.Open && !yield(z) {
				return
			}
		}
	}
}

// Zone is one zone's state.
type Zone struct {
	Number int
	// Name is the configured name, else the panel's label, else "Zone N".
	Name string
	// Named reports whether Name came from configuration or a label that
	// isn't the factory default.
	Named bool
	// Seen reports whether the panel has reported this zone's state.
	Seen       bool
	Open       bool
	Alarm      bool
	Tamper     bool
	Fault      bool
	LowBattery bool
	// Changed is when Open last changed. It is zero until the first change
	// after startup, unless restored by [WithHistory].
	Changed time.Time
}

// Partition is one partition's state.
type Partition struct {
	Number int
	// Name is the configured name, else the panel's label, else
	// "Partition N".
	Name string
	// Named reports whether Name came from configuration or a label that
	// isn't the factory default.
	Named bool
	// Present reports whether the panel has reported this partition.
	Present         bool
	Ready           bool
	ReadyToForceArm bool
	Armed           bool
	// ArmMode is meaningful only when Armed.
	ArmMode    protocol.ArmMode
	Alarm      bool
	ExitDelay  bool
	EntryDelay bool
	TroubleLED bool
	Lockout    bool
	// LastUser is the user who last armed or disarmed the partition with a
	// code, or 0.
	LastUser     int
	LastUserName string
	// Changed is when Armed last changed. It is zero until the first change
	// after startup, unless restored by [WithHistory].
	Changed time.Time
}

// Keypad is the virtual keypad's state. The IT-100 reports it only after
// VirtualKeypadControl turns it on.
type Keypad struct {
	// LCD holds the two 16-character display lines.
	LCD [2]string
	// LEDs holds the state of each LED; use LED to index it.
	LEDs                     [9]protocol.LEDState
	Cursor                   protocol.CursorType
	CursorLine, CursorColumn int
}

// LED returns the state of LED l.
func (k Keypad) LED(l protocol.LED) protocol.LEDState {
	if l < protocol.LEDReady || l > protocol.LEDAC {
		return protocol.LEDOff
	}
	return k.LEDs[l-1]
}

// Troubles holds system-wide trouble conditions.
type Troubles struct {
	PanelBattery   bool
	PanelAC        bool
	Bell           bool
	TLMLine1       bool
	TLMLine2       bool
	FTC            bool
	BufferNearFull bool
	SystemTamper   bool
	HomeAutomation bool
	Fire           bool
	// Keybus is a fault on the bus between the IT-100 and the panel.
	Keybus bool
	// WirelessKeysLowBattery lists wireless keys (1-16) with low batteries.
	WirelessKeysLowBattery []int
	// HandheldKeypadsLowBattery lists handheld keypads (1-4) with low
	// batteries.
	HandheldKeypadsLowBattery []int
}

// Any reports whether any trouble is present. Zone low batteries are on the
// zones, not here.
func (t Troubles) Any() bool {
	return t.PanelBattery || t.PanelAC || t.Bell || t.TLMLine1 || t.TLMLine2 ||
		t.FTC || t.BufferNearFull || t.SystemTamper || t.HomeAutomation || t.Fire || t.Keybus ||
		len(t.WirelessKeysLowBattery) > 0 || len(t.HandheldKeypadsLowBattery) > 0
}

func (t Troubles) equal(u Troubles) bool {
	return t.PanelBattery == u.PanelBattery && t.PanelAC == u.PanelAC &&
		t.Bell == u.Bell && t.TLMLine1 == u.TLMLine1 && t.TLMLine2 == u.TLMLine2 &&
		t.FTC == u.FTC && t.BufferNearFull == u.BufferNearFull &&
		t.SystemTamper == u.SystemTamper && t.HomeAutomation == u.HomeAutomation &&
		t.Fire == u.Fire && t.Keybus == u.Keybus &&
		slices.Equal(t.WirelessKeysLowBattery, u.WirelessKeysLowBattery) &&
		slices.Equal(t.HandheldKeypadsLowBattery, u.HandheldKeypadsLowBattery)
}

// Thermostat is one thermostat's readings.
type Thermostat struct {
	Number int
	// Seen reports whether the panel has reported this thermostat.
	Seen                 bool
	Indoor, Outdoor      int
	CoolPoint, HeatPoint int
}

// Change describes one way the state changed. It is one of ZoneChange,
// PartitionChange, KeypadChange, TroublesChange or ThermostatChange.
type Change interface {
	isChange()
}

// ZoneChange reports that a zone changed.
type ZoneChange struct{ Old, New Zone }

// PartitionChange reports that a partition changed.
type PartitionChange struct{ Old, New Partition }

// KeypadChange reports that the virtual keypad changed.
type KeypadChange struct{ Old, New Keypad }

// TroublesChange reports that the system troubles changed.
type TroublesChange struct{ Old, New Troubles }

// ThermostatChange reports that a thermostat changed.
type ThermostatChange struct{ Old, New Thermostat }

func (ZoneChange) isChange()       {}
func (PartitionChange) isChange()  {}
func (KeypadChange) isChange()     {}
func (TroublesChange) isChange()   {}
func (ThermostatChange) isChange() {}
