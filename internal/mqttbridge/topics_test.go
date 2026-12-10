package mqttbridge

import (
	"testing"

	"github.com/adamroach/go-dsc/internal/view"
)

func TestZoneClass(t *testing.T) {
	for name, want := range map[string]string{
		"Front Door":         "door",
		"Garage Door":        "garage_door",
		"Kitchen Window":     "window",
		"Upstairs Motion":    "motion",
		"Basement Smoke":     "smoke",
		"Hall CO Detector":   "carbon_monoxide",
		"Disco Room":         "opening",
		"Sump Pump":          "moisture",
		"Living Room Glass":  "vibration",
		"Zone 12":            "opening",
		"Main Entry":         "door",
		"Freezer Temp Alarm": "cold",
	} {
		if got := zoneClass(view.Zone{Number: 1, Name: name}, nil); got != want {
			t.Errorf("%q: %s, want %s", name, got, want)
		}
	}
	if got := zoneClass(view.Zone{Number: 2, Name: "Front Door"}, map[int]string{2: "lock"}); got != "lock" {
		t.Errorf("configured class: %s", got)
	}
}
