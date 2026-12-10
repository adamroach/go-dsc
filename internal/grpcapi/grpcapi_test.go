package grpcapi_test

import (
	"context"
	"io"
	"net"
	"slices"
	"testing"
	"time"

	dscv1 "github.com/adamroach/go-dsc/api/dsc/v1"
	"github.com/adamroach/go-dsc/internal/config"
	"github.com/adamroach/go-dsc/internal/daemon"
	"github.com/adamroach/go-dsc/internal/grpcapi"
	"github.com/adamroach/go-dsc/it100/it100test"
	"github.com/adamroach/go-dsc/protocol"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	reflectionpb "google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/grpc/status"
)

const token = "0123456789abcdef-test"

type env struct {
	sim    *it100test.Sim
	d      *daemon.Daemon
	client dscv1.PanelServiceClient
	conn   *grpc.ClientConn
	stop   context.CancelFunc
	done   chan error
}

func start(t *testing.T, tok string) *env {
	t.Helper()
	cfg := &config.Config{
		TCP: config.TCP{Address: "unused:0"},
		Panel: config.Panel{
			VirtualKeypad: true,
			Names: config.Names{
				Zones:      map[int]string{3: "Back Door"},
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
	go d.Run(ctx)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpcapi.New(grpcapi.Options{View: d.View(), Token: tok})
	sctx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- srv.Serve(sctx, ln) }()

	conn, err := grpc.NewClient(ln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		conn.Close()
		cancel()
	})
	waitFor(t, "status report", func() bool {
		z, _ := d.Panel().Zone(64)
		return z.Seen
	})
	return &env{sim: sim, d: d, client: dscv1.NewPanelServiceClient(conn), conn: conn, stop: stop, done: done}
}

func waitFor(t *testing.T, what string, f func() bool) {
	t.Helper()
	for range 500 {
		if f() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func code(err error) codes.Code { return status.Code(err) }

func TestGetState(t *testing.T) {
	e := start(t, "")
	r, err := e.client.GetState(t.Context(), &dscv1.GetStateRequest{})
	if err != nil {
		t.Fatal(err)
	}
	s := r.GetState()
	if !s.GetLink().GetConnected() || len(s.GetZones()) != 64 || len(s.GetPartitions()) != 1 || s.GetFirmware() != it100test.FirmwareVersion {
		t.Fatalf("state: link %v, %d zones, %d partitions", s.GetLink(), len(s.GetZones()), len(s.GetPartitions()))
	}
	p := s.GetPartitions()[0]
	if p.GetName() != "House" || p.GetStatus() != dscv1.PartitionStatus_PARTITION_STATUS_READY {
		t.Errorf("partition = %v", p)
	}
	if z := s.GetZones()[2]; z.GetName() != "Back Door" || !z.GetNamed() || z.GetChanged() != nil {
		t.Errorf("zone 3 = %v", z)
	}
	if s.GetKeypad().GetLeds()["ready"] == dscv1.LedState_LED_STATE_UNSPECIFIED || len(s.GetKeypad().GetLcd()) != 2 {
		t.Errorf("keypad = %v", s.GetKeypad())
	}
}

// watcher reads a WatchEvents stream on a goroutine.
type watcher chan *dscv1.WatchEventsResponse

func (e *env) watch(t *testing.T, ctx context.Context) watcher {
	t.Helper()
	stream, err := e.client.WatchEvents(ctx, &dscv1.WatchEventsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	w := make(watcher, 1024)
	go func() {
		defer close(w)
		for {
			m, err := stream.Recv()
			if err != nil {
				return
			}
			w <- m
		}
	}()
	return w
}

// until reads events until match accepts one.
func (w watcher) until(t *testing.T, what string, match func(*dscv1.WatchEventsResponse) bool) *dscv1.WatchEventsResponse {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case m, ok := <-w:
			if !ok {
				t.Fatalf("stream ended waiting for %s", what)
			}
			if match(m) {
				return m
			}
		case <-timeout:
			t.Fatalf("no %s", what)
		}
	}
}

func TestWatchAndCommands(t *testing.T) {
	e := start(t, "")
	w := e.watch(t, t.Context())
	w.until(t, "state", func(m *dscv1.WatchEventsResponse) bool { return m.GetState() != nil })

	e.sim.OpenZone(3)
	z := w.until(t, "zone 3", func(m *dscv1.WatchEventsResponse) bool { return m.GetZone().GetNumber() == 3 }).GetZone()
	if !z.GetOpen() || z.GetChanged() == nil {
		t.Errorf("zone = %v", z)
	}
	a := w.until(t, "activity", func(m *dscv1.WatchEventsResponse) bool { return m.GetActivity() != nil }).GetActivity()
	if a.GetEvent() != "zone_open" || a.GetZoneName() != "Back Door" || a.GetSeverity() != dscv1.Severity_SEVERITY_INFO || a.GetFields()["Zone"] != "3" {
		t.Errorf("activity = %v", a)
	}
	e.sim.CloseZone(3)
	w.until(t, "ready", func(m *dscv1.WatchEventsResponse) bool {
		return m.GetPartition().GetStatus() == dscv1.PartitionStatus_PARTITION_STATUS_READY
	})

	ctx := t.Context()
	if _, err := e.client.Arm(ctx, &dscv1.ArmRequest{Partition: 1, Mode: dscv1.ArmMode_ARM_MODE_STAY}); err != nil {
		t.Fatal(err)
	}
	w.until(t, "armed stay", func(m *dscv1.WatchEventsResponse) bool {
		return m.GetPartition().GetStatus() == dscv1.PartitionStatus_PARTITION_STATUS_ARMED_STAY
	})
	if _, err := e.client.Disarm(ctx, &dscv1.DisarmRequest{Partition: 1, Code: it100test.DefaultAccessCode}); err != nil {
		t.Fatal(err)
	}
	a = w.until(t, "user opening", func(m *dscv1.WatchEventsResponse) bool { return m.GetActivity().GetEvent() == "user_opening" }).GetActivity()
	if a.GetUserName() != "Adam" {
		t.Errorf("opening = %v", a)
	}

	if _, err := e.client.PressKeys(ctx, &dscv1.PressKeysRequest{Keys: "*4"}); err != nil {
		t.Error(err)
	}
	if _, err := e.client.Panic(ctx, &dscv1.PanicRequest{Type: dscv1.PanicType_PANIC_TYPE_POLICE}); err != nil {
		t.Error(err)
	}
	if _, err := e.client.TriggerOutput(ctx, &dscv1.TriggerOutputRequest{Partition: 1, Output: 3}); err != nil {
		t.Error(err)
	}
	got := e.sim.Received()
	for _, want := range []protocol.Message{
		protocol.PartitionArmStay{Partition: 1},
		protocol.PartitionDisarm{Partition: 1, AccessCode: it100test.DefaultAccessCode + "00"},
		protocol.KeyPressed{Key: '*'},
		protocol.TriggerPanicAlarm{Type: protocol.PanicPolice},
		protocol.CommandOutputControl{Partition: 1, Output: 3},
	} {
		if !slices.Contains(got, want) {
			t.Errorf("panel didn't receive %v", want)
		}
	}

	r, err := e.client.ListActivity(ctx, &dscv1.ListActivityRequest{})
	if err != nil || len(r.GetActivities()) < 4 {
		t.Errorf("activity: %v, %d entries", err, len(r.GetActivities()))
	}
}

func TestErrors(t *testing.T) {
	e := start(t, "")
	ctx := t.Context()
	e.sim.ClearReceived()
	for _, tc := range []struct {
		name string
		err  error
		want codes.Code
	}{
		{"short code", func() error {
			_, err := e.client.Disarm(ctx, &dscv1.DisarmRequest{Partition: 1, Code: "12"})
			return err
		}(), codes.InvalidArgument},
		{"no partition", func() error {
			_, err := e.client.Disarm(ctx, &dscv1.DisarmRequest{Partition: 2, Code: "1234"})
			return err
		}(), codes.NotFound},
		{"stay with code", func() error {
			_, err := e.client.Arm(ctx, &dscv1.ArmRequest{Partition: 1, Mode: dscv1.ArmMode_ARM_MODE_STAY, Code: "1234"})
			return err
		}(), codes.InvalidArgument},
		{"bad mode", func() error { _, err := e.client.Arm(ctx, &dscv1.ArmRequest{Partition: 1, Mode: 99}); return err }(), codes.InvalidArgument},
		{"bad keys", func() error { _, err := e.client.PressKeys(ctx, &dscv1.PressKeysRequest{Keys: "^"}); return err }(), codes.InvalidArgument},
		{"no panic type", func() error { _, err := e.client.Panic(ctx, &dscv1.PanicRequest{}); return err }(), codes.InvalidArgument},
		{"bad output", func() error {
			_, err := e.client.TriggerOutput(ctx, &dscv1.TriggerOutputRequest{Partition: 1, Output: 5})
			return err
		}(), codes.NotFound},
	} {
		if code(tc.err) != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, tc.err, tc.want)
		}
	}
	if got := e.sim.Received(); len(got) != 0 {
		t.Errorf("bad requests reached the panel: %v", got)
	}

	e.sim.SetDialError(io.ErrUnexpectedEOF)
	e.sim.Disconnect()
	waitFor(t, "disconnect", func() bool { return !e.d.Client().Connected() })
	_, err := e.client.Arm(ctx, &dscv1.ArmRequest{Partition: 1})
	if code(err) != codes.Unavailable {
		t.Errorf("disconnected arm: %v", err)
	}
}

func TestAuth(t *testing.T) {
	e := start(t, token)
	ctx := t.Context()
	if _, err := e.client.GetState(ctx, &dscv1.GetStateRequest{}); code(err) != codes.Unauthenticated {
		t.Errorf("no token: %v", err)
	}
	bad := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer nope")
	if _, err := e.client.GetState(bad, &dscv1.GetStateRequest{}); code(err) != codes.Unauthenticated {
		t.Errorf("bad token: %v", err)
	}
	w := e.watch(t, bad)
	if _, ok := <-w; ok {
		t.Error("watch without a token sent an event")
	}
	good := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
	if _, err := e.client.GetState(good, &dscv1.GetStateRequest{}); err != nil {
		t.Errorf("good token: %v", err)
	}

	// Health and reflection need no token.
	h, err := healthpb.NewHealthClient(e.conn).Check(ctx, &healthpb.HealthCheckRequest{Service: "dsc.v1.PanelService"})
	if err != nil || h.GetStatus() != healthpb.HealthCheckResponse_SERVING {
		t.Errorf("health: %v %v", h, err)
	}
	rs, err := reflectionpb.NewServerReflectionClient(e.conn).ServerReflectionInfo(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rs.Send(&reflectionpb.ServerReflectionRequest{MessageRequest: &reflectionpb.ServerReflectionRequest_ListServices{}})
	resp, err := rs.Recv()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, s := range resp.GetListServicesResponse().GetService() {
		names = append(names, s.GetName())
	}
	if !slices.Contains(names, "dsc.v1.PanelService") {
		t.Errorf("reflection lists %v", names)
	}
}

func TestShutdownEndsStreams(t *testing.T) {
	e := start(t, "")
	w := e.watch(t, t.Context())
	w.until(t, "state", func(m *dscv1.WatchEventsResponse) bool { return m.GetState() != nil })
	e.stop()
	select {
	case err := <-e.done:
		if err != nil {
			t.Errorf("Serve = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve didn't return with a stream open")
	}
	for range w {
	}
}
