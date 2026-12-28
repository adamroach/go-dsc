package protocol

import (
	"fmt"
	"io"
	"iter"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Code is a 3-digit IT-100 command code.
type Code uint16

// String returns the Go name of the code's message type, such as "ZoneOpen",
// or "Code(123)" for an unknown code.
func (c Code) String() string {
	if name, ok := codeNames[c]; ok {
		return name
	}
	return "Code(" + strconv.Itoa(int(c)) + ")"
}

// Title returns the name the IT-100 documentation uses, such as "Zone Open",
// or "" for an unknown code.
func (c Code) Title() string { return codeTitles[c] }

// Known reports whether the package has a message type for c.
func (c Code) Known() bool {
	_, ok := codeNames[c]
	return ok
}

// FromPanel reports whether messages with code c come from the IT-100
// (codes 500 and above) rather than going to it.
func (c Code) FromPanel() bool { return c >= 500 }

// KnownCodes returns every code the package has a message type for, in
// ascending order.
func KnownCodes() iter.Seq[Code] { return slices.Values(knownCodes) }

// ParseCode returns the code named by s. It accepts the 3-digit number
// ("609"), the Go name ("ZoneOpen") or snake case ("zone_open"); names are
// case-insensitive.
func ParseCode(s string) (Code, error) {
	if n, ok := parseDigits(s); ok && n <= 999 {
		return Code(n), nil
	}
	want := strings.ToLower(strings.ReplaceAll(s, "_", ""))
	for c, name := range codeNames {
		if strings.ToLower(name) == want {
			return c, nil
		}
	}
	return 0, fmt.Errorf("protocol: unknown command %q", s)
}

// PanicType is the kind of alarm TriggerPanicAlarm raises.
type PanicType int

// Panic alarm types.
const (
	PanicFire      PanicType = 1 // [F] key
	PanicAmbulance PanicType = 2 // [A] key
	PanicPolice    PanicType = 3 // [P] key
)

func (p PanicType) String() string {
	switch p {
	case PanicFire:
		return "fire"
	case PanicAmbulance:
		return "ambulance"
	case PanicPolice:
		return "police"
	}
	return "PanicType(" + strconv.Itoa(int(p)) + ")"
}

// BaudRate is an IT-100 serial speed setting.
type BaudRate int

// Serial speeds the IT-100 supports.
const (
	Baud9600   BaudRate = 0
	Baud19200  BaudRate = 1
	Baud38400  BaudRate = 2
	Baud57600  BaudRate = 3
	Baud115200 BaudRate = 4
)

var baudBits = []int{9600, 19200, 38400, 57600, 115200}

// BitsPerSecond returns the speed in bits per second, or 0 for an unknown
// setting.
func (b BaudRate) BitsPerSecond() int {
	if b < 0 || int(b) >= len(baudBits) {
		return 0
	}
	return baudBits[b]
}

// BaudRateOf returns the setting for a speed in bits per second.
func BaudRateOf(bps int) (BaudRate, error) {
	if i := slices.Index(baudBits, bps); i >= 0 {
		return BaudRate(i), nil
	}
	return 0, fmt.Errorf("protocol: unsupported baud rate %d (want one of %v)", bps, baudBits)
}

func (b BaudRate) String() string {
	if bps := b.BitsPerSecond(); bps != 0 {
		return strconv.Itoa(bps)
	}
	return "BaudRate(" + strconv.Itoa(int(b)) + ")"
}

// ArmMode is how a partition armed, as reported by PartitionArmed.
type ArmMode int

// Arming modes.
const (
	ArmedAway          ArmMode = 0
	ArmedStay          ArmMode = 1
	ArmedZeroEntryAway ArmMode = 2
	ArmedZeroEntryStay ArmMode = 3
)

func (m ArmMode) String() string {
	switch m {
	case ArmedAway:
		return "away"
	case ArmedStay:
		return "stay"
	case ArmedZeroEntryAway:
		return "zero-entry-away"
	case ArmedZeroEntryStay:
		return "zero-entry-stay"
	}
	return "ArmMode(" + strconv.Itoa(int(m)) + ")"
}

// LED is one of the virtual keypad's status lights.
type LED int

// Keypad LEDs.
const (
	LEDReady     LED = 1
	LEDArmed     LED = 2
	LEDMemory    LED = 3
	LEDBypass    LED = 4
	LEDTrouble   LED = 5
	LEDProgram   LED = 6
	LEDFire      LED = 7
	LEDBacklight LED = 8
	LEDAC        LED = 9
)

var ledNames = [...]string{"", "ready", "armed", "memory", "bypass", "trouble", "program", "fire", "backlight", "ac"}

func (l LED) String() string {
	if l >= LEDReady && l <= LEDAC {
		return ledNames[l]
	}
	return "LED(" + strconv.Itoa(int(l)) + ")"
}

// LEDState is whether a keypad LED is off, on or flashing.
type LEDState int

// LED states.
const (
	LEDOff      LEDState = 0
	LEDOn       LEDState = 1
	LEDFlashing LEDState = 2
)

func (s LEDState) String() string {
	switch s {
	case LEDOff:
		return "off"
	case LEDOn:
		return "on"
	case LEDFlashing:
		return "flashing"
	}
	return "LEDState(" + strconv.Itoa(int(s)) + ")"
}

// CursorType is the shape of the virtual keypad's LCD cursor.
type CursorType int

// Cursor types.
const (
	CursorOff       CursorType = 0
	CursorUnderline CursorType = 1
	CursorBlock     CursorType = 2
)

func (c CursorType) String() string {
	switch c {
	case CursorOff:
		return "off"
	case CursorUnderline:
		return "underline"
	case CursorBlock:
		return "block"
	}
	return "CursorType(" + strconv.Itoa(int(c)) + ")"
}

// PanelTime is a panel clock reading: minute resolution, years 2000-2099, no
// time zone. The panel keeps local time.
type PanelTime struct {
	Year, Month, Day int
	Hour, Minute     int
}

// PanelTimeOf returns t's wall-clock time as a PanelTime. Convert t to the
// panel's time zone first, usually with t.Local().
func PanelTimeOf(t time.Time) PanelTime {
	return PanelTime{
		Year: t.Year(), Month: int(t.Month()), Day: t.Day(),
		Hour: t.Hour(), Minute: t.Minute(),
	}
}

// Time returns p as a time.Time in loc.
func (p PanelTime) Time(loc *time.Location) time.Time {
	return time.Date(p.Year, time.Month(p.Month), p.Day, p.Hour, p.Minute, 0, 0, loc)
}

func (p PanelTime) String() string {
	return fmt.Sprintf("%04d-%02d-%02d %02d:%02d", p.Year, p.Month, p.Day, p.Hour, p.Minute)
}

// SystemErrorCode is the reason in a SystemError (502).
type SystemErrorCode int

// System error codes, from appendix B of the IT-100 Developer's Guide.
const (
	ErrorKeybusBusy           SystemErrorCode = 17 // installer mode
	ErrorPartitionOutOfRange  SystemErrorCode = 21
	ErrorPartitionNotArmed    SystemErrorCode = 23
	ErrorPartitionNotReady    SystemErrorCode = 24
	ErrorCodeNotRequired      SystemErrorCode = 26
	ErrorVirtualKeypadOff     SystemErrorCode = 28
	ErrorInvalidParameter     SystemErrorCode = 29
	ErrorKeypadBlanked        SystemErrorCode = 30
	ErrorInThermostatMenu     SystemErrorCode = 31
	ErrorNotInThermostatMenu  SystemErrorCode = 32
	ErrorNoThermostatResponse SystemErrorCode = 33
)

var systemErrorText = map[SystemErrorCode]string{
	ErrorKeybusBusy:           "keybus busy (installer mode)",
	ErrorPartitionOutOfRange:  "partition out of range",
	ErrorPartitionNotArmed:    "partition not armed",
	ErrorPartitionNotReady:    "partition not ready to arm",
	ErrorCodeNotRequired:      "user code not required",
	ErrorVirtualKeypadOff:     "virtual keypad disabled",
	ErrorInvalidParameter:     "invalid parameter",
	ErrorKeypadBlanked:        "keypad does not come out of blank mode",
	ErrorInThermostatMenu:     "already in thermostat menu",
	ErrorNotInThermostatMenu:  "not in thermostat menu",
	ErrorNoThermostatResponse: "no response from thermostat or Escort module",
}

func (e SystemErrorCode) String() string {
	if s, ok := systemErrorText[e]; ok {
		return fmt.Sprintf("%03d (%s)", int(e), s)
	}
	return fmt.Sprintf("%03d", int(e))
}

// AccessCode is a panel access code. It is a secret, so everything that
// formats or marshals it writes "<redacted>": fmt (with any verb), log/slog
// and encoding/json. Convert it to a string to get the digits.
type AccessCode string

const redactedCode = "<redacted>"

// String returns "<redacted>", or "" if there is no code.
func (c AccessCode) String() string {
	if c == "" {
		return ""
	}
	return redactedCode
}

// Format writes the redacted code for every verb.
func (c AccessCode) Format(f fmt.State, verb rune) {
	if verb == 'q' || verb == 'v' && f.Flag('#') {
		fmt.Fprintf(f, "%q", c.String())
		return
	}
	io.WriteString(f, c.String())
}

// LogValue returns the redacted code for log/slog.
func (c AccessCode) LogValue() slog.Value { return slog.StringValue(c.String()) }

// MarshalText returns the redacted code, so a code doesn't survive a round
// trip through JSON.
func (c AccessCode) MarshalText() ([]byte, error) { return []byte(c.String()), nil }
