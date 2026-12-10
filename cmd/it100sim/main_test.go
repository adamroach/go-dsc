package main

import (
	"bufio"
	"context"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/adamroach/go-dsc/internal/config"
	"github.com/adamroach/go-dsc/internal/daemon"
	"github.com/adamroach/go-dsc/panel"
)

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// start runs the simulator and dscd connected to it over TCP, and returns
// dscd's panel and a control connection.
func start(t *testing.T) (*panel.Panel, *bufio.ReadWriter, *syncBuf) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	o := &options{
		listen: freeAddr(t), control: freeAddr(t), code: "5678",
		labels: map[string]string{"3": "Back Door"},
	}
	stderr := &syncBuf{}
	go run(ctx, o, strings.NewReader(""), stderr)

	cfg := &config.Config{
		TCP:   config.TCP{Address: o.listen},
		Log:   config.Log{Level: "info", Format: "json"},
		Hooks: config.Hooks{MaxConcurrent: 1},
	}
	for range 100 { // until the simulator listens
		if c, derr := net.Dial("tcp", o.listen); derr == nil {
			c.Close()
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	d, err := daemon.New(cfg, daemon.Options{})
	if err != nil {
		t.Fatal(err)
	}
	go d.Run(ctx)
	waitFor(t, "status report", func() bool { z, _ := d.Panel().Zone(64); return z.Seen })

	c, err := net.Dial("tcp", o.control)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return d.Panel(), bufio.NewReadWriter(bufio.NewReader(c), bufio.NewWriter(c)), stderr
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 300 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func control(t *testing.T, rw *bufio.ReadWriter, line string) string {
	t.Helper()
	rw.WriteString(line + "\n")
	rw.Flush()
	out, err := rw.ReadString('\n')
	if err != nil {
		t.Fatalf("%s: %v", line, err)
	}
	return strings.TrimSpace(out)
}

func TestSimulator(t *testing.T) {
	p, rw, stderr := start(t)

	if z, _ := p.Zone(3); z.Name != "Back Door" {
		t.Errorf("zone 3 name = %q (label not served)", z.Name)
	}
	if out := control(t, rw, "open 3 5"); out != "ok" {
		t.Fatalf("open: %s", out)
	}
	waitFor(t, "zones open", func() bool {
		a, _ := p.Zone(3)
		b, _ := p.Zone(5)
		pt, _ := p.Partition(1)
		return a.Open && b.Open && !pt.Ready
	})
	control(t, rw, "close 3 5")
	waitFor(t, "zones closed", func() bool { pt, _ := p.Partition(1); return pt.Ready })

	control(t, rw, "trouble ac")
	waitFor(t, "AC trouble", func() bool { return p.Snapshot().Troubles.PanelAC })
	control(t, rw, "trouble ac off")
	waitFor(t, "AC restored", func() bool { return !p.Snapshot().Troubles.PanelAC })

	control(t, rw, "alarm 7")
	waitFor(t, "alarm", func() bool { z, _ := p.Zone(7); pt, _ := p.Partition(1); return z.Alarm && pt.Alarm })

	control(t, rw, "lcd Hello there")
	waitFor(t, "LCD", func() bool { return strings.HasPrefix(p.Snapshot().Keypad.LCD[0], "Hello there") })

	control(t, rw, "send 6571") // Entry Delay in Progress, partition 1
	waitFor(t, "entry delay", func() bool { pt, _ := p.Partition(1); return pt.EntryDelay })
	for _, bad := range []string{"open 65", "open", "trouble flood", "mute maybe", "code 12", "send 99", "frobnicate", "lcd " + strings.Repeat("x", 33)} {
		if out := control(t, rw, bad); !strings.HasPrefix(out, "error:") {
			t.Errorf("%q: %s", bad, out)
		}
	}
	if out := control(t, rw, "help"); !strings.Contains(out, "Commands") {
		t.Errorf("help: %s", out)
	}
	if !strings.Contains(stderr.String(), "<- ") || strings.Contains(stderr.String(), "5678") {
		t.Errorf("log should show received commands without the code:\n%s", stderr.String())
	}
}

func TestDrop(t *testing.T) {
	p, rw, _ := start(t)
	control(t, rw, "drop")
	// dscd reconnects (after its 1s backoff) and sees the zone opened
	// while it was away in the status report.
	control(t, rw, "open 9") // may race the reconnect; state is kept either way
	waitFor(t, "zone 9 open after reconnect", func() bool { z, _ := p.Zone(9); return z.Open })
}

// syncBuf is a goroutine-safe log buffer.
type syncBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
