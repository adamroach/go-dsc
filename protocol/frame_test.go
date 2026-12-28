package protocol

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// Golden frames. Those marked "manual" are worked examples from the IT-100
// Developer's Guide (docs/it-100-user-manual-en.pdf); those marked "panel"
// were captured from a real IT-100; the rest have hand-computed checksums.
var golden = []struct {
	frame string
	msg   Message
}{
	{"00090", Poll{}}, // manual
	{"50000025", CommandAcknowledge{Command: CodePoll}},                                          // manual
	{"0581CE", VirtualKeypadControl{Enable: true}},                                               // manual
	{"070*C1", KeyPressed{Key: '*'}},                                                             // manual
	{"070^F5", KeyPressed{Key: '^'}},                                                             // manual
	{"0701C8", KeyPressed{Key: '1'}},                                                             // manual
	{"070#BA", KeyPressed{Key: '#'}},                                                             // manual
	{"02012F5", CommandOutputControl{Partition: 1, Output: 2}},                                   // manual
	{"6501CC", PartitionReady{Partition: 1}},                                                     // manual
	{"6543D2", PartitionInAlarm{Partition: 3}},                                                   // manual
	{"0311C5", PartitionArmStay{Partition: 1}},                                                   // manual
	{"90014FE", CodeRequired{Partition: 1, Length: 4}},                                           // manual
	{"200112348D", CodeSend{Partition: 1, AccessCode: "1234"}},                                   // manual
	{"0951CF", GetTemperatureSetPoint{Thermostat: 1}},                                            // manual
	{"0971D1", SaveTemperatureSetting{Thermostat: 1}},                                            // manual
	{"0961C=025E7", TemperatureChange{Thermostat: 1, SetPoint: 'C', Mode: '=', Temperature: 25}}, // manual
	{"0961H=015EB", TemperatureChange{Thermostat: 1, SetPoint: 'H', Mode: '=', Temperature: 15}}, // manual; the manual prints a lowercase h, but its checksum is for H
	{"908010102C5", SoftwareVersion{Version: "010102"}},                                          // panel
	{"897A8", KeybusFaultRestore{}},                                                              // panel
	{"60900130", ZoneOpen{Zone: 1}},
	{"65211FF", PartitionArmed{Partition: 1, Mode: ArmedStay}},
	{"0401123400EF", PartitionDisarm{Partition: 1, AccessCode: "123400"}},
	{"90100002Hi3D", LCDUpdate{Line: 0, Column: 0, Text: "Hi"}},
	{"561113364", IndoorTemperatureBroadcast{Thermostat: 1, Temperature: -5}},
	{"010152412102689", SetTimeAndDate{Time: PanelTime{Year: 2026, Month: 12, Day: 10, Hour: 15, Minute: 24}}},
	{"560152412102693", RingDetected{Time: PanelTime{Year: 2026, Month: 12, Day: 10, Hour: 15, Minute: 24}}},
	{"999xyz16", Raw{Command: 999, Data: "xyz"}},
}

func TestGolden(t *testing.T) {
	for _, tc := range golden {
		t.Run(tc.frame, func(t *testing.T) {
			got, err := Decode([]byte(tc.frame + "\r\n"))
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			if got != tc.msg {
				t.Errorf("Decode = %v, want %v", got, tc.msg)
			}
			enc, err := Encode(tc.msg)
			if err != nil {
				t.Fatalf("Encode: %v", err)
			}
			if string(enc) != tc.frame+"\r\n" {
				t.Errorf("Encode = %q, want %q", enc, tc.frame+"\r\n")
			}
		})
	}
}

func TestDecodeVariants(t *testing.T) {
	for _, in := range []string{
		"60900130",               // no line ending
		"60900130\n",             // bare LF
		"60900130\r\n",           // CRLF
		"12:34:56 60900130\r\n",  // time stamp prefix
		"6090013" + "0" + "\r\n", // sanity
	} {
		got, err := Decode([]byte(in))
		if err != nil || got != (ZoneOpen{Zone: 1}) {
			t.Errorf("Decode(%q) = %v, %v; want ZoneOpen{Zone:1}", in, got, err)
		}
	}
	// Lowercase checksums are accepted.
	if got, err := Decode([]byte("90100002Hi3d")); err != nil || got != (LCDUpdate{Text: "Hi"}) {
		t.Errorf("lowercase checksum: %v, %v", got, err)
	}
}

func TestDecodeErrors(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want error
	}{
		{"", ErrShortFrame},
		{"0009", ErrShortFrame},
		{"x0090", ErrBadCode},
		{"00091", ErrChecksum},
		{"000ZZ", ErrChecksum},
		{"609" + "01" + sum("60901"), ErrMalformed},           // zone too short
		{"609" + "0012" + sum("6090012"), ErrMalformed},       // trailing data
		{"609" + "0a1" + sum("6090a1"), ErrMalformed},         // not digits
		{"901" + "00005Hi" + sum("90100005Hi"), ErrMalformed}, // length runs past end
		{"609\r01" + "00", ErrMalformed},                      // embedded CR
	} {
		_, err := Decode([]byte(tc.in))
		if !errors.Is(err, tc.want) {
			t.Errorf("Decode(%q) error = %v, want %v", tc.in, err, tc.want)
		}
	}

	_, err := Decode([]byte("609" + "01" + sum("60901")))
	de, ok := errors.AsType[*DecodeError](err)
	if !ok || de.Code != CodeZoneOpen || de.Data != "01" {
		t.Errorf("DecodeError = %#v", err)
	}
}

func TestEncodeErrors(t *testing.T) {
	for _, m := range []Message{
		ZoneOpen{Zone: 1000},
		ZoneOpen{Zone: -1},
		IndoorTemperatureBroadcast{Temperature: -128},
		ThermostatSetPoints{Cool: 128},
		SoftwareVersion{Version: "12345"}, // fixed width 6
		LCDUpdate{Text: strings.Repeat("x", 100)},
		KeyPressed{Key: '\n'},
		CodeSend{Partition: 1, AccessCode: "12\r34"},
		SetTimeAndDate{Time: PanelTime{Year: 1999}},
		Raw{Command: 1000},
	} {
		if _, err := Encode(m); !errors.Is(err, ErrInvalidField) {
			t.Errorf("Encode(%v) error = %v, want ErrInvalidField", m, err)
		}
	}
}

func TestAppendFrameKeepsDstOnError(t *testing.T) {
	dst := []byte("prefix")
	out, err := AppendFrame(dst, ZoneOpen{Zone: 1000})
	if err == nil || string(out) != "prefix" {
		t.Errorf("AppendFrame = %q, %v", out, err)
	}
}

func TestSecretsRedacted(t *testing.T) {
	const code = "987654"
	for _, m := range []Message{
		PartitionDisarm{Partition: 1, AccessCode: code},
		PartitionArmWithCode{Partition: 1, AccessCode: code},
		CodeSend{Partition: 1, AccessCode: code},
		Raw{Command: 123, Data: code},
	} {
		var logs strings.Builder
		slog.New(slog.NewJSONHandler(&logs, nil)).Info("sent", "msg", m)
		slog.New(slog.NewTextHandler(&logs, nil)).Info("sent", "msg", m)
		js, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if _, raw := m.(Raw); raw {
			js = nil // a Raw's data has no known meaning
		}
		for name, s := range map[string]string{
			"String": fmt.Sprint(m),
			"%+v":    fmt.Sprintf("%+v", m),
			"JSON":   string(js),
			"slog":   logs.String(),
		} {
			if strings.Contains(s, code) {
				t.Errorf("%T %s leaks the access code: %s", m, name, s)
			}
		}
	}
}

func TestAccessCodeRedacted(t *testing.T) {
	const code = AccessCode("987654")
	m := PartitionDisarm{Partition: 1, AccessCode: code}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d"} {
		for _, v := range []any{code, &code2{code}, struct{ M PartitionDisarm }{m}, m} {
			s := fmt.Sprintf(verb, v)
			if strings.Contains(s, "987654") || strings.Contains(s, fmt.Sprintf("%x", "987654")) {
				t.Errorf("%s of %T leaks the access code: %s", verb, v, s)
			}
		}
	}
	if s := string(code); s != "987654" {
		t.Errorf("string(code) = %q", s)
	}
	if s := fmt.Sprintf("%#v", m); !strings.Contains(s, `AccessCode:"<redacted>"`) {
		t.Errorf("%%#v = %s", s)
	}
}

type code2 struct{ C AccessCode }

func TestKeysRedacted(t *testing.T) {
	// Digits pressed one at a time are an access code too.
	m := KeyPressed{Key: '7'}
	if got, want := m.String(), "KeyPressed{Key:<redacted>}"; got != want {
		t.Errorf("String = %s, want %s", got, want)
	}
	for _, a := range m.LogValue().Group() {
		if a.Key == "Key" && a.Value.String() != "<redacted>" {
			t.Errorf("LogValue shows the key: %v", a)
		}
	}
}

func TestCode(t *testing.T) {
	if got := CodeZoneOpen.String(); got != "ZoneOpen" {
		t.Errorf("String = %q", got)
	}
	if got := CodeZoneOpen.Title(); got != "Zone Open" {
		t.Errorf("Title = %q", got)
	}
	if got := Code(999).String(); got != "Code(999)" {
		t.Errorf("unknown String = %q", got)
	}
	if !CodeZoneOpen.FromPanel() || CodePoll.FromPanel() {
		t.Error("FromPanel wrong")
	}

	for _, s := range []string{"609", "ZoneOpen", "zoneopen", "zone_open", "ZONE_OPEN"} {
		if c, err := ParseCode(s); err != nil || c != CodeZoneOpen {
			t.Errorf("ParseCode(%q) = %v, %v", s, c, err)
		}
	}
	if _, err := ParseCode("no_such_thing"); err == nil {
		t.Error("ParseCode accepted an unknown name")
	}

	n := 0
	prev := Code(0)
	for c := range KnownCodes() {
		if n > 0 && c <= prev {
			t.Errorf("KnownCodes not ascending at %v", c)
		}
		if !c.Known() || c.Title() == "" {
			t.Errorf("%v: not known or no title", c)
		}
		prev = c
		n++
	}
	if n < 100 {
		t.Errorf("KnownCodes yielded %d codes, want 100+", n)
	}
}

func TestTypes(t *testing.T) {
	if r, err := BaudRateOf(115200); err != nil || r != Baud115200 || r.BitsPerSecond() != 115200 {
		t.Errorf("BaudRateOf(115200) = %v, %v", r, err)
	}
	if _, err := BaudRateOf(4800); err == nil {
		t.Error("BaudRateOf(4800) succeeded")
	}
	now := time.Date(2026, 12, 10, 15, 24, 59, 0, time.UTC)
	if got := PanelTimeOf(now).Time(time.UTC); !got.Equal(now.Truncate(time.Minute)) {
		t.Errorf("PanelTime round trip = %v", got)
	}
	for _, s := range []fmt.Stringer{ArmedStay, LEDTrouble, LEDFlashing, CursorBlock, PanicPolice, Baud9600} {
		if strings.Contains(s.String(), "(") {
			t.Errorf("%T %d has no name", s, s)
		}
	}
}

// sum returns the checksum of body as two hex digits.
func sum(body string) string {
	return fmt.Sprintf("%02X", Checksum([]byte(body)))
}

func FuzzDecode(f *testing.F) {
	for _, tc := range golden {
		f.Add([]byte(tc.frame))
	}
	f.Add([]byte("12:34:56 60900130\r\n"))
	f.Fuzz(func(t *testing.T, frame []byte) {
		m, err := Decode(frame)
		if err != nil {
			return
		}
		enc, err := Encode(m)
		if err != nil {
			t.Fatalf("Decode(%q) = %#v, which doesn't encode: %v", frame, m, err)
		}
		m2, err := Decode(enc)
		if err != nil {
			t.Fatalf("re-decoding %q: %v", enc, err)
		}
		if m2 != m {
			t.Fatalf("round trip changed %#v to %#v", m, m2)
		}
	})
}
