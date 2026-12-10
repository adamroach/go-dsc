package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func execute(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := newRootCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func TestConfigValidate(t *testing.T) {
	t.Setenv("DSC_PANEL_ACCESS_CODES_DEFAULT_FILE", writeFile(t, "code", "1234"))
	out, err := execute(t, "config", "validate", "-c", "../../configs/dscd.example.yaml")
	if err != nil || !strings.Contains(out, "configuration OK") {
		t.Errorf("validate = %q, %v", out, err)
	}

	bad := writeFile(t, "bad.yaml", "serial: {device: /dev/x, baud: 1}\n")
	if _, err := execute(t, "config", "validate", "-c", bad); err == nil || !strings.Contains(err.Error(), "serial.baud") {
		t.Errorf("bad config: %v", err)
	}
}

func TestConfigPrint(t *testing.T) {
	path := writeFile(t, "dscd.yaml", `
serial: {device: /dev/ttyUSB0}
panel:
  access_codes: {default: "123456"}
  names: {zones: {3: Back Door}}
`)
	out, err := execute(t, "config", "print", "-c", path, "--baud", "57600", "--log-level", "debug")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"device: /dev/ttyUSB0", "baud: 57600", "level: debug", "3: Back Door", "time_sync: 1h0m0s", "default: <redacted>"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "123456") {
		t.Errorf("access code printed:\n%s", out)
	}
}

func TestVersion(t *testing.T) {
	out, err := execute(t, "version")
	if err != nil || !strings.HasPrefix(out, "dscd ") {
		t.Errorf("version = %q, %v", out, err)
	}
}

func writeFile(t *testing.T, name, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}
