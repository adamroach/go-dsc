// Package view presents the panel to dscd's clients (the HTTP and gRPC
// APIs): a stable model of its state, an activity history, a stream of
// updates, and validated commands. Both APIs use one Service, so they
// show the same data and enforce the same rules.
package view

import (
	"strconv"
	"strings"
	"time"

	"github.com/adamroach/go-dsc/internal/eventbus"
	"github.com/adamroach/go-dsc/panel"
	"github.com/adamroach/go-dsc/protocol"
)

// State is everything a client shows.
type State struct {
	Time time.Time `json:"time"`
	Link Link      `json:"link"`
	// Zones holds all 64 zones, in order.
	Zones []Zone `json:"zones"`
	// Partitions holds the partitions the panel has reported.
	Partitions  []Partition  `json:"partitions"`
	Keypad      Keypad       `json:"keypad"`
	Troubles    Troubles     `json:"troubles"`
	Thermostats []Thermostat `json:"thermostats"`
	Firmware    string       `json:"firmware,omitempty"`
}

// Link is the state of the connection to the IT-100.
type Link struct {
	Connected bool `json:"connected"`
	// Since is when the link last went up or down; zero if it hasn't
	// changed since dscd started.
	Since time.Time `json:"since,omitzero"`
	Error string    `json:"error,omitempty"`
}

// Zone is one zone.
type Zone struct {
	Number     int       `json:"number"`
	Name       string    `json:"name"`
	Named      bool      `json:"named"`
	Seen       bool      `json:"seen"`
	Open       bool      `json:"open"`
	Alarm      bool      `json:"alarm"`
	Tamper     bool      `json:"tamper"`
	Fault      bool      `json:"fault"`
	LowBattery bool      `json:"low_battery"`
	Changed    time.Time `json:"changed,omitzero"`
}

// Partition is one partition.
type Partition struct {
	Number int    `json:"number"`
	Name   string `json:"name"`
	Named  bool   `json:"named"`
	// Status summarizes the flags below, most important first: alarm,
	// entry_delay, exit_delay, armed_away, armed_stay,
	// armed_zero_entry_away, armed_zero_entry_stay, ready,
	// ready_to_force_arm or not_ready.
	Status          string    `json:"status"`
	Ready           bool      `json:"ready"`
	ReadyToForceArm bool      `json:"ready_to_force_arm"`
	Armed           bool      `json:"armed"`
	ArmMode         string    `json:"arm_mode,omitempty"`
	Alarm           bool      `json:"alarm"`
	ExitDelay       bool      `json:"exit_delay"`
	EntryDelay      bool      `json:"entry_delay"`
	Trouble         bool      `json:"trouble"`
	Lockout         bool      `json:"lockout"`
	LastUser        int       `json:"last_user,omitempty"`
	LastUserName    string    `json:"last_user_name,omitempty"`
	Changed         time.Time `json:"changed,omitzero"`
}

// Keypad is the virtual keypad: LCD, LEDs and cursor.
type Keypad struct {
	LCD [2]string `json:"lcd"`
	// LEDs maps each LED (ready, armed, memory, bypass, trouble, program,
	// fire, backlight, ac) to off, on or flashing.
	LEDs   map[string]string `json:"leds"`
	Cursor Cursor            `json:"cursor"`
}

// Cursor is the LCD cursor.
type Cursor struct {
	Type   string `json:"type"` // off, underline or block
	Line   int    `json:"line"`
	Column int    `json:"column"`
}

// Troubles lists the system troubles present.
type Troubles struct {
	Active []Trouble `json:"active"`
}

// Trouble is one system trouble.
type Trouble struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

// Thermostat is one thermostat's readings, in the panel's units.
type Thermostat struct {
	Number    int `json:"number"`
	Indoor    int `json:"indoor"`
	Outdoor   int `json:"outdoor"`
	CoolPoint int `json:"cool_point"`
	HeatPoint int `json:"heat_point"`
}

// Activity is one entry in the activity feed: something that happened,
// for people to read. Protocol chatter and status reports are left out.
type Activity struct {
	Time          time.Time         `json:"time"`
	Event         string            `json:"event"` // e.g. zone_open, link_down
	Code          int               `json:"code,omitempty"`
	Title         string            `json:"title"`
	Severity      eventbus.Severity `json:"severity"`
	Zone          int               `json:"zone,omitempty"`
	ZoneName      string            `json:"zone_name,omitempty"`
	Partition     int               `json:"partition,omitempty"`
	PartitionName string            `json:"partition_name,omitempty"`
	User          int               `json:"user,omitempty"`
	UserName      string            `json:"user_name,omitempty"`
	// Fields holds the message's fields, with secrets redacted.
	Fields map[string]any `json:"fields,omitempty"`
}

// NewState converts a panel snapshot.
func NewState(s panel.State, link Link, now time.Time) State {
	out := State{
		Time:        now,
		Link:        link,
		Zones:       make([]Zone, 0, len(s.Zones)),
		Partitions:  []Partition{},
		Keypad:      NewKeypad(s.Keypad),
		Troubles:    NewTroubles(s.Troubles),
		Thermostats: []Thermostat{},
		Firmware:    s.FirmwareVersion,
	}
	for _, z := range s.Zones {
		out.Zones = append(out.Zones, NewZone(z))
	}
	for _, p := range s.Partitions {
		if p.Present {
			out.Partitions = append(out.Partitions, NewPartition(p))
		}
	}
	for _, t := range s.Thermostats {
		if t.Seen {
			out.Thermostats = append(out.Thermostats, NewThermostat(t))
		}
	}
	return out
}

// NewZone converts a zone.
func NewZone(z panel.Zone) Zone {
	return Zone{
		Number: z.Number, Name: z.Name, Named: z.Named, Seen: z.Seen,
		Open: z.Open, Alarm: z.Alarm, Tamper: z.Tamper, Fault: z.Fault,
		LowBattery: z.LowBattery, Changed: z.Changed,
	}
}

// NewPartition converts a partition and summarizes its Status.
func NewPartition(p panel.Partition) Partition {
	out := Partition{
		Number: p.Number, Name: p.Name, Named: p.Named,
		Ready: p.Ready, ReadyToForceArm: p.ReadyToForceArm, Armed: p.Armed,
		Alarm: p.Alarm, ExitDelay: p.ExitDelay, EntryDelay: p.EntryDelay,
		Trouble: p.TroubleLED, Lockout: p.Lockout,
		LastUser: p.LastUser, LastUserName: p.LastUserName, Changed: p.Changed,
	}
	if p.Armed {
		out.ArmMode = strings.ReplaceAll(p.ArmMode.String(), "-", "_")
	}
	switch {
	case p.Alarm:
		out.Status = "alarm"
	case p.EntryDelay:
		out.Status = "entry_delay"
	case p.ExitDelay:
		out.Status = "exit_delay"
	case p.Armed:
		out.Status = "armed_" + out.ArmMode
	case p.Ready:
		out.Status = "ready"
	case p.ReadyToForceArm:
		out.Status = "ready_to_force_arm"
	default:
		out.Status = "not_ready"
	}
	return out
}

// NewKeypad converts the virtual keypad.
func NewKeypad(k panel.Keypad) Keypad {
	out := Keypad{
		LCD:    k.LCD,
		LEDs:   map[string]string{},
		Cursor: Cursor{Type: k.Cursor.String(), Line: k.CursorLine, Column: k.CursorColumn},
	}
	for l := protocol.LEDReady; l <= protocol.LEDAC; l++ {
		out.LEDs[l.String()] = k.LED(l).String()
	}
	return out
}

// NewTroubles lists the troubles present.
func NewTroubles(t panel.Troubles) Troubles {
	out := Troubles{Active: []Trouble{}}
	add := func(on bool, id, title string) {
		if on {
			out.Active = append(out.Active, Trouble{id, title})
		}
	}
	add(t.Keybus, "keybus", "Keybus fault: the IT-100 can't reach the panel")
	add(t.Fire, "fire", "Fire trouble")
	add(t.PanelAC, "ac", "AC power failure")
	add(t.PanelBattery, "battery", "Panel battery low")
	add(t.Bell, "bell", "Bell or siren trouble")
	add(t.TLMLine1, "tlm1", "Telephone line 1 trouble")
	add(t.TLMLine2, "tlm2", "Telephone line 2 trouble")
	add(t.FTC, "ftc", "Failure to communicate with the monitoring station")
	add(t.SystemTamper, "tamper", "System tamper")
	add(t.BufferNearFull, "buffer", "Event buffer nearly full")
	add(t.HomeAutomation, "home_automation", "Home automation trouble")
	for _, k := range t.WirelessKeysLowBattery {
		add(true, "wireless_key_battery_"+strconv.Itoa(k), "Wireless key "+strconv.Itoa(k)+" battery low")
	}
	for _, k := range t.HandheldKeypadsLowBattery {
		add(true, "keypad_battery_"+strconv.Itoa(k), "Handheld keypad "+strconv.Itoa(k)+" battery low")
	}
	return out
}

// NewThermostat converts a thermostat.
func NewThermostat(t panel.Thermostat) Thermostat {
	return Thermostat{Number: t.Number, Indoor: t.Indoor, Outdoor: t.Outdoor, CoolPoint: t.CoolPoint, HeatPoint: t.HeatPoint}
}

// NewLink converts a link event that happened at t.
func NewLink(l *eventbus.Link, t time.Time) Link {
	return Link{Connected: l.Up, Since: t, Error: l.Error}
}

// NewActivity returns the feed entry for e, or false if e isn't for
// people.
func NewActivity(e eventbus.Event) (Activity, bool) {
	if e.Message == nil && e.Link == nil && e.LeftOpen == nil {
		return Activity{}, false // a state change only, such as a rename
	}
	sev := e.Severity()
	if sev == eventbus.SeverityDebug {
		return Activity{}, false
	}
	a := Activity{
		Time: e.Time, Event: e.Name(), Severity: sev,
		Zone: e.Zone, ZoneName: e.ZoneName,
		Partition: e.Partition, PartitionName: e.PartitionName,
		User: e.User, UserName: e.UserName,
	}
	if e.Link != nil {
		a.Title = "IT-100 connected"
		if !e.Link.Up {
			a.Title = "IT-100 disconnected"
			if e.Link.Error != "" {
				a.Fields = map[string]any{"Error": e.Link.Error}
			}
		}
		return a, true
	}
	a.Code = int(e.Code())
	a.Title = e.Title()
	if f := e.Fields(); len(f) > 0 {
		a.Fields = f
	}
	return a, true
}
