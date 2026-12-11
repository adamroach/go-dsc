// Package mcpapi serves the panel over the Model Context Protocol, so AI
// assistants can read its state and, if allowed, arm and disarm.
//
// It is an http.Handler for the Streamable HTTP transport, which httpapi
// mounts at /mcp behind its authentication. Everything goes through
// view.Service, like the other APIs.
//
// Tools (see tools.go):
//
//   - get_status, list_zones, get_zone, list_partitions, get_activity and
//     get_keypad read state.
//   - arm, disarm and trigger_output act on the panel. They exist only with
//     Options.Commands. Panic alarms and keypad keys are never offered: keys
//     reach installer programming, and a panic summons police or fire.
//
// The resource dsc://state is the full state as JSON. Clients that
// subscribe to it are told when it changes (at most once a second).
package mcpapi

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/adamroach/go-dsc/internal/logging"
	"github.com/adamroach/go-dsc/internal/view"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// StateURI is the resource holding the full state.
const StateURI = "dsc://state"

// notifyInterval limits how often subscribers hear that the state changed.
const notifyInterval = time.Second

// remoteHeader carries the client's address from the HTTP layer to tool
// handlers, which only see request headers. Handler sets it on every
// request, replacing anything the client sent.
const remoteHeader = "X-Dscd-Remote-Addr"

const instructions = `dscd connects to a DSC PowerSeries alarm panel through an IT-100 module.

The panel has partitions (areas that are armed and disarmed together) and up to
64 zones (doors, windows, motion and smoke sensors). A zone is open or closed;
"changed" is when that last changed. Zones and partitions can be named by
number or by name.

Start with get_status: whether dscd can reach the panel, each partition's state,
open zones, zones needing attention, and troubles. get_activity lists recent
events, newest first.`

const commandInstructions = `

arm and disarm wait for the panel to act and report what happened. Always
confirm with the user before arming or disarming. Never guess an access code:
disarming needs one from the user.`

// Options configures a Server.
type Options struct {
	View *view.Service
	Log  *zap.Logger
	// Commands adds the arm, disarm and trigger_output tools.
	Commands bool
	// Version is reported to clients.
	Version string
}

// Server is the MCP endpoint.
type Server struct {
	opts    Options
	view    *view.Service
	log     *zap.Logger
	mcp     *mcp.Server
	handler http.Handler
}

// New builds the server.
func New(opts Options) *Server {
	if opts.Log == nil {
		opts.Log = zap.NewNop()
	}
	if opts.Version == "" {
		opts.Version = "dev"
	}
	s := &Server{opts: opts, view: opts.View, log: opts.Log}
	// The SDK logs routine traffic (every resource notification) at info;
	// keep only its warnings and errors.
	sdkLog := logging.Slog(opts.Log.Named("sdk").WithOptions(zap.IncreaseLevel(zapcore.WarnLevel)))
	text := instructions
	if opts.Commands {
		text += commandInstructions
	}
	s.mcp = mcp.NewServer(&mcp.Implementation{Name: "dscd", Title: "DSC alarm panel", Version: opts.Version},
		&mcp.ServerOptions{
			Instructions: text,
			Logger:       sdkLog,
			// Subscriptions need no bookkeeping here: the SDK tracks who
			// subscribed, and Run notifies them.
			SubscribeHandler:   func(context.Context, *mcp.SubscribeRequest) error { return nil },
			UnsubscribeHandler: func(context.Context, *mcp.UnsubscribeRequest) error { return nil },
			Capabilities:       &mcp.ServerCapabilities{},
		})
	s.addTools()
	s.mcp.AddResource(&mcp.Resource{
		URI: StateURI, Name: "state", Title: "Panel state", MIMEType: "application/json",
		Description: "The panel's full state: link, partitions, all 64 zones, keypad, troubles.",
	}, s.readState)

	streamable := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s.mcp },
		&mcp.StreamableHTTPOptions{
			SessionTimeout: 30 * time.Minute,
			Logger:         sdkLog,
		})
	s.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set(remoteHeader, clientAddr(r))
		streamable.ServeHTTP(w, r)
	})
	return s
}

// Handler returns the Streamable HTTP handler. Mount it behind
// authentication.
func (s *Server) Handler() http.Handler { return s.handler }

// Run tells resource subscribers when the state changes, until ctx is
// done.
func (s *Server) Run(ctx context.Context) error {
	changed := make(chan struct{}, 1)
	go func() {
		var last time.Time
		for {
			select {
			case <-ctx.Done():
				return
			case <-changed:
			}
			if wait := notifyInterval - time.Since(last); wait > 0 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(wait):
				}
			}
			last = time.Now()
			_ = s.mcp.ResourceUpdated(ctx, &mcp.ResourceUpdatedNotificationParams{URI: StateURI})
		}
	}()
	return s.view.Watch(ctx, "mcp", 0, func(u view.Update) error {
		switch u.Value.(type) {
		case nil, view.State: // a heartbeat, or the initial state
		default:
			select {
			case changed <- struct{}{}:
			default: // a notification is already pending
			}
		}
		return nil
	})
}

func (s *Server) readState(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	b, err := marshal(s.view.State())
	if err != nil {
		return nil, err
	}
	return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{
		URI: StateURI, MIMEType: "application/json", Text: string(b),
	}}}, nil
}

// clientAddr is the client's address: the first X-Forwarded-For entry
// when a proxy added one, else the connection's. It is only used in the
// audit log.
func clientAddr(r *http.Request) string {
	if f := r.Header.Get("X-Forwarded-For"); f != "" {
		first, _, _ := strings.Cut(f, ",")
		return strings.TrimSpace(first) + " via " + r.RemoteAddr
	}
	return r.RemoteAddr
}

// caller describes who is calling, for view's audit log.
func caller(req *mcp.CallToolRequest) string {
	who := "mcp"
	if req.Session != nil {
		if p := req.Session.InitializeParams(); p != nil && p.ClientInfo != nil && p.ClientInfo.Name != "" {
			who += " " + p.ClientInfo.Name
		}
	}
	if req.Extra != nil {
		if addr := req.Extra.Header.Get(remoteHeader); addr != "" {
			who += " from " + addr
		}
	}
	return who
}
