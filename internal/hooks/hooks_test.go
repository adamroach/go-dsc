package hooks

import (
	"context"
	"encoding/json"
	"fmt"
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

func TestAlarmsWithoutPartitionPassFilters(t *testing.T) {
	f := config.Filter{Events: []string{"zone_alarm", "duress_alarm", "panic_key_alarm"}, Partitions: []int{1}}
	all := config.Filter{Partitions: []int{1}, Zones: []int{3}}
	for _, tc := range []struct {
		name string
		f    config.Filter
		m    protocol.Message
		want bool
	}{
		{"duress", f, protocol.DuressAlarm{}, true},
		{"panic key", f, protocol.PanicKeyAlarm{}, true},
		{"alarm in partition 1", f, protocol.ZoneAlarm{Partition: 1, Zone: 3}, true},
		{"alarm in partition 2", f, protocol.ZoneAlarm{Partition: 2, Zone: 3}, false},
		{"not listed", f, protocol.FireKeyAlarm{}, false},
		{"any event: duress", all, protocol.DuressAlarm{}, true},
		{"any event: LCD", all, protocol.LCDUpdate{}, false},
		{"any event: another zone", all, protocol.ZoneAlarm{Partition: 1, Zone: 4}, false},
	} {
		if got := matches(tc.f, event(tc.m)); got != tc.want {
			t.Errorf("%s: matches = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestBusyHooksDontLoseAlarms fills the subscription many times over while
// a slow hook holds the only slot.
func TestBusyHooksDontLoseAlarms(t *testing.T) {
	dir := t.TempDir()
	out, order := filepath.Join(dir, "alarm"), filepath.Join(dir, "order")
	cfg := config.Hooks{MaxConcurrent: 1, Exec: []config.ExecHook{
		{Events: []string{"zone_open"}, Command: []string{"sh", "-c", `sleep 0.3; echo open >> "$0"`, order}, Timeout: 5 * time.Second},
		{Events: []string{"zone_alarm"}, Command: []string{"sh", "-c", `echo alarm >> "$1"; touch "$0"`, out, order}, Timeout: 5 * time.Second},
	}}
	r := New(cfg, zap.NewNop())
	bus := eventbus.NewBus(zap.NewNop())
	sub := bus.Subscribe("hooks", 16)
	done := make(chan error)
	go func() { done <- r.Run(t.Context(), sub) }()
	bus.Publish(event(protocol.ZoneOpen{Zone: 1}))
	bus.Publish(event(protocol.ZoneOpen{Zone: 2}))
	for range 40 {
		for range 8 {
			bus.Publish(event(protocol.LEDStatus{}))
		}
		time.Sleep(2 * time.Millisecond)
	}
	bus.Publish(event(protocol.ZoneAlarm{Partition: 1, Zone: 3}))
	bus.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if sub.Dropped() != 0 {
		t.Errorf("dropped %d events", sub.Dropped())
	}
	if _, err := os.Stat(out); err != nil {
		t.Error("the alarm hook didn't run")
	}
	// The alarm goes ahead of the second zone_open.
	if b, _ := os.ReadFile(order); string(b) != "open\nalarm\nopen\n" {
		t.Errorf("order = %q", b)
	}
}

func TestRetryDelayFreesSlot(t *testing.T) {
	failed := make(chan struct{}, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		failed <- struct{}{}
	}))
	defer srv.Close()
	out := filepath.Join(t.TempDir(), "ran")
	cfg := config.Hooks{
		MaxConcurrent: 1,
		Exec:          []config.ExecHook{{Events: []string{"zone_alarm"}, Command: []string{"touch", out}, Timeout: 5 * time.Second}},
		Webhooks:      []config.Webhook{{Events: []string{"zone_open"}, URL: srv.URL, Timeout: 5 * time.Second, Retries: 1}},
	}
	r := New(cfg, zap.NewNop())
	r.retryDelay = time.Minute
	bus := eventbus.NewBus(zap.NewNop())
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error)
	sub := bus.Subscribe("hooks", 16)
	go func() { done <- r.Run(ctx, sub) }()
	bus.Publish(event(protocol.ZoneOpen{Zone: 1}))
	<-failed
	bus.Publish(event(protocol.ZoneAlarm{Partition: 1, Zone: 3}))
	ran := false
	for range 300 {
		if _, err := os.Stat(out); err == nil {
			ran = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !ran {
		t.Error("a webhook waiting to retry blocked the alarm hook")
	}
	cancel()
	<-done
}

func TestExecHookOutputLimited(t *testing.T) {
	cfg := config.Hooks{MaxConcurrent: 1, Exec: []config.ExecHook{
		{Command: []string{"sh", "-c", "head -c 100000 /dev/zero | tr '\\0' x"}, Timeout: 10 * time.Second},
	}}
	logs := run(t, cfg, event(protocol.ZoneOpen{Zone: 3}))
	ran := logs.FilterMessage("exec hook ran").All()
	if len(ran) != 1 {
		t.Fatalf("logs = %v", logs.All())
	}
	if n := len(ran[0].ContextMap()["output"].(string)); n != 4096 {
		t.Errorf("logged %d bytes of output, want 4096", n)
	}
}

func TestHookSecretsStayPrivate(t *testing.T) {
	for _, k := range config.SecretEnv {
		t.Setenv(k, "s3cret-value")
	}
	t.Setenv("DSC_SERVER", "kept:1") // a hook may run dsc
	out := filepath.Join(t.TempDir(), "env")
	cfg := config.Hooks{
		MaxConcurrent: 1,
		Exec:          []config.ExecHook{{Command: []string{"sh", "-c", `env > "$0"`, out}, Timeout: 10 * time.Second}},
		// Nothing listens on port 1, so delivery fails with a *url.Error.
		Webhooks: []config.Webhook{{URL: "http://127.0.0.1:1/trigger/s3cret-key?k=s3cret-q", Timeout: time.Second}},
	}
	logs := run(t, cfg, event(protocol.ZoneOpen{Zone: 3}))
	env, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(env), "s3cret") || !strings.Contains(string(env), "DSC_SERVER=kept:1") {
		t.Errorf("hook environment:\n%s", env)
	}
	if logs.FilterMessage("webhook failed").Len() != 1 {
		t.Errorf("logs = %v", logs.All())
	}
	for _, l := range logs.All() {
		if s := fmt.Sprint(l.Message, l.ContextMap()); strings.Contains(s, "s3cret") {
			t.Errorf("secret logged: %s", s)
		}
	}
}
