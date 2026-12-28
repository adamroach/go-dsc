package main

import (
	"bytes"
	"context"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/adamroach/go-dsc/internal/config"
	"github.com/adamroach/go-dsc/internal/daemon"
	"github.com/adamroach/go-dsc/internal/eventbus"
	"github.com/adamroach/go-dsc/internal/grpcapi"
	"github.com/adamroach/go-dsc/internal/view"
	"github.com/adamroach/go-dsc/it100/it100test"
	"github.com/adamroach/go-dsc/panel"
	"github.com/adamroach/go-dsc/protocol"
	"go.uber.org/zap"
)

const token = "0123456789abcdef-test"

// serve runs dscd against a simulated panel and returns its gRPC address.
func serve(t *testing.T) (*it100test.Sim, string) {
	t.Helper()
	cfg := &config.Config{
		TCP: config.TCP{Address: "unused:0"},
		Panel: config.Panel{
			Names: config.Names{
				Zones:      map[int]string{3: "Back Door", 5: "Kitchen Window"},
				Partitions: map[int]string{1: "House"},
				Users:      map[int]string{1: "Adam"},
			},
		},
		Log:   config.Log{Level: "info", Format: "json"},
		Hooks: config.Hooks{MaxConcurrent: 1},
	}
	sim := it100test.New()
	d, err := daemon.New(cfg, daemon.Options{Dialer: sim})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	go d.Run(ctx)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go grpcapi.New(grpcapi.Options{View: d.View(), Token: token}).Serve(ctx, ln)
	for range 500 {
		if z, _ := d.Panel().Zone(64); z.Seen {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Setenv("DSC_SERVER", ln.Addr().String())
	t.Setenv("DSC_TOKEN", token)
	return sim, ln.Addr().String()
}

// dsc runs the command with stdin and returns its output.
func dsc(t *testing.T, stdin string, args ...string) (string, error) {
	t.Helper()
	cmd := newRootCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetArgs(args)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	err := cmd.ExecuteContext(ctx)
	return out.String(), err
}

func mustRun(t *testing.T, stdin string, args ...string) string {
	t.Helper()
	out, err := dsc(t, stdin, args...)
	if err != nil {
		t.Fatalf("dsc %v: %v\n%s", args, explain(err), out)
	}
	return out
}

func TestStatusAndZones(t *testing.T) {
	sim, _ := serve(t)
	sim.OpenZone(5)
	time.Sleep(100 * time.Millisecond)

	out := mustRun(t, "", "status")
	for _, want := range []string{"1 House", "not ready", "Open: Kitchen Window"} {
		if !strings.Contains(out, want) {
			t.Errorf("status lacks %q:\n%s", want, out)
		}
	}
	out = mustRun(t, "", "zones")
	if !strings.Contains(out, "Back Door") || !strings.Contains(out, "Kitchen Window  OPEN") || strings.Contains(out, "Zone 7") {
		t.Errorf("zones:\n%s", out)
	}
	if out := mustRun(t, "", "zones", "--all"); !strings.Contains(out, "Zone 64") {
		t.Errorf("zones --all lacks zone 64")
	}
	if out := mustRun(t, "", "zones", "--open"); strings.Contains(out, "Back Door") {
		t.Errorf("zones --open:\n%s", out)
	}
	if out := mustRun(t, "", "status", "--json"); !strings.Contains(out, `"firmware":"010102"`) {
		t.Errorf("status --json:\n%.300s", out)
	}
	if out := mustRun(t, "", "activity"); !strings.Contains(out, "Kitchen Window opened") {
		t.Errorf("activity:\n%s", out)
	}
}

func TestArmDisarm(t *testing.T) {
	sim, _ := serve(t)
	if out := mustRun(t, "", "arm", "house", "stay"); !strings.Contains(out, "House: armed stay") {
		t.Errorf("arm: %s", out)
	}
	_, err := dsc(t, "9999\n", "disarm", "1")
	if err == nil || !strings.Contains(err.Error(), "rejected the access code") {
		t.Errorf("wrong code: %v", err)
	}
	if out := mustRun(t, it100test.DefaultAccessCode+"\n", "disarm", "House"); !strings.Contains(out, "House: ready") {
		t.Errorf("disarm: %s", out)
	}
	if _, err := dsc(t, "", "arm", "Garage"); err == nil || !strings.Contains(err.Error(), "1 (House)") {
		t.Errorf("unknown partition: %v", err)
	}

	sim.OpenZone(3)
	time.Sleep(100 * time.Millisecond)
	if _, err := dsc(t, "", "arm", "1", "away"); err == nil || !strings.Contains(err.Error(), "failed to arm") {
		t.Errorf("arm with a zone open: %v", err)
	}
}

func TestKeysPanicOutput(t *testing.T) {
	sim, _ := serve(t)
	sim.ClearReceived()
	mustRun(t, "", "keys", "*4")
	if _, err := dsc(t, "", "panic", "fire"); err == nil || !strings.Contains(err.Error(), "without --yes") {
		t.Errorf("panic without --yes: %v", err)
	}
	if out := mustRun(t, "", "panic", "medical", "--yes"); !strings.Contains(out, "Medical panic alarm sent") {
		t.Errorf("panic: %s", out)
	}
	mustRun(t, "", "output", "House", "2")
	got := sim.Received()
	for _, want := range []protocol.Message{
		protocol.KeyPressed{Key: '*'}, protocol.KeyPressed{Key: '4'},
		protocol.TriggerPanicAlarm{Type: protocol.PanicAmbulance},
		protocol.CommandOutputControl{Partition: 1, Output: 2},
	} {
		if !slices.Contains(got, want) {
			t.Errorf("panel didn't get %v", want)
		}
	}
	if slices.Contains(got, protocol.Message(protocol.TriggerPanicAlarm{Type: protocol.PanicFire})) {
		t.Error("unconfirmed fire panic was sent")
	}
	if _, err := dsc(t, "", "keys", "^"); err == nil || !strings.Contains(err.Error(), "keys may only contain") {
		t.Errorf("bad keys: %v", err)
	}
}

func TestWatch(t *testing.T) {
	sim, _ := serve(t)
	go func() {
		time.Sleep(300 * time.Millisecond)
		sim.OpenZone(3)
	}()
	cmd := newRootCmd()
	var out syncBuffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"watch"})
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := cmd.ExecuteContext(ctx); err != nil {
		t.Fatal(err)
	}
	if s := out.String(); !strings.Contains(s, "All zones closed") || !strings.Contains(s, "Back Door opened") {
		t.Errorf("watch:\n%s", s)
	}
}

func TestErrors(t *testing.T) {
	_, addr := serve(t)
	t.Setenv("DSC_TOKEN", "wrong-token-wrong-token")
	if _, err := dsc(t, "", "status"); err == nil || !strings.Contains(explain(err), "needs a token") {
		t.Errorf("bad token: %v", err)
	}
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	dead := ln.Addr().String()
	ln.Close()
	if _, err := dsc(t, "", "status", "--server", dead, "--timeout", "2s"); err == nil || !strings.Contains(explain(err), "can't reach dscd") {
		t.Errorf("no server: %v", explain(err))
	}
	_ = addr
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// scriptedPanel acknowledges arming, then answers as the test says.
type scriptedPanel struct {
	view.Commands
	answer func()
}

func (scriptedPanel) Connected() bool                      { return true }
func (s scriptedPanel) ArmAway(context.Context, int) error { s.answer(); return nil }

func TestArmOutcomes(t *testing.T) {
	bus := eventbus.NewBus(zap.NewNop())
	p := panel.New()
	publish := func(m protocol.Message) { bus.Publish(eventbus.New(time.Now(), m, p.Apply(m), p)) }
	publish(protocol.PartitionReady{Partition: 1})
	var answer protocol.Message
	v := view.New(view.Options{Panel: p, Commands: scriptedPanel{answer: func() { publish(answer) }}, Bus: bus})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go grpcapi.New(grpcapi.Options{View: v, Token: token}).Serve(ctx, ln)
	t.Setenv("DSC_SERVER", ln.Addr().String())
	t.Setenv("DSC_TOKEN", token)

	answer = protocol.SystemError{Error: protocol.ErrorPartitionNotReady}
	if out, err := dsc(t, "", "arm", "1"); err == nil || !strings.Contains(err.Error(), "not ready") {
		t.Errorf("refused: err = %v\n%s", err, out)
	}
	// The panel reports Armed only when the exit delay ends.
	answer = protocol.ExitDelayInProgress{Partition: 1}
	if out := mustRun(t, "", "arm", "1"); !strings.Contains(out, "exit delay") {
		t.Errorf("exit delay: %s", out)
	}
}
