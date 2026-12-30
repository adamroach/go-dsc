package tailnet

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/adamroach/go-dsc/internal/config"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"tailscale.com/derp/derpserver"
	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/net/netns"
	"tailscale.com/net/stun/stuntest"
	"tailscale.com/tailcfg"
	"tailscale.com/tailcfg/nodecap"
	"tailscale.com/tstest/integration/testcontrol"
	"tailscale.com/types/key"
	"tailscale.com/types/nettype"
)

func status(caps ...nodecap.Cap) *ipnstate.Status {
	m := tailcfg.NodeCapMap{}
	for _, c := range caps {
		m[c] = nil
	}
	return &ipnstate.Status{
		CurrentTailnet: &ipnstate.TailnetStatus{MagicDNSEnabled: true},
		CertDomains:    []string{"dscd.example.ts.net"},
		Self:           &ipnstate.PeerStatus{CapMap: m},
	}
}

func TestCheck(t *testing.T) {
	noDNS, noHTTPS := status(), status()
	noDNS.CurrentTailnet.MagicDNSEnabled = false
	noHTTPS.CertDomains = nil
	for _, tc := range []struct {
		name   string
		st     *ipnstate.Status
		funnel bool
		want   string // "" for no error
	}{
		{"private", status(), false, ""},
		{"public", status(nodecap.HTTPS, nodecap.Funnel), true, ""},
		{"no MagicDNS", noDNS, false, "MagicDNS is off"},
		{"no HTTPS", noHTTPS, false, "HTTPS certificates are off"},
		{"no Funnel", status(nodecap.HTTPS), true, "Add Funnel to policy"},
	} {
		err := check(tc.st, tc.funnel)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}
	if got := address(status(), 443); got != "https://dscd.example.ts.net/" {
		t.Errorf("address = %s", got)
	}
	if got := address(status(), 8443); got != "https://dscd.example.ts.net:8443/" {
		t.Errorf("address = %s", got)
	}
}

func TestSource(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	src := netip.MustParseAddrPort("203.0.113.9:4321")
	if addr, public := Source(tls.Server(&ipn.FunnelConn{Conn: a, Src: src}, nil)); addr != src.String() || !public {
		t.Errorf("Funnel connection: %q %v", addr, public)
	}
	if addr, public := Source(tls.Server(a, nil)); addr != "" || public {
		t.Errorf("tailnet connection: %q %v", addr, public)
	}
}

// fakeNode fails, hangs or works.
type fakeNode struct {
	upErr  error
	hang   bool // in listen, until closed
	closed chan struct{}
}

func (n *fakeNode) up(context.Context) (*ipnstate.Status, error) { return status(), n.upErr }

func (n *fakeNode) listen() (net.Listener, error) {
	if n.hang {
		<-n.closed
		return nil, net.ErrClosed
	}
	return fakeListener{}, nil
}

func (n *fakeNode) close() { close(n.closed) }

type fakeListener struct{ net.Listener }

func (fakeListener) Close() error { return nil }

func TestRunRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		serves := 0
		s := New(Options{
			Config: config.Tailscale{Port: 443},
			Serve: func(ctx context.Context, _ net.Listener) error {
				if serves++; serves == 1 {
					return errors.New("broken")
				}
				<-ctx.Done()
				return nil
			},
		})
		start := time.Now()
		var starts []time.Duration
		var nodes []*fakeNode
		s.newNode = func() node {
			starts = append(starts, time.Since(start))
			n := &fakeNode{closed: make(chan struct{})}
			if len(nodes) < 2 {
				n.upErr = errors.New("no network")
			}
			nodes = append(nodes, n)
			return n
		}
		done := make(chan error, 1)
		go func() { done <- s.Run(ctx) }()
		time.Sleep(time.Hour)
		synctest.Wait()
		// Two failures, then one that served, which resets the delay.
		want := []time.Duration{0, 5 * time.Second, 15 * time.Second, 20 * time.Second}
		if len(starts) != len(want) {
			t.Fatalf("started at %v, want %v", starts, want)
		}
		for i := range want {
			if starts[i] != want[i] {
				t.Errorf("started at %v, want %v", starts, want)
				break
			}
		}
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run = %v", err)
		}
		for i, n := range nodes {
			select {
			case <-n.closed:
			default:
				t.Errorf("node %d left open", i)
			}
		}
	})
}

func TestRunStopsWhileListening(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		s := New(Options{Config: config.Tailscale{Port: 443}})
		s.newNode = func() node { return &fakeNode{hang: true, closed: make(chan struct{})} }
		done := make(chan error, 1)
		go func() { done <- s.Run(ctx) }()
		synctest.Wait()
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run = %v", err)
		}
	})
}

// relay runs a DERP relay and STUN server on this machine, which a device
// needs before it calls itself connected.
func relay(t *testing.T) *tailcfg.DERPMap {
	d := derpserver.New(key.NewNode(), func(string, ...any) {})
	srv := httptest.NewUnstartedServer(derpserver.Handler(d))
	// DERP takes over HTTP/1.1 connections.
	srv.Config.TLSNextProto = map[string]func(*http.Server, *tls.Conn, http.Handler){}
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	stun, stopSTUN := stuntest.ServeWithPacketListener(t, nettype.Std{})
	t.Cleanup(func() {
		srv.CloseClientConnections()
		srv.Close()
		d.Close()
		stopSTUN()
	})
	return &tailcfg.DERPMap{Regions: map[tailcfg.DERPRegionID]*tailcfg.DERPRegion{1: {
		RegionID: 1, RegionCode: "test",
		Nodes: []*tailcfg.DERPNode{{
			Name: "t1", RegionID: 1, HostName: "127.0.0.1", IPv4: "127.0.0.1", IPv6: "none",
			STUNPort: stun.Port, STUNTestIP: "127.0.0.1",
			DERPPort: srv.Listener.Addr().(*net.TCPAddr).Port, InsecureForTests: true,
		}},
	}}}
}

// TestSignIn runs the real library against Tailscale's test control server:
// the first sign-in, the settings check, and a key that expires later.
func TestSignIn(t *testing.T) {
	netns.SetEnabled(false)
	t.Cleanup(func() { netns.SetEnabled(true) })
	control := &testcontrol.Server{
		RequireAuth:    true,
		DERPMap:        relay(t),
		DNSConfig:      &tailcfg.DNSConfig{Proxied: true},
		MagicDNSDomain: "tail-scale.ts.net",
		Logf:           func(string, ...any) {},
	}
	control.HTTPTestServer = httptest.NewServer(control)
	t.Cleanup(control.HTTPTestServer.Close)

	core, logs := observer.New(zap.InfoLevel)
	n := newTSNode(config.Tailscale{Hostname: "dscd", Port: 443, StateDir: filepath.Join(t.TempDir(), "ts")}, zap.New(core))
	n.srv.ControlURL = control.HTTPTestServer.URL
	t.Cleanup(n.close)

	links := func() (out []string) {
		for _, e := range logs.FilterMessageSnippet("open the link").All() {
			out = append(out, e.ContextMap()["url"].(string))
		}
		return out
	}
	waitFor := func(what string, f func() bool) {
		t.Helper()
		for range 1500 {
			if f() {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s; log: %v", what, logs.All())
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	type result struct {
		st  *ipnstate.Status
		err error
	}
	c := make(chan result, 1)
	go func() {
		st, err := n.up(ctx)
		c <- result{st, err}
	}()
	waitFor("a sign-in link", func() bool { return len(links()) == 1 })
	if !control.CompleteAuth(links()[0]) {
		t.Fatalf("link %s isn't the control server's", links()[0])
	}
	r := <-c
	if r.err != nil {
		t.Fatal(r.err)
	}
	if err := check(r.st, false); err != nil {
		t.Errorf("check: %v", err)
	}

	control.SetExpireAllNodes(true)
	waitFor("the sign-out", func() bool { return logs.FilterMessageSnippet("signed out of Tailscale").Len() == 1 })
	// The test server would call the replacement key expired too.
	control.SetExpireAllNodes(false)
	waitFor("a second sign-in link", func() bool { return len(links()) == 2 })
	if !control.CompleteAuth(links()[1]) {
		t.Fatalf("link %s isn't the control server's", links()[1])
	}
	if _, err := n.srv.Up(ctx); err != nil {
		t.Errorf("after signing in again: %v", err)
	}
}
