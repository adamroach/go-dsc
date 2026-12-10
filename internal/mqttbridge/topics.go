package mqttbridge

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/adamroach/go-dsc/internal/view"
)

// Retained state topics, under the prefix:
//
//	status                    online / offline (the will message)
//	link                      connected / disconnected: dscd's link to the IT-100
//	zone/<n>/state            open / closed
//	zone/<n>                  the zone as JSON
//	partition/<n>/state       Home Assistant alarm state: disarmed, arming, pending,
//	                          triggered, armed_away, armed_home, armed_night
//	partition/<n>             the partition as JSON
//	troubles                  {"active": [...], "trouble_light": bool}
//	keypad                    the virtual keypad as JSON
//	thermostat/<n>            the thermostat as JSON
//
// Not retained:
//
//	activity                  each activity entry as JSON
//	command/result            {"topic", "ok", "error"} for each command received.
//	                          ok means the IT-100 acknowledged it; the panel's
//	                          answer (an invalid code, a failure to arm)
//	                          follows as activity and state.
//
// Commands, when enabled:
//
//	partition/<n>/set         ARM_AWAY, ARM_HOME, ARM_NIGHT, DISARM, or
//	                          {"action": "DISARM", "code": "1234"}
//	keypad/set                keys, or {"keys": "*4", "hold": false}

// haState maps a partition status to a Home Assistant alarm panel state.
var haState = map[string]string{
	"alarm":                 "triggered",
	"entry_delay":           "pending",
	"exit_delay":            "arming",
	"armed_away":            "armed_away",
	"armed_stay":            "armed_home",
	"armed_zero_entry_away": "armed_night",
	"armed_zero_entry_stay": "armed_night",
	"ready":                 "disarmed",
	"ready_to_force_arm":    "disarmed",
	"not_ready":             "disarmed",
}

// troubles is the troubles topic's payload.
type troubles struct {
	view.Troubles
	// TroubleLight is whether any partition's keypad trouble light is on;
	// the IT-100 doesn't report every kind of trouble.
	TroubleLight bool `json:"trouble_light"`
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // the model holds only strings, numbers, bools and times
	}
	return b
}

// topics returns every retained topic and its payload for state s:
// state topics, then (with discovery on) Home Assistant configs.
func (b *Bridge) topics(s view.State) map[string][]byte {
	p := b.cfg.TopicPrefix + "/"
	out := map[string][]byte{}
	link := "disconnected"
	if s.Link.Connected {
		link = "connected"
	}
	out[p+"link"] = []byte(link)
	for _, z := range s.Zones {
		if !z.Seen {
			continue
		}
		st := "closed"
		if z.Open {
			st = "open"
		}
		out[fmt.Sprintf("%szone/%d/state", p, z.Number)] = []byte(st)
		out[fmt.Sprintf("%szone/%d", p, z.Number)] = mustJSON(z)
	}
	light := false
	for _, pt := range s.Partitions {
		out[fmt.Sprintf("%spartition/%d/state", p, pt.Number)] = []byte(haState[pt.Status])
		out[fmt.Sprintf("%spartition/%d", p, pt.Number)] = mustJSON(pt)
		light = light || pt.Trouble
	}
	out[p+"troubles"] = mustJSON(troubles{s.Troubles, light})
	out[p+"keypad"] = mustJSON(s.Keypad)
	for _, t := range s.Thermostats {
		out[fmt.Sprintf("%sthermostat/%d", p, t.Number)] = mustJSON(t)
	}
	if b.cfg.HomeAssistant.Discovery {
		b.discovery(s, out)
	}
	return out
}

// Home Assistant discovery.

// haZones returns the zones to expose to Home Assistant.
func (b *Bridge) haZones(s view.State) []view.Zone {
	var out []view.Zone
	for _, z := range s.Zones {
		if (b.cfg.HomeAssistant.Zones == "all" && z.Seen) || z.Named {
			out = append(out, z)
		}
	}
	return out
}

// zoneClass guesses a zone's Home Assistant device class from its name,
// unless the configuration sets one.
func zoneClass(z view.Zone, classes map[int]string) string {
	if c := classes[z.Number]; c != "" {
		return c
	}
	n := " " + strings.ToLower(z.Name) + " "
	for _, g := range []struct{ words, class string }{
		// Life-safety sensors first: their names often include a place.
		{"smoke|fire|heat detector", "smoke"},
		{" co |carbon monoxide", "carbon_monoxide"},
		{"water|flood|leak|sump", "moisture"},
		{"gas", "gas"},
		{"freeze|temp", "cold"},
		{"garage door|overhead", "garage_door"},
		{"door|entry|entrance", "door"},
		{"window", "window"},
		{"motion|pir|occupancy", "motion"},
		{"glass|shock|vibration", "vibration"},
		{"tamper", "tamper"},
	} {
		for w := range strings.SplitSeq(g.words, "|") {
			if strings.Contains(n, w) {
				return g.class
			}
		}
	}
	return "opening"
}

func (b *Bridge) discovery(s view.State, out map[string][]byte) {
	ha := b.cfg.HomeAssistant
	p := b.cfg.TopicPrefix + "/"
	device := map[string]any{
		"identifiers":  []string{"dscd_" + ha.NodeID},
		"name":         ha.DeviceName,
		"manufacturer": "DSC",
		"model":        "PowerSeries (IT-100)",
	}
	if s.Firmware != "" {
		device["sw_version"] = "IT-100 " + s.Firmware
	}
	origin := map[string]any{"name": "dscd", "support_url": "https://github.com/adamroach/go-dsc"}
	dscdUp := map[string]any{"topic": p + "status", "payload_available": "online", "payload_not_available": "offline"}
	panelUp := map[string]any{"topic": p + "link", "payload_available": "connected", "payload_not_available": "disconnected"}
	add := func(component, object string, cfg map[string]any, availability ...map[string]any) {
		cfg["unique_id"] = ha.NodeID + "_" + object
		cfg["device"] = device
		cfg["origin"] = origin
		cfg["availability"] = availability
		cfg["availability_mode"] = "all"
		out[fmt.Sprintf("%s/%s/%s/%s/config", ha.Prefix, component, ha.NodeID, object)] = mustJSON(cfg)
	}

	for _, z := range b.haZones(s) {
		add("binary_sensor", fmt.Sprintf("zone_%d", z.Number), map[string]any{
			"name":                  z.Name,
			"device_class":          zoneClass(z, ha.ZoneClasses),
			"state_topic":           fmt.Sprintf("%szone/%d/state", p, z.Number),
			"payload_on":            "open",
			"payload_off":           "closed",
			"json_attributes_topic": fmt.Sprintf("%szone/%d", p, z.Number),
		}, dscdUp, panelUp)
	}
	for _, pt := range s.Partitions {
		cfg := map[string]any{
			"name":                  pt.Name,
			"state_topic":           fmt.Sprintf("%spartition/%d/state", p, pt.Number),
			"json_attributes_topic": fmt.Sprintf("%spartition/%d", p, pt.Number),
			"supported_features":    []string{},
		}
		if b.cfg.Commands {
			// Home Assistant asks for a code to disarm and passes it on;
			// the panel checks it.
			cfg["command_topic"] = fmt.Sprintf("%spartition/%d/set", p, pt.Number)
			cfg["command_template"] = `{"action": "{{ action }}", "code": "{{ code }}"}`
			cfg["code"] = "REMOTE_CODE"
			cfg["code_arm_required"] = false
			cfg["code_disarm_required"] = true
			cfg["supported_features"] = []string{"arm_home", "arm_away", "arm_night"}
		}
		add("alarm_control_panel", fmt.Sprintf("partition_%d", pt.Number), cfg, dscdUp, panelUp)
	}
	add("binary_sensor", "trouble", map[string]any{
		"name":                  "Trouble",
		"device_class":          "problem",
		"entity_category":       "diagnostic",
		"state_topic":           p + "troubles",
		"value_template":        "{{ 'ON' if value_json.active or value_json.trouble_light else 'OFF' }}",
		"json_attributes_topic": p + "troubles",
	}, dscdUp, panelUp)
	add("binary_sensor", "link", map[string]any{
		"name":            "IT-100 link",
		"device_class":    "connectivity",
		"entity_category": "diagnostic",
		"state_topic":     p + "link",
		"payload_on":      "connected",
		"payload_off":     "disconnected",
	}, dscdUp)
	add("sensor", "keypad_display", map[string]any{
		"name":            "Keypad display",
		"icon":            "mdi:dialpad",
		"entity_category": "diagnostic",
		"state_topic":     p + "keypad",
		"value_template":  "{{ value_json.lcd | map('trim') | join(' / ') }}",
	}, dscdUp, panelUp)
}

// isDiscoveryTopic reports whether t is one of this bridge's discovery
// config topics.
func (b *Bridge) isDiscoveryTopic(t string) bool {
	ha := b.cfg.HomeAssistant
	parts := strings.Split(t, "/")
	pre := strings.Split(ha.Prefix, "/")
	return len(parts) == len(pre)+4 && slices.Equal(parts[:len(pre)], pre) &&
		parts[len(pre)+1] == ha.NodeID && parts[len(parts)-1] == "config"
}
