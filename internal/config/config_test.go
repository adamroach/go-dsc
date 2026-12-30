package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/adamroach/go-dsc/protocol"
	"github.com/spf13/pflag"
)

func write(t *testing.T, name, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestExampleConfig(t *testing.T) {
	code := write(t, "code", "1234\n")
	t.Setenv("DSC_PANEL_ACCESS_CODES_DEFAULT_FILE", code)

	c, err := Load("../../configs/dscd.example.yaml", nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.Serial.Baud != 115200 || !strings.HasPrefix(c.Serial.Device, "/dev/serial/by-id/") {
		t.Errorf("serial = %+v", c.Serial)
	}
	if c.Panel.TimeSync != time.Hour || !c.Panel.VirtualKeypad {
		t.Errorf("panel = %+v", c.Panel)
	}
	if c.Panel.AccessCodes.Default != "1234" {
		t.Errorf("access code from file = %q", c.Panel.AccessCodes.Default)
	}
	if c.Panel.Names.Zones[2] != "Back Door" || c.Panel.Names.Partitions[2] != "Garage" || c.Panel.Names.Users[40] != "Guest" {
		t.Errorf("names = %+v", c.Panel.Names)
	}
	if lo := c.Hooks.Exec[len(c.Hooks.Exec)-1]; !lo.LeftOpen() || lo.After != 5*time.Minute || lo.ZoneOK(11) {
		t.Errorf("left-open hook = %+v", lo)
	}
	if len(c.Hooks.Exec) != 2 || c.Hooks.Exec[0].Timeout != 30*time.Second || c.Hooks.Exec[0].Command[0] != "/usr/local/bin/notify-alarm" {
		t.Errorf("exec hooks = %+v", c.Hooks.Exec)
	}
	want := []protocol.Code{protocol.CodeZoneAlarm, protocol.CodeDuressAlarm, protocol.CodePartitionInAlarm}
	if got := c.Hooks.Exec[0].Codes(); len(got) != 3 || got[0] != want[0] || got[2] != want[2] {
		t.Errorf("codes = %v", got)
	}
	if w := c.Hooks.Webhooks[0]; w.Retries != 3 || w.Partitions[0] != 1 {
		t.Errorf("webhook = %+v", w)
	}
}

func TestDefaults(t *testing.T) {
	c, err := Load(write(t, "dscd.yaml", "serial: {device: /dev/ttyUSB0}\n"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.Serial.Baud != 115200 || c.Log.Level != "info" || c.Log.Format != "json" ||
		c.Panel.TimeSync != time.Hour || !c.Panel.VirtualKeypad || c.Hooks.MaxConcurrent != 4 {
		t.Errorf("defaults = %+v", c)
	}
}

func TestPrecedence(t *testing.T) {
	path := write(t, "dscd.yaml", `
serial: {device: /dev/from-file, baud: 9600}
log: {level: warn}
`)
	t.Setenv("DSC_SERIAL_BAUD", "57600")
	t.Setenv("DSC_LOG_LEVEL", "error")
	t.Setenv("DSC_PANEL_ACCESS_CODES_DEFAULT", "654321")

	flags := pflag.NewFlagSet("test", pflag.ContinueOnError)
	flags.String("device", "", "")
	flags.String("log-level", "", "")
	if err := flags.Parse([]string{"--log-level=debug"}); err != nil {
		t.Fatal(err)
	}

	c, err := Load(path, flags)
	if err != nil {
		t.Fatal(err)
	}
	if c.Serial.Device != "/dev/from-file" {
		t.Errorf("unset flag overrode the file: %q", c.Serial.Device)
	}
	if c.Serial.Baud != 57600 {
		t.Errorf("env didn't override the file: %d", c.Serial.Baud)
	}
	if c.Log.Level != "debug" {
		t.Errorf("flag didn't override env: %q", c.Log.Level)
	}
	if c.Panel.AccessCodes.Default != "654321" {
		t.Errorf("access code from env = %q", c.Panel.AccessCodes.Default)
	}
}

func TestValidate(t *testing.T) {
	_, err := Load(write(t, "dscd.yaml", `
serial: {device: /dev/x, baud: 4800}
tcp: {address: "host:1"}
panel:
  access_codes: {default: "12a4", partitions: {9: "1234"}}
  names: {zones: {65: Nope}}
log: {level: loud, format: xml}
hooks:
  exec:
    - {events: [no_such_event], command: []}
  webhooks:
    - {url: "ftp://x", zones: [0]}
`), nil)
	if err == nil {
		t.Fatal("invalid config accepted")
	}
	for _, want := range []string{
		"only one of serial.device and tcp.address",
		"serial.baud",
		"panel.access_codes.default must be 4 or 6 digits",
		"panel.access_codes.partitions: 9",
		"panel.names.zones: 65",
		"log.level",
		"log.format",
		"hooks.exec[0].command is empty",
		"hooks.exec[0].events",
		"hooks.webhooks[0].url",
		"hooks.webhooks[0].zones: 0",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error doesn't mention %q:\n%v", want, err)
		}
	}

	if _, err := Load(write(t, "dscd.yaml", "log: {level: info}\n"), nil); err == nil ||
		!strings.Contains(err.Error(), "set serial.device or tcp.address") {
		t.Errorf("missing device: %v", err)
	}
}

func TestMissingFile(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "nope.yaml"), nil); err == nil {
		t.Error("an explicit missing file was accepted")
	}
	// With no path and no file anywhere, env vars alone are enough.
	t.Chdir(t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("DSC_TCP_ADDRESS", "localhost:4000")
	c, err := Load("", nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.TCP.Address != "localhost:4000" {
		t.Errorf("tcp.address = %q", c.TCP.Address)
	}
}

func TestRedacted(t *testing.T) {
	c := Config{}
	c.Panel.AccessCodes.Default = "1234"
	c.Panel.AccessCodes.Partitions = map[int]protocol.AccessCode{2: "5678"}
	c.Hooks.Webhooks = []Webhook{{URL: "https://x", Headers: map[string]string{"Authorization": "Bearer s3cret"}}}

	r := c.Redacted()
	s := strings.Join([]string{string(r.Panel.AccessCodes.Default), string(r.Panel.AccessCodes.Partitions[2]), r.Hooks.Webhooks[0].Headers["Authorization"]}, " ")
	for _, secret := range []string{"1234", "5678", "s3cret"} {
		if strings.Contains(s, secret) {
			t.Errorf("Redacted leaks %q", secret)
		}
	}
	if c.Panel.AccessCodes.Default != "1234" || c.Hooks.Webhooks[0].Headers["Authorization"] != "Bearer s3cret" {
		t.Error("Redacted changed the original")
	}
}

func TestAccessCodesFor(t *testing.T) {
	a := AccessCodes{Default: "1111", Partitions: map[int]protocol.AccessCode{2: "2222"}}
	if a.For(1) != "1111" || a.For(2) != "2222" {
		t.Errorf("For = %q, %q", a.For(1), a.For(2))
	}
}

func TestHTTP(t *testing.T) {
	for _, tc := range []struct {
		yaml string
		want string // "" for valid
	}{
		{`http: {listen: "127.0.0.1:8080"}`, ""},
		{`http: {listen: "[::1]:8080"}`, ""},
		{`http: {listen: "localhost:8080"}`, ""},
		{`http: {listen: ""}`, ""},
		{`http: {listen: ":8080"}`, "http.token is required"},
		{`http: {listen: "0.0.0.0:8080"}`, "http.token is required"},
		{`http: {listen: "0.0.0.0:8080", token: "0123456789abcdef"}`, ""},
		{`http: {token: "short"}`, "http.token must be at least 16"},
		{`http: {listen: "nope"}`, "http.listen"},
		{`grpc: {listen: "0.0.0.0:53281"}`, "grpc.token is required"},
		{`grpc: {listen: "0.0.0.0:53281", token: "0123456789abcdef"}`, ""},
		{`http: {cert_file: /x}`, "http.cert_file and key_file"},
		{"mcp: {enabled: true}", ""},
		{"mcp: {enabled: true, commands: true}", ""},
		{"http: {listen: \"\"}\nmcp: {enabled: true}", "mcp.enabled needs http.listen"},
		{"http: {listen: \"\", token: 0123456789abcdef}\nmcp: {enabled: true}\ntailscale: {enabled: true}", ""},
		{"tailscale: {enabled: true}", "http.token is required"},
		{"tailscale: {funnel: true}", "funnel needs tailscale.enabled"},
		{"http: {token: 0123456789abcdef}\ntailscale: {enabled: true, funnel: true}", "at least 24"},
		{"http: {token: 0123456789abcdef01234567}\ntailscale: {enabled: true, funnel: true}", ""},
		{"http: {token: 0123456789abcdef01234567}\ntailscale: {enabled: true, funnel: true, port: 444}", "tailscale.port"},
		{"http: {token: 0123456789abcdef}\ntailscale: {enabled: true, port: 444}", ""},
		{"http: {token: 0123456789abcdef}\ntailscale: {enabled: true, port: 0}", "tailscale.port"},
		{"http: {token: 0123456789abcdef}\ntailscale: {enabled: true, hostname: My.Alarm}", "tailscale.hostname"},
		{"http: {token: 0123456789abcdef}\ntailscale: {enabled: true, state_dir: \"\"}", "tailscale.state_dir"},
	} {
		_, err := Load(write(t, "dscd.yaml", "serial: {device: /dev/x}\n"+tc.yaml+"\n"), nil)
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: %v", tc.yaml, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: error %v, want %q", tc.yaml, err, tc.want)
		}
	}

	tokenFile := write(t, "token", "0123456789abcdef0123\n")
	c, err := Load(write(t, "dscd.yaml", "serial: {device: /dev/x}\nhttp: {listen: ':1', token_file: "+tokenFile+"}\n"), nil)
	if err != nil || c.HTTP.Token != "0123456789abcdef0123" {
		t.Fatalf("token_file: %v %+v", err, c)
	}
	if r := c.Redacted(); r.HTTP.Token != "<redacted>" {
		t.Errorf("token not redacted: %q", r.HTTP.Token)
	}
	next := *c
	next.HTTP.Listen = ":2"
	if got := c.RestartNeeded(&next); len(got) != 1 {
		t.Errorf("RestartNeeded = %v", got)
	}
	next = *c
	next.MCP.Commands = true
	if got := c.RestartNeeded(&next); len(got) != 1 || got[0] != "mcp" {
		t.Errorf("RestartNeeded for mcp = %v", got)
	}
	next = *c
	next.Tailscale.Funnel = true
	if got := c.RestartNeeded(&next); len(got) != 1 || got[0] != "tailscale" {
		t.Errorf("RestartNeeded for tailscale = %v", got)
	}
}

func TestMQTT(t *testing.T) {
	for _, tc := range []struct {
		yaml string
		want string // "" for valid
	}{
		{`mqtt: {broker: ""}`, ""},
		{`mqtt: {broker: "mqtt://localhost:1883"}`, ""},
		{`mqtt: {broker: "mqtts://broker.lan:8883", homeassistant: {zones: all, zone_classes: {3: door}}}`, ""},
		{`mqtt: {broker: "http://x"}`, "mqtt.broker: scheme"},
		{`mqtt: {broker: "mqtt://"}`, "no host"},
		{`mqtt: {broker: "mqtt://x:1", topic_prefix: "dsc/#"}`, "topic_prefix"},
		{`mqtt: {broker: "mqtt://x:1", topic_prefix: "/dsc"}`, "topic_prefix"},
		{`mqtt: {broker: "mqtt://x:1", homeassistant: {node_id: "my panel"}}`, "node_id"},
		{`mqtt: {broker: "mqtt://x:1", homeassistant: {zones: some}}`, "homeassistant.zones"},
		{`mqtt: {broker: "mqtt://x:1", homeassistant: {zone_classes: {3: doorway}}}`, "zone_classes.3"},
		{`mqtt: {broker: "mqtt://x:1", homeassistant: {zone_classes: {70: door}}}`, "zone_classes: 70"},
	} {
		_, err := Load(write(t, "dscd.yaml", "serial: {device: /dev/x}\n"+tc.yaml+"\n"), nil)
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: %v", tc.yaml, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: error %v, want %q", tc.yaml, err, tc.want)
		}
	}

	pw := write(t, "pw", "s3cret\n")
	c, err := Load(write(t, "dscd.yaml", "serial: {device: /dev/x}\nmqtt: {broker: mqtt://b:1883, password_file: "+pw+"}\n"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.MQTT.Password != "s3cret" || c.MQTT.TopicPrefix != "dsc" || !c.MQTT.HomeAssistant.Discovery || c.MQTT.Commands {
		t.Errorf("mqtt = %+v", c.MQTT)
	}
	if c.Redacted().MQTT.Password != "<redacted>" {
		t.Error("password not redacted")
	}
}

func TestLeftOpenHooks(t *testing.T) {
	c, err := Load(write(t, "dscd.yaml", `
serial: {device: /dev/x}
hooks:
  exec:
    - {events: [zone_left_open], after: 5m, exclude_zones: [11], command: [/bin/true]}
  webhooks:
    - {events: [zone_left_open], after: 15m, repeat: 1h, url: "https://x"}
`), nil)
	if err != nil {
		t.Fatal(err)
	}
	h := c.Hooks.Exec[0]
	if !h.LeftOpen() || h.After != 5*time.Minute || h.ZoneOK(11) || !h.ZoneOK(3) || len(h.Codes()) != 0 {
		t.Errorf("exec hook = %+v", h)
	}
	if w := c.Hooks.Webhooks[0]; w.After != 15*time.Minute || w.Repeat != time.Hour {
		t.Errorf("webhook = %+v", w)
	}

	_, err = Load(write(t, "dscd.yaml", `
serial: {device: /dev/x}
hooks:
  exec:
    - {events: [zone_left_open, zone_open], after: 5m, command: [/bin/true]}
    - {events: [zone_left_open], command: [/bin/true]}
    - {events: [zone_open], after: 5m, command: [/bin/true]}
    - {events: [zone_left_open], after: 5m, repeat: -1m, partitions: [1], exclude_zones: [65], command: [/bin/true]}
`), nil)
	if err == nil {
		t.Fatal("invalid config accepted")
	}
	for _, want := range []string{
		"hooks.exec[0].events: zone_left_open can't be combined",
		"hooks.exec[1].after: zone_left_open needs a duration",
		"hooks.exec[2].after: only for events: [zone_left_open]",
		"hooks.exec[3].repeat",
		"hooks.exec[3].partitions",
		"hooks.exec[3].exclude_zones: 65",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error doesn't mention %q:\n%v", want, err)
		}
	}
}

func TestUnknownKeysRejected(t *testing.T) {
	_, err := Load(write(t, "dscd.yaml", `
serial: {device: /dev/x}
panel: {time_synk: 1h}
hoks: {exec: []}
`), nil)
	if err == nil {
		t.Fatal("mistyped keys accepted")
	}
	for _, want := range []string{"time_synk", "hoks"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error doesn't mention %s: %v", want, err)
		}
	}
}

func TestUnquotedCodesRejected(t *testing.T) {
	load := func(codes string) error {
		_, err := Load(write(t, "dscd.yaml", "serial: {device: /dev/x}\npanel: {access_codes: "+codes+"}\n"), nil)
		return err
	}
	// Unquoted, 012345 is octal for 5349, a different valid code.
	for _, codes := range []string{"{default: 012345}", "{default: 1234}", "{partitions: {2: 012345}}"} {
		if err := load(codes); err == nil || !strings.Contains(err.Error(), "quotes") {
			t.Errorf("%s: err = %v", codes, err)
		} else if strings.Contains(err.Error(), "5349") || strings.Contains(err.Error(), "1234}") {
			t.Errorf("error shows the code: %v", err)
		}
	}
	if err := load(`{default: "012345", partitions: {2: "0123"}}`); err != nil {
		t.Errorf("quoted codes: %v", err)
	}
	// The environment is always text, and overrides the file.
	t.Setenv("DSC_PANEL_ACCESS_CODES_DEFAULT", "012345")
	if err := load("{}"); err != nil {
		t.Errorf("code from the environment: %v", err)
	}
}

func TestRedactURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://example.com":                          "https://example.com",
		"https://maker.ifttt.com/trigger/x/with/key/K": "https://maker.ifttt.com/<redacted>",
		"https://example.com?key=K":                    "https://example.com/<redacted>",
		"mqtt://user:pw@broker:1883":                   "mqtt://broker:1883/<redacted>",
		"mqtt://broker:1883":                           "mqtt://broker:1883",
		"::":                                           "<redacted>",
	} {
		if got := RedactURL(in); got != want {
			t.Errorf("RedactURL(%q) = %q, want %q", in, got, want)
		}
	}
}
