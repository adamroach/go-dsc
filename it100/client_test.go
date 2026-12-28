package it100_test

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/adamroach/go-dsc/it100"
	"github.com/adamroach/go-dsc/it100/it100test"
	"github.com/adamroach/go-dsc/protocol"
)

// recorder collects messages and connection-state changes.
type recorder struct {
	mu     sync.Mutex
	msgs   []protocol.Message
	states []bool
}

func (r *recorder) onMessage(m protocol.Message) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.msgs = append(r.msgs, m)
}

func (r *recorder) onState(up bool, _ error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.states = append(r.states, up)
}

func (r *recorder) saw(m protocol.Message) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Contains(r.msgs, m)
}

// start runs a client against d until the test ends. Call it inside a
// synctest bubble.
func start(t *testing.T, d it100.Dialer, opts ...it100.Option) (*it100.Client, *recorder) {
	t.Helper()
	rec := &recorder{}
	opts = append([]it100.Option{it100.WithConnStateHandler(rec.onState)}, opts...)
	c := it100.New(d, opts...)
	c.OnMessage(rec.onMessage)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error)
	go func() { done <- c.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run = %v", err)
		}
	})
	synctest.Wait()
	return c, rec
}

func codes(msgs []protocol.Message) []protocol.Code {
	var out []protocol.Code
	for _, m := range msgs {
		out = append(out, m.Code())
	}
	return out
}

func TestStartupSequence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sim := it100test.New()
		sim.SetLabel(1, "Front Door")
		c, rec := start(t, sim, it100.WithVirtualKeypad(true))

		if !c.Connected() {
			t.Fatal("not connected after startup")
		}
		want := []protocol.Code{
			protocol.CodePoll,
			protocol.CodeTimeStampControl,
			protocol.CodeVirtualKeypadControl,
			protocol.CodeLabelsRequest,
			protocol.CodeStatusRequest,
		}
		if got := codes(sim.Received()); !slices.Equal(got, want) {
			t.Errorf("startup sent %v, want %v", got, want)
		}
		if !rec.saw(protocol.BroadcastLabel{Label: 1, Text: "Front Door                      "}) {
			t.Error("label not delivered")
		}
		if !rec.saw(protocol.PartitionReady{Partition: 1}) {
			t.Error("status not delivered")
		}
		if !slices.Equal(rec.states, []bool{true}) {
			t.Errorf("states = %v", rec.states)
		}
	})
}

func TestArmDisarm(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sim := it100test.New()
		c, rec := start(t, sim)
		ctx := t.Context()

		if err := c.ArmStay(ctx, 1); err != nil {
			t.Fatalf("ArmStay: %v", err)
		}
		synctest.Wait()
		if !rec.saw(protocol.PartitionArmed{Partition: 1, Mode: protocol.ArmedStay}) {
			t.Error("no PartitionArmed")
		}

		if err := c.Disarm(ctx, 1, "0000"); err != nil {
			t.Fatalf("Disarm: %v", err)
		}
		synctest.Wait()
		if !rec.saw(protocol.InvalidAccessCode{Partition: 1}) {
			t.Error("wrong code not rejected")
		}

		if err := c.Disarm(ctx, 1, it100test.DefaultAccessCode); err != nil {
			t.Fatalf("Disarm: %v", err)
		}
		synctest.Wait()
		if !rec.saw(protocol.PartitionDisarmed{Partition: 1}) {
			t.Error("no PartitionDisarmed")
		}

		if err := c.ArmAway(ctx, 9); err == nil {
			t.Error("ArmAway(9) succeeded")
		}
	})
}

func TestAckTimeoutDoesNotWedgeQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sim := it100test.New()
		c, _ := start(t, sim, it100.WithAckTimeout(time.Second))

		sim.SetUnresponsive(true)
		start := time.Now()
		if err := c.Send(t.Context(), protocol.Poll{}); !errors.Is(err, it100.ErrAckTimeout) {
			t.Fatalf("Send = %v, want ErrAckTimeout", err)
		}
		if d := time.Since(start); d != time.Second {
			t.Errorf("timed out after %v, want 1s", d)
		}

		sim.SetUnresponsive(false)
		if err := c.Send(t.Context(), protocol.Poll{}); err != nil {
			t.Fatalf("Send after timeout = %v", err)
		}
	})
}

func TestCommandError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sim := it100test.New()
		c, _ := start(t, sim)

		sim.SetUnresponsive(true)
		errc := make(chan error)
		go func() { errc <- c.Send(t.Context(), protocol.Poll{}) }()
		synctest.Wait()
		if err := sim.Send(protocol.CommandError{}); err != nil {
			t.Fatal(err)
		}
		if err := <-errc; !errors.Is(err, it100.ErrCommandError) {
			t.Errorf("Send = %v, want ErrCommandError", err)
		}
	})
}

func TestReconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sim := it100test.New()
		c, rec := start(t, sim)

		sim.Disconnect()
		synctest.Wait()
		if c.Connected() {
			t.Error("still connected after disconnect")
		}
		time.Sleep(time.Second) // the first backoff
		synctest.Wait()
		if !c.Connected() || sim.Dials() != 2 {
			t.Errorf("Connected = %v after %d dials, want reconnection", c.Connected(), sim.Dials())
		}
		if !slices.Equal(rec.states, []bool{true, false, true}) {
			t.Errorf("states = %v", rec.states)
		}
	})
}

func TestDialBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sim := it100test.New()
		sim.SetDialError(errors.New("no such device"))
		c, _ := start(t, sim)

		// Dials at 0s, 1s, 3s and 7s; the next would be at 15s.
		time.Sleep(10 * time.Second)
		if n := sim.Dials(); n != 4 {
			t.Errorf("%d dials in 10s, want 4", n)
		}
		sim.SetDialError(nil)
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if !c.Connected() {
			t.Error("not connected once the device came back")
		}
	})
}

func TestBaudSync(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sim := it100test.New() // 9600, the factory speed
		c, _ := start(t, sim, it100.WithBaudRate(115200))

		time.Sleep(time.Minute)
		synctest.Wait()
		if got := sim.Baud(); got != 115200 {
			t.Errorf("module at %d baud, want 115200", got)
		}
		if !c.Connected() {
			t.Error("not connected after changing speed")
		}
		if !slices.Contains(sim.Received(), protocol.Message(protocol.BaudRateChange{Rate: protocol.Baud115200})) {
			t.Error("no BaudRateChange sent")
		}
	})
}

func TestBaudAlreadyRight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sim := it100test.New()
		sim.SetBaud(57600)
		c, _ := start(t, sim, it100.WithBaudRate(57600))

		if !c.Connected() {
			t.Fatal("not connected")
		}
		if slices.Contains(codes(sim.Received()), protocol.CodeBaudRateChange) {
			t.Error("sent BaudRateChange although the speed was right")
		}
	})
}

func TestCodeRequired(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sim := it100test.New()
		start(t, sim, it100.WithAccessCode(func(_ context.Context, p int) (string, error) {
			if p != 1 {
				return "", errors.New("no code")
			}
			return "1234", nil
		}))

		for _, tc := range []struct {
			length int
			want   string
		}{{4, "1234"}, {6, "123400"}} {
			sim.ClearReceived()
			if err := sim.Send(protocol.CodeRequired{Partition: 1, Length: tc.length}); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			want := protocol.Message(protocol.CodeSend{Partition: 1, AccessCode: protocol.AccessCode(tc.want)})
			if got := sim.Received(); !slices.Equal(got, []protocol.Message{want}) {
				t.Errorf("length %d: sent %v, want %v", tc.length, got, want)
			}
		}

		sim.ClearReceived()
		if err := sim.Send(protocol.CodeRequired{Partition: 2, Length: 4}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if got := sim.Received(); len(got) != 0 {
			t.Errorf("answered for a partition with no code: %v", got)
		}
	})
}

func TestBadFramesIgnored(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sim := it100test.New()
		c, rec := start(t, sim)

		if err := sim.SendRaw([]byte("garbage\r\n\r\n60900130\r\n")); err != nil {
			t.Fatal(err)
		}
		if err := sim.OpenZone(3); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if !rec.saw(protocol.ZoneOpen{Zone: 1}) || !rec.saw(protocol.ZoneOpen{Zone: 3}) {
			t.Error("good frames after a bad one were lost")
		}
		if !c.Connected() {
			t.Error("a bad frame dropped the connection")
		}
	})
}

func TestTimeSync(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sim := it100test.New()
		start(t, sim, it100.WithTimeSync(time.Hour, time.UTC))

		time.Sleep(time.Hour)
		synctest.Wait()
		var got []protocol.PanelTime
		for _, m := range sim.Received() {
			if m, ok := m.(protocol.SetTimeAndDate); ok {
				got = append(got, m.Time)
			}
		}
		// synctest's clock starts at 2000-01-01 00:00 UTC.
		want := []protocol.PanelTime{
			{Year: 2000, Month: 1, Day: 1, Hour: 0},
			{Year: 2000, Month: 1, Day: 1, Hour: 1},
		}
		if !slices.Equal(got, want) {
			t.Errorf("time syncs = %v, want %v", got, want)
		}
	})
}

func TestSendAfterStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := it100.New(it100test.New())
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := c.Run(ctx); err != nil {
			t.Fatalf("Run = %v", err)
		}
		if err := c.Send(t.Context(), protocol.Poll{}); !errors.Is(err, it100.ErrStopped) {
			t.Errorf("Send = %v, want ErrStopped", err)
		}
	})
}

// emptyReads mimics a USB serial device that vanished: reads return
// nothing, forever.
type emptyReads struct{}

func (emptyReads) Read([]byte) (int, error)    { return 0, nil }
func (emptyReads) Write(b []byte) (int, error) { return len(b), nil }
func (emptyReads) Close() error                { return nil }

func TestEmptyReadsReconnectInsteadOfSpinning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		dials := 0
		d := it100.DialerFunc(func(context.Context) (io.ReadWriteCloser, error) {
			mu.Lock()
			defer mu.Unlock()
			dials++
			return emptyReads{}, nil
		})
		start(t, d)
		time.Sleep(4 * time.Second)
		mu.Lock()
		defer mu.Unlock()
		// Dials at 0s, 1s and 3s: each session ends at once with
		// io.ErrNoProgress, and the client backs off.
		if dials != 3 {
			t.Errorf("%d dials in 4s, want 3", dials)
		}
	})
}

func TestPressKeysSendsBreaks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sim := it100test.New()
		c, _ := start(t, sim)
		sim.ClearReceived()

		if err := c.PressKeys(t.Context(), "*1"); err != nil {
			t.Fatal(err)
		}
		want := []protocol.Message{
			protocol.KeyPressed{Key: '*'}, protocol.KeyPressed{Key: '^'},
			protocol.KeyPressed{Key: '1'}, protocol.KeyPressed{Key: '^'},
		}
		if got := sim.Received(); !slices.Equal(got, want) {
			t.Errorf("sent %v, want %v", got, want)
		}

		if err := c.PressKeys(t.Context(), "1x"); err == nil {
			t.Error("PressKeys accepted an invalid key")
		}

		sim.ClearReceived()
		start := time.Now()
		if err := c.LongPress(t.Context(), it100.KeyFire); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(start); d != it100.LongPressDuration {
			t.Errorf("held for %v, want %v", d, it100.LongPressDuration)
		}
		if got := len(sim.Received()); got != 2 {
			t.Errorf("long press sent %d messages, want 2", got)
		}
	})
}

func TestAccessCodePadding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sim := it100test.New()
		c, _ := start(t, sim)
		ctx := t.Context()

		for _, code := range []string{"123", "12345", "1234567", "12a4"} {
			if err := c.Disarm(ctx, 1, code); err == nil {
				t.Errorf("Disarm accepted code %q", code)
			}
		}
		sim.ClearReceived()
		if err := c.ArmWithCode(ctx, 1, "1234"); err != nil {
			t.Fatal(err)
		}
		if err := c.Disarm(ctx, 1, "123456"); err != nil {
			t.Fatal(err)
		}
		want := []protocol.Message{
			protocol.PartitionArmWithCode{Partition: 1, AccessCode: "123400"},
			protocol.PartitionDisarm{Partition: 1, AccessCode: "123456"},
		}
		if got := sim.Received(); !slices.Equal(got, want) {
			t.Errorf("sent %v, want %v", got, want)
		}
	})
}

func TestSilentModuleReconnects(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sim := it100test.New()
		c, rec := start(t, sim)

		// Idle but answering polls: the session stays up.
		time.Sleep(time.Hour)
		if !c.Connected() || sim.Dials() != 1 {
			t.Fatalf("idle session: connected=%v, dials=%d", c.Connected(), sim.Dials())
		}

		// The module goes silent with the connection still open.
		sim.SetUnresponsive(true)
		time.Sleep(40 * time.Second) // 30s of silence, then three polls of 2s
		if c.Connected() {
			t.Error("still connected to a silent IT-100")
		}

		// Once it answers again, the client reconnects and asks for status.
		sim.ClearReceived()
		sim.SetUnresponsive(false)
		time.Sleep(3 * time.Minute)
		if !c.Connected() || !slices.Contains(sim.Received(), protocol.Message(protocol.StatusRequest{})) {
			t.Error("didn't recover after the IT-100 came back")
		}
		if !slices.Equal(rec.states, []bool{true, false, true}) {
			t.Errorf("states = %v", rec.states)
		}
	})
}

func TestEventsKeepSessionAliveWithoutAcks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sim := it100test.New()
		c, _ := start(t, sim)
		// Commands go unanswered but events still arrive: reconnecting
		// would lose the events.
		sim.SetUnresponsive(true)
		for i := range 20 {
			go c.RequestStatus(t.Context())
			time.Sleep(time.Second)
			sim.Send(protocol.ZoneOpen{Zone: i%64 + 1})
			time.Sleep(2 * time.Second)
		}
		if !c.Connected() || sim.Dials() != 1 {
			t.Errorf("connected=%v, dials=%d", c.Connected(), sim.Dials())
		}
	})
}

// keysReceived returns the keys the Sim got, in order.
func keysReceived(sim *it100test.Sim) string {
	var b []byte
	for _, m := range sim.Received() {
		if k, ok := m.(protocol.KeyPressed); ok {
			b = append(b, k.Key)
		}
	}
	return string(b)
}

func TestCancelledPressReleasesKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sim := it100test.New()
		c, _ := start(t, sim, it100.WithVirtualKeypad(true))
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		if err := c.LongPress(ctx, 'a'); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("LongPress = %v", err)
		}
		if got := keysReceived(sim); got != "a^" {
			t.Errorf("keys = %q, want the key released", got)
		}

		// A press that is already cancelled sends nothing.
		sim.ClearReceived()
		if err := c.PressKeys(ctx, "12"); err == nil {
			t.Error("PressKeys with an ended context succeeded")
		}
		if got := keysReceived(sim); got != "" {
			t.Errorf("keys = %q, want none", got)
		}
	})
}

func TestKeySequencesDontMix(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sim := it100test.New()
		c, _ := start(t, sim, it100.WithVirtualKeypad(true))
		var wg sync.WaitGroup
		for _, keys := range []string{"1111", "2222"} {
			wg.Go(func() {
				if err := c.PressKeys(t.Context(), keys); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		const a, b = "1^1^1^1^", "2^2^2^2^"
		if got := keysReceived(sim); got != a+b && got != b+a {
			t.Errorf("keys = %q", got)
		}
	})
}
