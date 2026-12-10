package grpcapi

import (
	"fmt"
	"time"

	dscv1 "github.com/adamroach/go-dsc/api/dsc/v1"
	"github.com/adamroach/go-dsc/internal/eventbus"
	"github.com/adamroach/go-dsc/internal/view"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func ts(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}

func toState(s view.State) *dscv1.State {
	out := &dscv1.State{
		Time:     ts(s.Time),
		Link:     toLink(s.Link),
		Keypad:   toKeypad(s.Keypad),
		Troubles: toTroubles(s.Troubles),
		Firmware: s.Firmware,
	}
	for _, z := range s.Zones {
		out.Zones = append(out.Zones, toZone(z))
	}
	for _, p := range s.Partitions {
		out.Partitions = append(out.Partitions, toPartition(p))
	}
	for _, t := range s.Thermostats {
		out.Thermostats = append(out.Thermostats, toThermostat(t))
	}
	return out
}

func toLink(l view.Link) *dscv1.Link {
	return &dscv1.Link{Connected: l.Connected, Since: ts(l.Since), Error: l.Error}
}

func toZone(z view.Zone) *dscv1.Zone {
	return &dscv1.Zone{
		Number: int32(z.Number), Name: z.Name, Named: z.Named, Seen: z.Seen,
		Open: z.Open, Alarm: z.Alarm, Tamper: z.Tamper, Fault: z.Fault,
		LowBattery: z.LowBattery, Changed: ts(z.Changed),
	}
}

var partitionStatus = map[string]dscv1.PartitionStatus{
	"alarm":                 dscv1.PartitionStatus_PARTITION_STATUS_ALARM,
	"entry_delay":           dscv1.PartitionStatus_PARTITION_STATUS_ENTRY_DELAY,
	"exit_delay":            dscv1.PartitionStatus_PARTITION_STATUS_EXIT_DELAY,
	"armed_away":            dscv1.PartitionStatus_PARTITION_STATUS_ARMED_AWAY,
	"armed_stay":            dscv1.PartitionStatus_PARTITION_STATUS_ARMED_STAY,
	"armed_zero_entry_away": dscv1.PartitionStatus_PARTITION_STATUS_ARMED_ZERO_ENTRY_AWAY,
	"armed_zero_entry_stay": dscv1.PartitionStatus_PARTITION_STATUS_ARMED_ZERO_ENTRY_STAY,
	"ready":                 dscv1.PartitionStatus_PARTITION_STATUS_READY,
	"ready_to_force_arm":    dscv1.PartitionStatus_PARTITION_STATUS_READY_TO_FORCE_ARM,
	"not_ready":             dscv1.PartitionStatus_PARTITION_STATUS_NOT_READY,
}

func toPartition(p view.Partition) *dscv1.Partition {
	return &dscv1.Partition{
		Number: int32(p.Number), Name: p.Name, Named: p.Named,
		Status: partitionStatus[p.Status],
		Ready:  p.Ready, ReadyToForceArm: p.ReadyToForceArm, Armed: p.Armed,
		Alarm: p.Alarm, ExitDelay: p.ExitDelay, EntryDelay: p.EntryDelay,
		Trouble: p.Trouble, Lockout: p.Lockout,
		LastUser: int32(p.LastUser), LastUserName: p.LastUserName, Changed: ts(p.Changed),
	}
}

var ledStates = map[string]dscv1.LedState{
	"off":      dscv1.LedState_LED_STATE_OFF,
	"on":       dscv1.LedState_LED_STATE_ON,
	"flashing": dscv1.LedState_LED_STATE_FLASHING,
}

var cursorTypes = map[string]dscv1.CursorType{
	"off":       dscv1.CursorType_CURSOR_TYPE_OFF,
	"underline": dscv1.CursorType_CURSOR_TYPE_UNDERLINE,
	"block":     dscv1.CursorType_CURSOR_TYPE_BLOCK,
}

func toKeypad(k view.Keypad) *dscv1.Keypad {
	out := &dscv1.Keypad{
		Lcd:          k.LCD[:],
		Leds:         map[string]dscv1.LedState{},
		Cursor:       cursorTypes[k.Cursor.Type],
		CursorLine:   int32(k.Cursor.Line),
		CursorColumn: int32(k.Cursor.Column),
	}
	for name, st := range k.LEDs {
		out.Leds[name] = ledStates[st]
	}
	return out
}

func toTroubles(t view.Troubles) *dscv1.Troubles {
	out := &dscv1.Troubles{}
	for _, tr := range t.Active {
		out.Active = append(out.Active, &dscv1.Trouble{Id: tr.ID, Title: tr.Title})
	}
	return out
}

func toThermostat(t view.Thermostat) *dscv1.Thermostat {
	return &dscv1.Thermostat{
		Number: int32(t.Number), Indoor: int32(t.Indoor), Outdoor: int32(t.Outdoor),
		CoolPoint: int32(t.CoolPoint), HeatPoint: int32(t.HeatPoint),
	}
}

var severities = map[eventbus.Severity]dscv1.Severity{
	eventbus.SeverityInfo:    dscv1.Severity_SEVERITY_INFO,
	eventbus.SeverityTrouble: dscv1.Severity_SEVERITY_TROUBLE,
	eventbus.SeverityAlarm:   dscv1.Severity_SEVERITY_ALARM,
}

func toActivity(a view.Activity) *dscv1.Activity {
	out := &dscv1.Activity{
		Time: ts(a.Time), Event: a.Event, Code: int32(a.Code), Title: a.Title,
		Severity: severities[a.Severity],
		Zone:     int32(a.Zone), ZoneName: a.ZoneName,
		Partition: int32(a.Partition), PartitionName: a.PartitionName,
		User: int32(a.User), UserName: a.UserName,
	}
	if len(a.Fields) > 0 {
		out.Fields = map[string]string{}
		for k, v := range a.Fields {
			out.Fields[k] = fmt.Sprint(v)
		}
	}
	return out
}

// toEvent converts a view update, or returns nil for a heartbeat.
func toEvent(v any) *dscv1.WatchEventsResponse {
	r := &dscv1.WatchEventsResponse{}
	switch v := v.(type) {
	case view.State:
		r.Event = &dscv1.WatchEventsResponse_State{State: toState(v)}
	case view.Zone:
		r.Event = &dscv1.WatchEventsResponse_Zone{Zone: toZone(v)}
	case view.Partition:
		r.Event = &dscv1.WatchEventsResponse_Partition{Partition: toPartition(v)}
	case view.Keypad:
		r.Event = &dscv1.WatchEventsResponse_Keypad{Keypad: toKeypad(v)}
	case view.Troubles:
		r.Event = &dscv1.WatchEventsResponse_Troubles{Troubles: toTroubles(v)}
	case view.Thermostat:
		r.Event = &dscv1.WatchEventsResponse_Thermostat{Thermostat: toThermostat(v)}
	case view.Link:
		r.Event = &dscv1.WatchEventsResponse_Link{Link: toLink(v)}
	case view.Activity:
		r.Event = &dscv1.WatchEventsResponse_Activity{Activity: toActivity(v)}
	default:
		return nil
	}
	return r
}
