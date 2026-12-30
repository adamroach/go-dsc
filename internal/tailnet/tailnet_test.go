package tailnet

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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
		t.Run(tc.name, func(t *testing.T) {
			err := check(tc.st, tc.funnel)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("%v, want %q", err, tc.want)
			}
		})
	}
}

func TestAddress(t *testing.T) {
	if got := address(status(), 443); got != "https://dscd.example.ts.net/" {
		t.Errorf("address = %s", got)
	}
	if got := address(status(), 8443); got != "https://dscd.example.ts.net:8443/" {
		t.Errorf("address = %s", got)
	}
}

// connListener returns one connection.
type connListener struct {
	net.Listener
	conn net.Conn
}

func (l connListener) Accept() (net.Conn, error) { return l.conn, nil }

func TestFunnelListener(t *testing.T) {
	certs := httptest.NewUnstartedServer(nil)
	certs.StartTLS()
	defer certs.Close()
	src := netip.MustParseAddrPort("203.0.113.9:4321")

	for _, public := range []bool{true, false} {
		t.Run(fmt.Sprintf("public=%v", public), func(t *testing.T) {
			client, inner := net.Pipe()
			defer client.Close()
			defer inner.Close()
			want := inner.RemoteAddr().String()
			if public {
				inner = &ipn.FunnelConn{Conn: inner, Src: src}
				want = src.String()
			}
			ln := funnelListener{connListener{conn: tls.Server(inner, certs.TLS)}, certs.TLS}
			c, err := ln.Accept()
			if err != nil {
				t.Fatal(err)
			}
			if got := c.RemoteAddr().String(); got != want {
				t.Errorf("RemoteAddr = %s, want %s", got, want)
			}
			if got := Public(c); got != public {
				t.Errorf("Public = %v", got)
			}
			// net/http only sets Request.TLS for a *tls.Conn.
			server, ok := c.(*tls.Conn)
			if !ok {
				t.Fatalf("accepted a %T", c)
			}
			go tls.Client(client, &tls.Config{InsecureSkipVerify: true}).HandshakeContext(t.Context())
			if err := server.HandshakeContext(t.Context()); err != nil {
				t.Errorf("handshake: %v", err)
			}
		})
	}
}

// fakeNode is a device whose state the test sets.
type fakeNode struct {
	upErr  error
	hang   bool // in listen, even after close
	closed atomic.Bool
	logins atomic.Int32

	mu sync.Mutex
	st ipnstate.Status
}

func newFakeNode() *fakeNode {
	n := &fakeNode{st: *status()}
	n.st.BackendState = ipn.Running.String()
	return n
}

func (n *fakeNode) set(f func(*ipnstate.Status)) {
	n.mu.Lock()
	defer n.mu.Unlock()
	f(&n.st)
}

func (n *fakeNode) start() error { return nil }

func (n *fakeNode) up(ctx context.Context) (*ipnstate.Status, error) {
	if n.upErr != nil {
		return nil, n.upErr
	}
	for {
		st, _ := n.status(ctx)
		if st.BackendState == ipn.Running.String() {
			return st, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func (n *fakeNode) status(context.Context) (*ipnstate.Status, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	st := n.st
	return &st, nil
}

func (n *fakeNode) login(context.Context) error { n.logins.Add(1); return nil }

func (n *fakeNode) listen() (net.Listener, error) {
	if n.hang {
		select {}
	}
	return fakeListener{}, nil
}

func (n *fakeNode) close() { n.closed.Store(true) }

type fakeListener struct{ net.Listener }

func (fakeListener) Close() error { return nil }

// run runs a server on nodes, one per session, until the test's end, in a
// synctest bubble. serve may be nil.
func run(t *testing.T, serve func(context.Context) error, nodes ...*fakeNode) (logs *observer.ObservedLogs, stop func()) {
	t.Helper()
	core, logs := observer.New(zap.InfoLevel)
	s := New(Options{
		Config: config.Tailscale{Port: 443}, Log: zap.New(core),
		Serve: func(ctx context.Context, _ net.Listener) error {
			if serve != nil {
				return serve(ctx)
			}
			<-ctx.Done()
			return nil
		},
	})
	next := 0
	s.newNode = func() node {
		n := nodes[next]
		next++
		return n
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	return logs, func() {
		t.Helper()
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run = %v", err)
		}
		for i, n := range nodes {
			if !n.closed.Load() {
				t.Errorf("node %d left open", i)
			}
		}
	}
}

func TestRunRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		nodes := []*fakeNode{newFakeNode(), newFakeNode(), newFakeNode(), newFakeNode()}
		nodes[0].upErr = errors.New("no network")
		nodes[1].upErr = nodes[0].upErr
		serves := 0
		start := time.Now()
		logs, stop := run(t, func(ctx context.Context) error {
			if serves++; serves == 1 {
				return errors.New("broken")
			}
			<-ctx.Done()
			return nil
		}, nodes...)
		time.Sleep(time.Hour)
		synctest.Wait()
		var starts []time.Duration
		for _, e := range logs.FilterMessage("connecting to Tailscale").All() {
			starts = append(starts, e.Time.Sub(start))
		}
		// Two failures, then one that served, which resets the delay.
		want := []time.Duration{0, 5 * time.Second, 15 * time.Second, 20 * time.Second}
		if !slices.Equal(starts, want) {
			t.Errorf("started at %v, want %v", starts, want)
		}
		stop()
	})
}

func TestRunReconnectsOnRename(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		nodes := []*fakeNode{newFakeNode(), newFakeNode()}
		rename := func(st *ipnstate.Status) { st.CertDomains = []string{"alarm.example.ts.net"} }
		nodes[1].set(rename)
		logs, stop := run(t, nil, nodes...)
		time.Sleep(time.Hour)
		// Not a rename: the domains are unknown while signed out.
		nodes[0].set(func(st *ipnstate.Status) { st.CertDomains = nil })
		time.Sleep(time.Hour)
		if nodes[0].closed.Load() {
			t.Error("reconnected without a rename")
		}
		nodes[0].set(rename)
		time.Sleep(time.Minute)
		var urls []string
		for _, e := range logs.FilterMessage("reachable over Tailscale").All() {
			urls = append(urls, e.ContextMap()["url"].(string))
		}
		if want := []string{"https://dscd.example.ts.net/", "https://alarm.example.ts.net/"}; !slices.Equal(urls, want) {
			t.Errorf("served at %v, want %v", urls, want)
		}
		if w := logs.FilterMessageSnippet("will retry").All(); len(w) != 1 ||
			!strings.Contains(w[0].ContextMap()["error"].(string), "address changed") {
			t.Errorf("warnings: %v", w)
		}
		stop()
	})
}

func TestSignInLinks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newFakeNode()
		signedOut := func(url string) func(*ipnstate.Status) {
			return func(st *ipnstate.Status) { st.BackendState, st.AuthURL = ipn.NeedsLogin.String(), url }
		}
		// tsnet doesn't always get a link itself, as after a restart with an
		// expired key.
		n.set(signedOut(""))
		logs, stop := run(t, nil, n)
		time.Sleep(12 * time.Second)
		if got := n.logins.Load(); got != 1 {
			t.Errorf("asked for a link %d times, want 1", got)
		}
		time.Sleep(time.Minute)
		if got := n.logins.Load(); got != 2 {
			t.Errorf("asked for a link %d times after a minute, want 2", got)
		}
		n.set(signedOut("https://login.example/1"))
		time.Sleep(time.Hour)
		n.set(func(st *ipnstate.Status) { st.BackendState, st.AuthURL = ipn.Running.String(), "" })
		time.Sleep(time.Hour)
		n.set(signedOut("https://login.example/2"))
		time.Sleep(time.Hour)
		if got := n.logins.Load(); got != 2 {
			t.Errorf("asked for a link %d times, though it had one", got-2)
		}
		if got, want := links(logs), []string{"https://login.example/1", "https://login.example/2"}; !slices.Equal(got, want) {
			t.Errorf("logged links %v, want %v", got, want)
		}
		if got := logs.FilterMessageSnippet("signed out of Tailscale").Len(); got != 1 {
			t.Errorf("%d sign-outs logged, want 1", got)
		}
		stop()
	})
}

// links returns the sign-in links logged.
func links(logs *observer.ObservedLogs) []string {
	var out []string
	for _, e := range logs.FilterMessageSnippet("open the link").All() {
		out = append(out, e.ContextMap()["url"].(string))
	}
	return out
}

// Not in a bubble: like tsnet's, the hung listen is left behind.
func TestRunStopsWhileListening(t *testing.T) {
	n := newFakeNode()
	n.hang = true
	_, stop := run(t, nil, n)
	time.Sleep(20 * time.Millisecond)
	stop()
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
// the first sign-in, a key that expires, and a restart before signing in
// again.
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
	cfg := config.Tailscale{Hostname: "dscd", Port: 443, StateDir: filepath.Join(t.TempDir(), "ts")}

	start := func() (*observer.ObservedLogs, func()) {
		core, logs := observer.New(zap.InfoLevel)
		s := New(Options{Config: cfg, Log: zap.New(core), Serve: func(ctx context.Context, _ net.Listener) error {
			<-ctx.Done()
			return nil
		}})
		s.poll = 250 * time.Millisecond
		s.newNode = func() node {
			n := newTSNode(cfg, s.log)
			n.srv.ControlURL = control.HTTPTestServer.URL
			return n
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); s.Run(ctx) }()
		stop := sync.OnceFunc(func() { cancel(); <-done })
		t.Cleanup(stop)
		return logs, stop
	}
	waitFor := func(logs *observer.ObservedLogs, what string, f func() bool) {
		t.Helper()
		for range 1500 {
			if f() {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s; log: %v", what, logs.All())
	}

	logs, stop := start()
	waitFor(logs, "a sign-in link", func() bool { return len(links(logs)) == 1 })
	if !control.CompleteAuth(links(logs)[0]) {
		t.Fatalf("link %s isn't the control server's", links(logs)[0])
	}
	waitFor(logs, "serving", func() bool { return logs.FilterMessage("reachable over Tailscale").Len() == 1 })
	time.Sleep(500 * time.Millisecond) // let watch see it running

	// Expire the key, long ago: the test server thinks it is 2020.
	old := control.AllNodes()[0].Key
	setExpiry := func(when time.Time, match func(key.NodePublic) bool) {
		for _, n := range control.AllNodes() {
			if match(n.Key) {
				n.KeyExpiry = when
				control.UpdateNode(n)
			}
		}
	}
	setExpiry(time.Date(2019, 1, 1, 0, 0, 0, 0, time.UTC), func(k key.NodePublic) bool { return k == old })
	waitFor(logs, "the sign-out", func() bool { return logs.FilterMessageSnippet("signed out of Tailscale").Len() == 1 })
	waitFor(logs, "a second sign-in link", func() bool { return len(links(logs)) == 2 })
	stop()

	logs, _ = start()
	waitFor(logs, "a sign-in link after a restart", func() bool { return len(links(logs)) == 1 })
	// The test server copied the old key's expiry to its replacement.
	setExpiry(time.Time{}, func(k key.NodePublic) bool { return k != old })
	if !control.CompleteAuth(links(logs)[0]) {
		t.Fatalf("link %s isn't the control server's", links(logs)[0])
	}
	waitFor(logs, "serving again", func() bool { return logs.FilterMessage("reachable over Tailscale").Len() == 1 })
}
