// Package tailnet makes dscd a device in a Tailscale network and serves its
// HTTP API there, or on the internet through Tailscale Funnel. It is the
// only package that imports Tailscale.
//
// Nothing that goes wrong here may disturb the rest of the daemon, so
// failures are logged and retried.
package tailnet

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/adamroach/go-dsc/internal/config"
	"go.uber.org/zap"
	"tailscale.com/envknob"
	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
)

const (
	// Retry delays after a failure. They double up to maxRetry, which
	// bounds the wait after someone fixes a setting in the admin console.
	minRetry = 5 * time.Second
	maxRetry = 2 * time.Minute

	// pollInterval is how often to look at the device's state.
	pollInterval = 5 * time.Second
	// A device that has waited to sign in for linkGrace polls without
	// getting a link asks for one, and again every linkRetry polls.
	linkGrace = 2
	linkRetry = 12
)

// Options configures a Server.
type Options struct {
	Config config.Tailscale
	Log    *zap.Logger
	// Serve serves HTTP on ln, which already does TLS, until ctx is done.
	// Public tells ln's connections from the internet from the others.
	Serve func(ctx context.Context, ln net.Listener) error
}

// Server serves on the tailnet.
type Server struct {
	opts Options
	log  *zap.Logger
	// newNode makes the Tailscale device, and poll is how often to check
	// it; tests replace them.
	newNode func() node
	poll    time.Duration
}

// node is one run of the Tailscale device.
type node interface {
	// start starts the device; the other methods need it.
	start() error
	// up waits until the device is connected, and so signed in.
	up(ctx context.Context) (*ipnstate.Status, error)
	status(ctx context.Context) (*ipnstate.Status, error)
	// login asks for a sign-in link, which then appears in status.
	login(ctx context.Context) error
	listen() (net.Listener, error)
	close()
}

// New returns a server. Call Run to start it.
func New(opts Options) *Server {
	if opts.Log == nil {
		opts.Log = zap.NewNop()
	}
	return &Server{
		opts: opts, log: opts.Log, poll: pollInterval,
		newNode: func() node { return newTSNode(opts.Config, opts.Log) },
	}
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
	if err := n.start(); err != nil {
		return false, err
	}

	// watch ends the session, with the reason as the cause, if the device's
	// address changes.
	ctx, end := context.WithCancelCause(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer end(nil)
	wg.Go(func() { s.watch(ctx, n, end) })

	served, err = s.listenAndServe(ctx, n)
	if ctx.Err() != nil {
		err = context.Cause(ctx)
	}
	return served, err
}

func (s *Server) listenAndServe(ctx context.Context, n node) (served bool, err error) {
	st, err := n.up(ctx)
	if err != nil {
		return false, err
	}
	if err := check(st, s.opts.Config.Funnel); err != nil {
		return false, err
	}

	// listen takes no context, and can hang if the device is signed out
	// just now. Then this leaves it behind.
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

// watch follows the device's state until ctx is done. It logs sign-in links,
// asking for one if needed: tsnet only does so when it starts, and not
// always then. It calls end when the device's name changes, as Funnel only
// accepts the name it was started with.
func (s *Server) watch(ctx context.Context, n node, end context.CancelCauseFunc) {
	var (
		state   string // the last one seen
		link    string // the last one logged
		name    string // the device's, once known
		waiting int    // polls spent signed out and without a link
	)
	tick := time.NewTicker(s.poll)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		st, err := n.status(ctx)
		if err != nil {
			s.log.Debug("can't get Tailscale's status", zap.Error(err))
			continue
		}

		prev := state
		state = st.BackendState
		if state != prev {
			s.log.Debug("Tailscale state", zap.String("state", state))
			switch state {
			case ipn.NeedsMachineAuth.String():
				s.log.Warn("this device waits for approval at https://login.tailscale.com/admin/machines")
			case ipn.NeedsLogin.String():
				if prev == ipn.Running.String() {
					s.log.Warn("signed out of Tailscale; the device key expired, or the device was removed")
				}
			}
		}

		switch {
		case state != ipn.NeedsLogin.String():
			waiting = 0
		case st.AuthURL == "":
			if waiting++; waiting%linkRetry == linkGrace {
				s.log.Debug("asking for a Tailscale sign-in link")
				if err := n.login(ctx); err != nil {
					s.log.Warn("can't get a Tailscale sign-in link", zap.Error(err))
				}
			}
		case st.AuthURL != link:
			link = st.AuthURL
			s.log.Warn("sign in to Tailscale to make dscd reachable: open the link", zap.String("url", link))
		}

		if len(st.CertDomains) > 0 {
			if name != "" && st.CertDomains[0] != name {
				end(fmt.Errorf("the address changed from %s to %s", name, st.CertDomains[0]))
				return
			}
			name = st.CertDomains[0]
		}
	}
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
			return fmt.Errorf("this device isn't allowed to use Funnel: open https://login.tailscale.com/admin/acls, "+
				"expand Funnel and select Add Funnel to policy (%w)", err)
		}
	}
	return nil
}
