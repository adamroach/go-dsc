package hooks

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/adamroach/go-dsc/internal/config"
	"github.com/adamroach/go-dsc/internal/eventbus"
	"github.com/adamroach/go-dsc/panel"
	"github.com/adamroach/go-dsc/protocol"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

var names = panel.New(panel.WithNames(panel.Names{
	Zones:      map[int]string{3: "Back Door"},
	Partitions: map[int]string{1: "House"},
}))

// event returns an event for m as a real change, not a status report.
func event(m protocol.Message) eventbus.Event {
	e := eventbus.New(time.Date(2026, 12, 10, 16, 0, 0, 0, time.UTC), m, nil, names)
	e.Report = false
	return e
}

// run starts a Runner for cfg, publishes events, and waits for the hooks.
func run(t *testing.T, cfg config.Hooks, events ...eventbus.Event) *observer.ObservedLogs {
	t.Helper()
	core, logs := observer.New(zap.DebugLevel)
	r := New(cfg, zap.New(core))
	r.retryDelay = time.Millisecond
	bus := eventbus.NewBus(zap.NewNop())
	sub := bus.Subscribe("hooks", 16)
	for _, e := range events {
		bus.Publish(e)
	}
	bus.Close()
	if err := r.Run(t.Context(), sub); err != nil {
		t.Fatal(err)
	}
	return logs
}

func TestExecHook(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "out")
	cfg := config.Hooks{MaxConcurrent: 2, Exec: []config.ExecHook{{
		Events: []string{"zone_open"}, Zones: []int{3},
		// The script saves stdin and the environment. Event data reaches
		// it only through stdin and env, never the command line.
		Command: []string{"sh", "-c", `cat > "$0.json"; env | grep ^DSC_ | sort > "$0.env"`, out},
		Timeout: 10 * time.Second,
	}}}
	run(t, cfg,
		event(protocol.ZoneOpen{Zone: 5}),     // wrong zone
		event(protocol.ZoneRestored{Zone: 3}), // wrong event
		event(protocol.ZoneOpen{Zone: 3}),     // matches
	)

	b, err := os.ReadFile(out + ".json")
	if err != nil {
		t.Fatal(err)
	}
	var p Payload
	if err := json.Unmarshal(b, &p); err != nil {
		t.Fatal(err)
	}
	if p.Event != "zone_open" || p.Code != 609 || p.Title != "Zone Open" || p.Zone != 3 || p.ZoneName != "Back Door" {
		t.Errorf("payload = %+v", p)
	}

	env, err := os.ReadFile(out + ".env")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"DSC_EVENT=zone_open", "DSC_CODE=609", "DSC_ZONE=3",
		"DSC_ZONE_NAME=Back Door", "DSC_FIELD_ZONE=3", "DSC_TIME=2026-12-10T16:00:00Z",
	} {
		if !strings.Contains(string(env), want+"\n") {
			t.Errorf("env lacks %s:\n%s", want, env)
		}
	}
}

func TestExecHookSecretsAndTimeout(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "out")
	cfg := config.Hooks{MaxConcurrent: 1, Exec: []config.ExecHook{
		{Command: []string{"sh", "-c", `cat > "$0"; env >> "$0"`, out}, Timeout: 10 * time.Second},
		{Command: []string{"sleep", "10"}, Timeout: 100 * time.Millisecond},
	}}
	start := time.Now()
	logs := run(t, cfg, event(protocol.PartitionDisarm{Partition: 1, AccessCode: "987654"}))
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("timed-out hook took %v", d)
	}
	if logs.FilterMessage("exec hook timed out").Len() != 1 {
		t.Errorf("no timeout logged: %v", logs.All())
	}
	b, _ := os.ReadFile(out)
	if strings.Contains(string(b), "987654") {
		t.Error("access code reached the hook")
	}
}

func TestExecHookFailureLogged(t *testing.T) {
	cfg := config.Hooks{MaxConcurrent: 1, Exec: []config.ExecHook{
		{Command: []string{"sh", "-c", "echo boom; exit 3"}, Timeout: 10 * time.Second},
		{Command: []string{"/no/such/program"}, Timeout: 10 * time.Second},
	}}
	logs := run(t, cfg, event(protocol.Poll{}))
	failed := logs.FilterMessage("exec hook failed").All()
	if len(failed) != 2 {
		t.Fatalf("failures logged = %v", logs.All())
	}
	found := false
	for _, f := range failed {
		if f.ContextMap()["output"] == "boom\n" {
			found = true
		}
	}
	if !found {
		t.Errorf("output not logged: %v", failed)
	}
}

func TestWebhookRetries(t *testing.T) {
	var calls atomic.Int32
	var mu sync.Mutex
	var got Payload
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) < 3 {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		auth = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &got)
	}))
	defer srv.Close()

	cfg := config.Hooks{MaxConcurrent: 1, Webhooks: []config.Webhook{{
		Events: []string{"partition_armed"}, Partitions: []int{1},
		URL:     srv.URL,
		Headers: map[string]string{"Authorization": "Bearer t"},
		Timeout: 5 * time.Second,
		Retries: 3,
	}}}
	run(t, cfg,
		event(protocol.PartitionArmed{Partition: 2, Mode: protocol.ArmedAway}), // wrong partition
		event(protocol.PartitionArmed{Partition: 1, Mode: protocol.ArmedStay}),
	)
	if n := calls.Load(); n != 3 {
		t.Errorf("%d calls, want 3 (two 503s, then success)", n)
	}
	if got.Event != "partition_armed" || got.PartitionName != "House" || got.Fields["Mode"] != "stay" || auth != "Bearer t" {
		t.Errorf("payload = %+v, auth %q", got, auth)
	}
}

func TestWebhookGivesUp(t *testing.T) {
	for _, tc := range []struct {
		status    int
		wantCalls int32
	}{
		{http.StatusBadRequest, 1},          // permanent
		{http.StatusInternalServerError, 3}, // 1 + 2 retries
	} {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(tc.status)
		}))
		logs := run(t, config.Hooks{MaxConcurrent: 1, Webhooks: []config.Webhook{
			{URL: srv.URL, Timeout: time.Second, Retries: 2},
		}}, event(protocol.Poll{}))
		srv.Close()
		if calls.Load() != tc.wantCalls || logs.FilterMessage("webhook failed").Len() != 1 {
			t.Errorf("HTTP %d: %d calls, logs %v", tc.status, calls.Load(), logs.All())
		}
	}
}

func TestConcurrencyLimit(t *testing.T) {
	dir := t.TempDir()
	// Each run appends a start and end marker; with a limit of 1 they must
	// never interleave.
	log := filepath.Join(dir, "log")
	cfg := config.Hooks{MaxConcurrent: 1, Exec: []config.ExecHook{{
		Command: []string{"sh", "-c", `echo start >> "$0"; sleep 0.05; echo end >> "$0"`, log},
		Timeout: 10 * time.Second,
	}}}
	run(t, cfg, event(protocol.Poll{}), event(protocol.Poll{}), event(protocol.Poll{}))
	b, _ := os.ReadFile(log)
	if got := strings.Fields(string(b)); strings.Join(got, " ") != "start end start end start end" {
		t.Errorf("runs overlapped: %v", got)
	}
}

func TestReconfigure(t *testing.T) {
	r := New(config.Hooks{MaxConcurrent: 1}, zap.NewNop())
	r.SetConfig(config.Hooks{Exec: []config.ExecHook{{Command: []string{"true"}}}})
	if len(r.hooks.Load().Exec) != 1 {
		t.Error("SetConfig didn't apply")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	bus := eventbus.NewBus(zap.NewNop())
	if err := r.Run(ctx, bus.Subscribe("x", 1)); err != nil {
		t.Error(err)
	}
}

func TestStatusReportsSkipped(t *testing.T) {
	dir := t.TempDir()
	quiet, loud := filepath.Join(dir, "quiet"), filepath.Join(dir, "loud")
	report := event(protocol.ZoneRestored{Zone: 3})
	report.Report = true
	run(t, config.Hooks{MaxConcurrent: 2, Exec: []config.ExecHook{
		{Command: []string{"touch", quiet}, Timeout: 10 * time.Second},
		{StatusReports: true, Command: []string{"touch", loud}, Timeout: 10 * time.Second},
	}}, report)
	if _, err := os.Stat(quiet); err == nil {
		t.Error("a status report ran a hook without status_reports")
	}
	if _, err := os.Stat(loud); err != nil {
		t.Error("status_reports: true didn't run the hook")
	}
}
