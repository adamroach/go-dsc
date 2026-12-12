package eventbus

import (
	"fmt"

	"github.com/adamroach/go-dsc/protocol"
)

// Severity ranks how much a message matters to a person watching the panel.
type Severity int

// Severities, from least to most important.
const (
	// SeverityDebug is protocol chatter: acknowledgements, keypad display
	// and LED updates, labels, periodic broadcasts.
	SeverityDebug Severity = iota
	// SeverityInfo is ordinary activity: zones opening, arming, disarming.
	SeverityInfo
	// SeverityTrouble is a fault or a rejected action that needs
	// attention but isn't an alarm.
	SeverityTrouble
	// SeverityAlarm is an alarm.
	SeverityAlarm
)

func (s Severity) String() string {
	switch s {
	case SeverityDebug:
		return "debug"
	case SeverityInfo:
		return "info"
	case SeverityTrouble:
		return "trouble"
	case SeverityAlarm:
		return "alarm"
	}
	return "unknown"
}

// MarshalText encodes s as its name.
func (s Severity) MarshalText() ([]byte, error) { return []byte(s.String()), nil }

// UnmarshalText decodes a name from String.
func (s *Severity) UnmarshalText(b []byte) error {
	for c := SeverityDebug; c <= SeverityAlarm; c++ {
		if c.String() == string(b) {
			*s = c
			return nil
		}
	}
	return fmt.Errorf("unknown severity %q", b)
}

var severities = map[protocol.Code]Severity{}

func init() {
	set := func(s Severity, codes ...protocol.Code) {
		for _, c := range codes {
			severities[c] = s
		}
	}
	set(SeverityAlarm,
		protocol.CodeZoneAlarm, protocol.CodeDuressAlarm, protocol.CodeFireKeyAlarm,
		protocol.CodeAuxiliaryKeyAlarm, protocol.CodePanicKeyAlarm,
		protocol.CodeAuxiliaryInputAlarm, protocol.CodePartitionInAlarm)
	set(SeverityTrouble,
		protocol.CodeCommandError, protocol.CodeSystemError,
		protocol.CodeZoneTamper, protocol.CodeZoneFault,
		protocol.CodeKeypadLockout, protocol.CodeInvalidAccessCode, protocol.CodeFailToArm,
		protocol.CodePanelBatteryTrouble, protocol.CodePanelACTrouble,
		protocol.CodeSystemBellTrouble, protocol.CodeTLMLine1Trouble, protocol.CodeTLMLine2Trouble,
		protocol.CodeFTCTrouble, protocol.CodeBufferNearFull, protocol.CodeDeviceLowBattery,
		protocol.CodeWirelessKeyLowBattery, protocol.CodeHandheldKeypadLowBattery,
		protocol.CodeSystemTamper, protocol.CodeHomeAutomationTrouble,
		protocol.CodeFireTroubleAlarm, protocol.CodeKeybusFault)
	set(SeverityDebug,
		protocol.CodeCommandAcknowledge, protocol.CodeTimeDateBroadcast,
		protocol.CodeIndoorTemperatureBroadcast, protocol.CodeOutdoorTemperatureBroadcast,
		protocol.CodeThermostatSetPoints, protocol.CodeBroadcastLabel, protocol.CodeBaudRateSet,
		protocol.CodeKeypadBlanking, protocol.CodeTroubleLEDOn, protocol.CodeTroubleLEDOff,
		protocol.CodeLCDUpdate, protocol.CodeLCDCursor, protocol.CodeLEDStatus,
		protocol.CodeBeepStatus, protocol.CodeToneStatus, protocol.CodeBuzzerStatus,
		protocol.CodeDoorChimeStatus, protocol.CodeSoftwareVersion)
}

// SeverityOf returns how much a message with code c matters. Codes not
// listed are SeverityInfo.
func SeverityOf(c protocol.Code) Severity {
	if s, ok := severities[c]; ok {
		return s
	}
	return SeverityInfo
}

// Severity returns the event's severity. Link events are SeverityTrouble
// when the link goes down and SeverityInfo when it comes up; zone_left_open
// is SeverityInfo; status-report
// restatements are SeverityDebug.
func (e Event) Severity() Severity {
	if e.LeftOpen != nil {
		return SeverityInfo
	}
	if e.Link != nil {
		if e.Link.Up {
			return SeverityInfo
		}
		return SeverityTrouble
	}
	if e.Report {
		return min(SeverityOf(e.Code()), SeverityDebug)
	}
	return SeverityOf(e.Code())
}
