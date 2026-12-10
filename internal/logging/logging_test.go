package logging

import (
	"strings"
	"testing"

	"github.com/adamroach/go-dsc/protocol"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestMessageRedacts(t *testing.T) {
	core, logs := observer.New(zap.DebugLevel)
	l := zap.New(core)
	l.Info("sent", Message("msg", protocol.PartitionDisarm{Partition: 1, AccessCode: "987654"}))

	enc := zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig())
	buf, err := enc.EncodeEntry(logs.All()[0].Entry, logs.All()[0].Context)
	if err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if strings.Contains(out, "987654") {
		t.Errorf("access code leaked: %s", out)
	}
	if !strings.Contains(out, `"Partition":1`) || !strings.Contains(out, `"type":"PartitionDisarm"`) {
		t.Errorf("fields missing: %s", out)
	}
}

func TestSlogBridgeHonorsLevel(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	s := Slog(zap.New(core))
	s.Debug("hidden")
	s.Info("shown", "k", 1)
	if logs.Len() != 1 || logs.All()[0].Message != "shown" {
		t.Errorf("logs = %v", logs.All())
	}
}

func TestNew(t *testing.T) {
	for _, f := range []string{"json", "console"} {
		l, lvl, err := New("warn", f)
		if err != nil {
			t.Fatal(err)
		}
		if l.Core().Enabled(zap.InfoLevel) {
			t.Errorf("%s: info enabled at warn", f)
		}
		lvl.SetLevel(zap.DebugLevel)
		if !l.Core().Enabled(zap.DebugLevel) {
			t.Errorf("%s: level change didn't apply", f)
		}
	}
	if _, _, err := New("info", "xml"); err == nil {
		t.Error("accepted format xml")
	}
}
