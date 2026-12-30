// Package httpapi serves dscd's REST API, its live event stream
// (Server-Sent Events) and the web dashboard.
//
// Routes (all JSON unless noted):
//
//	GET  /api/v1/state                      everything: link, zones, partitions, keypad, troubles
//	GET  /api/v1/zones, /api/v1/zones/{n}
//	GET  /api/v1/partitions, /api/v1/partitions/{n}
//	GET  /api/v1/keypad
//	GET  /api/v1/activity                   recent events, oldest first
//	GET  /api/v1/events                     text/event-stream: state, then changes
//	POST /api/v1/partitions/{n}/arm         {"mode": "away"|"stay"|"night", "code": "1234"?}
//	POST /api/v1/partitions/{n}/disarm      {"code": "1234"}
//	POST /api/v1/partitions/{n}/outputs/{o} trigger command output o (1-4)
//	POST /api/v1/keypad/keys                {"keys": "*4"} or {"keys": "4", "hold": true}
//	POST /api/v1/panic                      {"type": "fire"|"ambulance"|"police"}
//	GET  /api/v1/session; POST /api/v1/login {"token": ...}; POST /api/v1/logout
//	GET  /healthz, /readyz                  liveness, and whether the IT-100 is connected
//	GET  /                                  the dashboard
//
// With a token configured, /api/v1 needs "Authorization: Bearer <token>"
// or the session cookie that /api/v1/login sets; the dashboard logs in
// with the token.
package httpapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/adamroach/go-dsc/internal/config"
	"github.com/adamroach/go-dsc/internal/view"
	"go.uber.org/zap"
)

// Options configures a Server.
type Options struct {
	View *view.Service
	Log  *zap.Logger
	// Token, if set, is required for /api/v1.
	Token string
	// Listen is the address Run serves on; empty means Run doesn't listen
	// (use Handler).
	Listen string
	// CertFile and KeyFile turn on HTTPS.
	CertFile, KeyFile string
	// MCP, if set, is served at /mcp behind the same authentication as
	// /api/v1 (see internal/mcpapi).
	MCP http.Handler
}

// Server is the HTTP API.
type Server struct {
	opts    Options
	view    *view.Service
	log     *zap.Logger
	auth    atomic.Pointer[auth]
	handler http.Handler
}

// auth is the token in force. ended is cancelled when another replaces it.
type auth struct {
	token string // empty: no authentication
	ended context.Context
	end   context.CancelFunc
}

// Session cookie, body and stream limits.
const (
	cookieName   = "dscd_session"
	cookieMaxAge = 30 * 24 * time.Hour
	maxBody      = 4 << 10
	ssePing      = 25 * time.Second
	sseWriteWait = 30 * time.Second
	// tailnetMaxHeader limits what strangers can make dscd read and log.
	tailnetMaxHeader = 16 << 10
)

// New returns a server.
func New(opts Options) *Server {
	if opts.Log == nil {
		opts.Log = zap.NewNop()
	}
	s := &Server{opts: opts, view: opts.View, log: opts.Log}
	s.SetToken(opts.Token)
	s.handler = s.routes()
	return s
}

// SetToken changes the token, e.g. after a config reload. Sessions and
// event streams that began with the old token end.
func (s *Server) SetToken(t string) {
	if old := s.auth.Load(); old != nil && old.token == t {
		return
	}
	a := &auth{token: t}
	a.ended, a.end = context.WithCancel(context.Background())
	if old := s.auth.Swap(a); old != nil {
		old.end()
	}
}

func (s *Server) token() string { return s.auth.Load().token }

// Handler returns the server's handler.
func (s *Server) Handler() http.Handler { return s.handler }

// Run serves on Options.Listen until ctx is done.
func (s *Server) Run(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.opts.Listen)
	if err != nil {
		return fmt.Errorf("http: %w", err)
	}
	return s.Serve(ctx, ln)
}

// Serve serves HTTP on ln, or HTTPS with Options.CertFile, until ctx is done.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	srv := s.newHTTPServer(ctx, s.handler)
	if s.opts.CertFile == "" {
		return s.serve(ctx, srv, ln, "http", srv.Serve)
	}
	return s.serve(ctx, srv, ln, "https", func(ln net.Listener) error {
		return srv.ServeTLS(ln, s.opts.CertFile, s.opts.KeyFile)
	})
}

// ServeTailnet serves on ln, which does its own TLS, until ctx is done.
// Connections that public reports as coming from the internet only reach
// /api/v1.
func (s *Server) ServeTailnet(ctx context.Context, ln net.Listener, public func(net.Conn) bool) error {
	srv := s.newHTTPServer(ctx, s.publicOnly(s.handler))
	srv.MaxHeaderBytes = tailnetMaxHeader
	srv.ConnContext = func(ctx context.Context, c net.Conn) context.Context {
		return context.WithValue(ctx, publicKey{}, public(c))
	}
	return s.serve(ctx, srv, ln, "https", srv.Serve)
}

// publicKey is the context key for whether a connection is public.
type publicKey struct{}

// publicOnly hides all but the API from public connections. A connection
// that ConnContext didn't mark counts as public.
func (s *Server) publicOnly(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		public, ok := r.Context().Value(publicKey{}).(bool)
		if (public || !ok) && !strings.HasPrefix(r.URL.Path, "/api/v1/") {
			// At debug, and cut short, so strangers can't flood the log.
			s.log.Debug("refused a request from the internet",
				zap.String("path", fmt.Sprintf("%.100s", r.URL.Path)), zap.String("remote", r.RemoteAddr))
			http.NotFound(w, r)
			return
		}
		h.ServeHTTP(w, r)
	})
}

func (s *Server) newHTTPServer(ctx context.Context, h http.Handler) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		// Requests end with ctx, so Shutdown doesn't wait on event streams.
		BaseContext: func(net.Listener) context.Context { return ctx },
		ErrorLog:    zap.NewStdLog(s.log.Named("server")),
	}
}

// serve runs start, one of srv's Serve methods, on ln until ctx is done.
func (s *Server) serve(ctx context.Context, srv *http.Server, ln net.Listener, scheme string,
	start func(net.Listener) error) error {
	s.log.Info("serving", zap.String("url", scheme+"://"+ln.Addr().String()+"/"),
		zap.Bool("auth", s.token() != ""))
	errc := make(chan error, 1)
	go func() { errc <- start(ln) }()
	select {
	case err := <-errc:
		return fmt.Errorf("http: %w", err)
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdown); err != nil {
		srv.Close()
	}
	if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("http: %w", err)
	}
	return nil
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	api := func(pattern string, h http.HandlerFunc) { mux.Handle(pattern, s.authed(h)) }

	mux.HandleFunc("GET /api/v1/session", s.session)
	mux.HandleFunc("POST /api/v1/login", s.login)
	mux.HandleFunc("POST /api/v1/logout", s.logout)
	api("GET /api/v1/state", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, http.StatusOK, s.view.State()) })
	api("GET /api/v1/zones", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, http.StatusOK, s.view.State().Zones) })
	api("GET /api/v1/zones/{n}", s.zone)
	api("GET /api/v1/partitions", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, s.view.State().Partitions)
	})
	api("GET /api/v1/partitions/{n}", s.partition)
	api("GET /api/v1/keypad", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, http.StatusOK, s.view.Keypad()) })
	api("GET /api/v1/activity", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, http.StatusOK, s.view.Activity()) })
	api("GET /api/v1/events", s.events)
	api("POST /api/v1/partitions/{n}/arm", s.arm)
	api("POST /api/v1/partitions/{n}/disarm", s.disarm)
	api("POST /api/v1/partitions/{n}/outputs/{o}", s.output)
	api("POST /api/v1/keypad/keys", s.keys)
	api("POST /api/v1/panic", s.panicAlarm)
	if s.opts.MCP != nil {
		mux.Handle("/mcp", s.authed(s.opts.MCP))
	}
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "no such endpoint")
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintln(w, "ok")
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if !s.view.Connected() {
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprintln(w, "IT-100 not connected")
			return
		}
		fmt.Fprintln(w, "ok")
	})
	static := staticHandler()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		static.ServeHTTP(w, r)
	})

	csrf := http.NewCrossOriginProtection()
	return s.logRequests(securityHeaders(s.checkHost(csrf.Handler(mux))))
}

// checkHost refuses requests for other host names when no token is set.
// Then dscd listens on loopback only, and a web page could reach it by
// pointing its own name at 127.0.0.1 (DNS rebinding): to the browser that
// is same-origin, so the cross-origin protection lets it through. The Host
// header still has the page's name. With a token, the page has no session.
func (s *Server) checkHost(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.token() == "" && !loopbackHost(r.Host) && r.URL.Path != "/healthz" && r.URL.Path != "/readyz" {
			s.log.Warn("refused a request for another host", zap.String("host", r.Host), zap.String("remote", r.RemoteAddr))
			writeError(w, http.StatusForbidden,
				"without http.token, dscd only answers to localhost; set a token, or have the proxy send its own Host header")
			return
		}
		h.ServeHTTP(w, r)
	})
}

func loopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	return config.IsLoopback(strings.Trim(host, "[]"))
}

// Authentication.

func (s *Server) sessionValue(token string) string {
	m := hmac.New(sha256.New, []byte(token))
	m.Write([]byte("dscd-session-v1"))
	return hex.EncodeToString(m.Sum(nil))
}

func equal(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

func (s *Server) authenticated(r *http.Request, token string) bool {
	if token == "" {
		return true
	}
	if h, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok && equal(h, token) {
		return true
	}
	if c, err := r.Cookie(cookieName); err == nil && equal(c.Value, s.sessionValue(token)) {
		return true
	}
	return false
}

func (s *Server) authed(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a := s.auth.Load()
		if !s.authenticated(r, a.token) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="dscd"`)
			writeError(w, http.StatusUnauthorized, "authentication required")
			return
		}
		if r.Method == http.MethodGet {
			// Event streams (ours and MCP's) must not outlive the token.
			ctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			defer context.AfterFunc(a.ended, cancel)()
			r = r.WithContext(ctx)
		}
		h.ServeHTTP(w, r)
	})
}

func (s *Server) session(w http.ResponseWriter, r *http.Request) {
	token := s.token()
	writeJSON(w, http.StatusOK, map[string]bool{
		"auth_required": token != "",
		"authenticated": s.authenticated(r, token),
	})
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Token string `json:"token"`
	}
	if !decode(w, r, &req) {
		return
	}
	token := s.token()
	if token == "" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !equal(req.Token, token) {
		s.log.Warn("failed dashboard login", zap.String("remote", r.RemoteAddr))
		writeError(w, http.StatusUnauthorized, "wrong token")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: s.sessionValue(token), Path: "/",
		MaxAge: int(cookieMaxAge.Seconds()), HttpOnly: true, Secure: r.TLS != nil,
		SameSite: http.SameSiteStrictMode,
	})
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Path: "/", MaxAge: -1, HttpOnly: true, Secure: r.TLS != nil,
		SameSite: http.SameSiteStrictMode,
	})
	w.WriteHeader(http.StatusNoContent)
}

// Reading state.

// pathInt reads path value name, or writes 404.
func pathInt(w http.ResponseWriter, r *http.Request, name string) (int, bool) {
	n, err := strconv.Atoi(r.PathValue(name))
	if err != nil {
		writeError(w, http.StatusNotFound, name+" must be a number")
		return 0, false
	}
	return n, true
}

func (s *Server) zone(w http.ResponseWriter, r *http.Request) {
	if n, ok := pathInt(w, r, "n"); ok {
		z, err := s.view.Zone(n)
		s.reply(w, z, err)
	}
}

func (s *Server) partition(w http.ResponseWriter, r *http.Request) {
	if n, ok := pathInt(w, r, "n"); ok {
		p, err := s.view.Partition(n)
		s.reply(w, p, err)
	}
}

// Commands. Each returns 202 once the IT-100 acknowledges; the panel's
// response arrives as events.

func ctx(r *http.Request) context.Context { return view.WithCaller(r.Context(), r.RemoteAddr) }

func (s *Server) arm(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Mode string `json:"mode"`
		Code string `json:"code"`
	}
	if n, ok := pathInt(w, r, "n"); ok && decode(w, r, &req) {
		s.reply(w, nil, s.view.Arm(ctx(r), n, req.Mode, req.Code))
	}
}

func (s *Server) disarm(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Code string `json:"code"`
	}
	if n, ok := pathInt(w, r, "n"); ok && decode(w, r, &req) {
		s.reply(w, nil, s.view.Disarm(ctx(r), n, req.Code))
	}
}

func (s *Server) output(w http.ResponseWriter, r *http.Request) {
	n, ok := pathInt(w, r, "n")
	if !ok {
		return
	}
	if o, ok := pathInt(w, r, "o"); ok {
		s.reply(w, nil, s.view.TriggerOutput(ctx(r), n, o))
	}
}

func (s *Server) keys(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Keys string `json:"keys"`
		Hold bool   `json:"hold"`
	}
	if decode(w, r, &req) {
		s.reply(w, nil, s.view.PressKeys(ctx(r), req.Keys, req.Hold))
	}
}

func (s *Server) panicAlarm(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Type string `json:"type"`
	}
	if decode(w, r, &req) {
		s.reply(w, nil, s.view.Panic(ctx(r), req.Type))
	}
}

// reply writes v (or 202 Accepted for a nil v), or err as a status code.
func (s *Server) reply(w http.ResponseWriter, v any, err error) {
	if err == nil {
		if v == nil {
			w.WriteHeader(http.StatusAccepted)
		} else {
			writeJSON(w, http.StatusOK, v)
		}
		return
	}
	status := http.StatusInternalServerError
	switch view.KindOf(err) {
	case view.Invalid:
		status = http.StatusBadRequest
	case view.NotFound:
		status = http.StatusNotFound
	case view.Unavailable:
		status = http.StatusServiceUnavailable
	case view.Timeout:
		status = http.StatusGatewayTimeout
	case view.Rejected:
		status = http.StatusBadGateway
	default:
		if errors.Is(err, context.Canceled) {
			return // the client went away
		}
	}
	writeError(w, status, err.Error())
}

// The event stream: "state" first, then an event per change, named by its
// type: zone, partition, keypad, troubles, thermostat, link, activity.

func eventName(v any) string {
	switch v.(type) {
	case view.State:
		return "state"
	case view.Zone:
		return "zone"
	case view.Partition:
		return "partition"
	case view.Keypad:
		return "keypad"
	case view.Troubles:
		return "troubles"
	case view.Thermostat:
		return "thermostat"
	case view.Link:
		return "link"
	case view.Activity:
		return "activity"
	}
	return ""
}

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	rc := http.NewResponseController(w)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no") // don't let nginx buffer the stream
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, "retry: 3000\n\n")

	s.view.Watch(r.Context(), "events "+r.RemoteAddr, ssePing, func(u view.Update) error {
		if u.Value == nil {
			fmt.Fprint(w, ": ping\n\n")
		} else {
			b, err := json.Marshal(u.Value)
			if err != nil {
				return err
			}
			if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", eventName(u.Value), b); err != nil {
				return err
			}
		}
		_ = rc.SetWriteDeadline(time.Now().Add(sseWriteWait))
		return rc.Flush()
	})
}

// Helpers.

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// decode reads a JSON request body into v, or writes an error.
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		writeError(w, http.StatusUnsupportedMediaType, "send Content-Type: application/json")
		return false
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "bad request body: "+err.Error())
		return false
	}
	return true
}

func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; "+
			"frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("Referrer-Policy", "no-referrer")
		hd.Set("X-Frame-Options", "DENY")
		h.ServeHTTP(w, r)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach Flush and SetWriteDeadline.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (s *Server) logRequests(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w}
		h.ServeHTTP(sw, r)
		if ce := s.log.Check(zap.DebugLevel, "request"); ce != nil {
			ce.Write(zap.String("method", r.Method), zap.String("path", r.URL.Path),
				zap.Int("status", sw.status), zap.Duration("took", time.Since(start)),
				zap.String("remote", r.RemoteAddr))
		}
	})
}
