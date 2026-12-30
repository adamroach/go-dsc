package tailnet

import (
	"context"
	"crypto/tls"
	"net"
	"os"
	"strconv"
	"strings"

	"github.com/adamroach/go-dsc/internal/config"
	"go.uber.org/zap"
	"tailscale.com/client/local"
	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tsnet"
)

// tsNode is the real node.
type tsNode struct {
	cfg config.Tailscale
	srv *tsnet.Server
	lc  *local.Client // set by start
}

func newTSNode(cfg config.Tailscale, log *zap.Logger) *tsNode {
	n := &tsNode{cfg: cfg, srv: &tsnet.Server{
		Dir: cfg.StateDir, Hostname: cfg.Hostname,
		// Server.watch reports what matters; tsnet repeats the sign-in link
		// every few seconds.
		UserLogf: log.WithOptions(zap.AddCallerSkip(1)).Sugar().Debugf,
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

func (n *tsNode) start() (err error) {
	n.lc, err = n.srv.LocalClient() // starts the device
	return err
}

func (n *tsNode) up(ctx context.Context) (*ipnstate.Status, error) { return n.srv.Up(ctx) }

func (n *tsNode) status(ctx context.Context) (*ipnstate.Status, error) {
	return n.lc.StatusWithoutPeers(ctx)
}

func (n *tsNode) login(ctx context.Context) error { return n.lc.StartLoginInteractive(ctx) }

func (n *tsNode) listen() (net.Listener, error) {
	addr := ":" + strconv.Itoa(n.cfg.Port)
	if !n.cfg.Funnel {
		return n.srv.ListenTLS("tcp", addr)
	}
	ln, err := n.srv.ListenFunnel("tcp", addr)
	if err != nil {
		return nil, err
	}
	return funnelListener{ln, &tls.Config{GetCertificate: n.lc.GetCertificate}}, nil
}

func (n *tsNode) close() { n.srv.Close() }

// funnelListener gives connections from the internet their caller's address.
// tsnet's own have that of the relay they came through.
type funnelListener struct {
	net.Listener // from tsnet; its connections are *tls.Conn
	config       *tls.Config
}

func (l funnelListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	// The handshake hasn't started, so c can be replaced.
	if t, ok := c.(*tls.Conn); ok {
		if f, ok := t.NetConn().(*ipn.FunnelConn); ok {
			return tls.Server(publicConn{f}, l.config), nil
		}
	}
	return c, nil
}

// publicConn is a connection from the internet.
type publicConn struct{ *ipn.FunnelConn }

func (c publicConn) RemoteAddr() net.Addr { return net.TCPAddrFromAddrPort(c.Src) }

// Public reports whether a connection came from the internet through Funnel,
// rather than from a device in the tailnet.
func Public(c net.Conn) bool {
	if t, ok := c.(*tls.Conn); ok {
		c = t.NetConn()
	}
	switch c.(type) {
	case publicConn, *ipn.FunnelConn:
		return true
	}
	return false
}
