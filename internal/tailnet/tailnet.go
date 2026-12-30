// Package tailnet makes dscd a device in a Tailscale network and serves its
// HTTP API there, or on the internet through Tailscale Funnel. It is the
// only package that imports Tailscale.
//
// Nothing that goes wrong here may disturb the rest of the daemon, so
// failures are logged and retried.
package tailnet

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/adamroach/go-dsc/internal/config"
	"go.uber.org/zap"
	"tailscale.com/client/local"
	"tailscale.com/envknob"
	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tsnet"
)

// Retry delays after a failure. They double up to maxRetry, which bounds
// the wait after someone fixes a setting in the admin console.
const (
	minRetry = 5 * time.Second
	maxRetry = 2 * time.Minute
)

// Options configures a Server.
type Options struct {
	Config config.Tailscale
	Log    *zap.Logger
	// Serve serves HTTP on a listener that already does TLS, until ctx is
	// done. Source is this package's.
	Serve func(ctx context.Context, ln net.Listener) error
}

// Server serves on the tailnet.
type Server struct {
	opts Options
	log  *zap.Logger
	// newNode makes the Tailscale device; tests replace it.
	newNode func() node
}

// node is one run of the Tailscale device.
type node interface {
	// up connects, waiting for sign-in if needed.
	up(ctx context.Context) (*ipnstate.Status, error)
	listen() (net.Listener, error)
	close()
}

// New returns a server. Call Run to start it.
func New(opts Options) *Server {
	if opts.Log == nil {
		opts.Log = zap.NewNop()
	}
	s := &Server{opts: opts, log: opts.Log}
	s.newNode = func() node { return newTSNode(opts.Config, opts.Log) }
	return s
}

// Run serves until ctx is done. It only ever returns nil.
func (s *Server) Run(ctx context.Context) error {
	if !s.opts.Config.LogUpload {
		envknob.SetNoLogsNoSupport()
	}
	delay := minRetry
	for {
		served, err := s.session(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if served {
			delay = minRetry
		}
		s.log.Warn("not reachable over Tailscale; will retry", zap.Error(err), zap.Duration("retry_in", delay))
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(delay):
		}
		delay = min(2*delay, maxRetry)
	}
}

// session runs the device until something fails, and reports whether it got
// as far as serving.
func (s *Server) session(ctx context.Context) (served bool, err error) {
	s.log.Info("connecting to Tailscale")
	n := s.newNode()
	defer n.close()
	st, err := n.up(ctx)
	if err != nil {
		return false, err
	}
	if err := check(st, s.opts.Config.Funnel); err != nil {
		return false, err
	}

	// listen takes no context. If it hangs, n.close ends it.
	type result struct {
		ln  net.Listener
		err error
	}
	c := make(chan result, 1)
	go func() {
		ln, err := n.listen()
		c <- result{ln, err}
	}()
	var ln net.Listener
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case r := <-c:
		if r.err != nil {
			return false, r.err
		}
		ln = r.ln
	}
	defer ln.Close()
	s.log.Info("reachable over Tailscale", zap.String("url", address(st, s.opts.Config.Port)),
		zap.Bool("public", s.opts.Config.Funnel))
	if err := s.opts.Serve(ctx, ln); err != nil {
		return true, err
	}
	return true, errors.New("the listener closed")
}

func address(st *ipnstate.Status, port int) string {
	host := st.CertDomains[0]
	if port != 443 {
		host = net.JoinHostPort(host, strconv.Itoa(port))
	}
	return "https://" + host + "/"
}

// check reports the settings missing from the tailnet, which only its owner
// can change, in words that say what to do.
func check(st *ipnstate.Status, funnel bool) error {
	if st.CurrentTailnet == nil || !st.CurrentTailnet.MagicDNSEnabled {
		return errors.New("MagicDNS is off: turn it on at https://login.tailscale.com/admin/dns")
	}
	if len(st.CertDomains) == 0 {
		return errors.New("HTTPS certificates are off: turn them on at https://login.tailscale.com/admin/dns")
	}
	if funnel {
		if err := ipn.NodeCanFunnel(st.Self); err != nil {
			return fmt.Errorf("Funnel isn't allowed for this device: open https://login.tailscale.com/admin/acls, "+
				"expand Funnel and select Add Funnel to policy (%w)", err)
		}
	}
	return nil
}

// Source returns the caller's address for a connection that came from the
// internet through Funnel, and false for one from the tailnet. The
// connection's own address is that of Tailscale's relay.
func Source(c net.Conn) (addr string, public bool) {
	if t, ok := c.(*tls.Conn); ok {
		c = t.NetConn()
	}
	if f, ok := c.(*ipn.FunnelConn); ok {
		return f.Src.String(), true
	}
	return "", false
}

// tsNode is the real node.
type tsNode struct {
	cfg  config.Tailscale
	log  *zap.Logger
	srv  *tsnet.Server
	stop context.CancelFunc // ends watch
}

func newTSNode(cfg config.Tailscale, log *zap.Logger) *tsNode {
	debug := log.WithOptions(zap.AddCallerSkip(1)).Sugar().Debugf
	n := &tsNode{cfg: cfg, log: log, srv: &tsnet.Server{
		Dir: cfg.StateDir, Hostname: cfg.Hostname,
		// watch reports what matters; tsnet repeats the sign-in link every
		// few seconds, and only until the first sign-in.
		UserLogf: debug,
	}}
	if cfg.AuthKeyFile != "" {
		// A used key may well have been deleted, and then isn't needed.
		if b, err := os.ReadFile(cfg.AuthKeyFile); err != nil {
			log.Warn("can't read tailscale.auth_key_file", zap.Error(err))
		} else {
			n.srv.AuthKey = strings.TrimSpace(string(b))
		}
	}
	return n
}

func (n *tsNode) up(ctx context.Context) (*ipnstate.Status, error) {
	lc, err := n.srv.LocalClient() // starts the device
	if err != nil {
		return nil, err
	}
	watch, stop := context.WithCancel(ctx)
	n.stop = stop
	go n.watch(watch, lc)
	return n.srv.Up(ctx)
}

func (n *tsNode) listen() (net.Listener, error) {
	addr := ":" + strconv.Itoa(n.cfg.Port)
	if n.cfg.Funnel {
		return n.srv.ListenFunnel("tcp", addr)
	}
	return n.srv.ListenTLS("tcp", addr)
}

func (n *tsNode) close() {
	if n.stop != nil {
		n.stop()
	}
	n.srv.Close()
}

// watch logs sign-in links, at the first start and whenever the device's
// key expires, until ctx is done.
func (n *tsNode) watch(ctx context.Context, lc *local.Client) {
	var w watchState
	for ctx.Err() == nil {
		err := n.watchBus(ctx, lc, &w)
		if ctx.Err() != nil {
			return
		}
		n.log.Debug("Tailscale status watch ended; restarting it", zap.Error(err))
		select {
		case <-ctx.Done():
		case <-time.After(minRetry):
		}
	}
}

// watchState is what watch remembers between notifications.
type watchState struct {
	running bool   // has been connected since the last sign-in request
	link    string // the last sign-in link logged
	state   ipn.State
}

func (n *tsNode) watchBus(ctx context.Context, lc *local.Client, w *watchState) error {
	bus, err := lc.WatchIPNBus(ctx, ipn.NotifyInitialState)
	if err != nil {
		return err
	}
	defer bus.Close()
	for {
		m, err := bus.Next()
		if err != nil {
			return err
		}
		if m.State != nil && *m.State != w.state {
			w.state = *m.State
			switch w.state {
			case ipn.Running:
				w.running = true
			case ipn.NeedsMachineAuth:
				n.log.Warn("this device waits for approval at https://login.tailscale.com/admin/machines")
			case ipn.NeedsLogin:
				if w.running {
					// tsnet only asks for a link when it starts.
					w.running = false
					n.log.Warn("signed out of Tailscale; the device key expired, or the device was removed")
					if err := lc.StartLoginInteractive(ctx); err != nil {
						n.log.Warn("can't get a Tailscale sign-in link", zap.Error(err))
					}
				}
			}
		}
		if m.BrowseToURL != nil && *m.BrowseToURL != "" && *m.BrowseToURL != w.link {
			w.link = *m.BrowseToURL
			n.log.Warn("sign in to Tailscale to make dscd reachable: open the link", zap.String("url", w.link))
		}
	}
}
