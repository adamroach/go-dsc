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
	"sync"
	"sync/atomic"
	"time"

	"github.com/adamroach/go-dsc/internal/eventbus"
	"github.com/adamroach/go-dsc/it100"
	"github.com/adamroach/go-dsc/panel"
	"github.com/adamroach/go-dsc/protocol"
	"go.uber.org/zap"
)

// Commands sends commands to the panel. *it100.Client implements it.
type Commands interface {
	Connected() bool
	ArmAway(ctx context.Context, partition int) error
	ArmStay(ctx context.Context, partition int) error
	ArmNoEntryDelay(ctx context.Context, partition int) error
	ArmWithCode(ctx context.Context, partition int, code string) error
	Disarm(ctx context.Context, partition int, code string) error
	PressKeys(ctx context.Context, keys string) error
	LongPress(ctx context.Context, key byte) error
	Panic(ctx context.Context, t protocol.PanicType) error
	CommandOutput(ctx context.Context, partition, output int) error
}

var _ Commands = (*it100.Client)(nil)

// Options configures a Server.
type Options struct {
	Panel    *panel.Panel
	Commands Commands
	Bus      *eventbus.Bus
	Log      *zap.Logger
	// Token, if set, is required for /api/v1.
	Token string
	// Listen is the address Run serves on; empty means Run doesn't listen
	// (use Handler).
	Listen string
	// CertFile and KeyFile turn on HTTPS.
	CertFile, KeyFile string
	// HistorySize is how many activity entries to keep; default 200.
	HistorySize int
}

// Server is the HTTP API.
type Server struct {
	opts    Options
	log     *zap.Logger
	token   atomic.Pointer[string]
	sub     *eventbus.Subscription
	handler http.Handler

	mu      sync.Mutex
	link    Link
	history []Activity // ring buffer
	next    int        // where the next entry goes once history is full

	failMu   sync.Mutex
	failures []time.Time
}

// Session cookie and login limits.
const (
	cookieName      = "dscd_session"
	cookieMaxAge    = 30 * 24 * time.Hour
	maxLoginFails   = 10 // per loginFailWindow, across all clients
	loginFailWindow = time.Minute
	maxBody         = 4 << 10
	maxKeys         = 32
	sseBuffer       = 512
	ssePing         = 25 * time.Second
	sseWriteWait    = 30 * time.Second
	// commandTimeout bounds a command request. The client waits for a
	// reconnect rather than failing, so a link that drops mid-request
	// must not hang the request.
	commandTimeout = 15 * time.Second
)

// New returns a server. It starts recording activity at once, so call Run
// soon after.
func New(opts Options) *Server {
	if opts.Log == nil {
		opts.Log = zap.NewNop()
	}
	if opts.HistorySize <= 0 {
		opts.HistorySize = 200
	}
	s := &Server{opts: opts, log: opts.Log}
	s.SetToken(opts.Token)
	s.link = Link{Connected: opts.Commands.Connected()}
	s.sub = opts.Bus.Subscribe("httpapi", 256)
	s.handler = s.routes()
	return s
}

// SetToken changes the token, e.g. after a config reload. Sessions made
// with the old token end.
func (s *Server) SetToken(t string) { s.token.Store(&t) }

// Handler returns the server's handler.
func (s *Server) Handler() http.Handler { return s.handler }

// Run records activity and, if Options.Listen is set, serves HTTP until
// ctx is done.
func (s *Server) Run(ctx context.Context) error {
	defer s.sub.Close()
	go s.track(ctx)
	if s.opts.Listen == "" {
		<-ctx.Done()
		return nil
	}
	ln, err := net.Listen("tcp", s.opts.Listen)
	if err != nil {
		return fmt.Errorf("http: %w", err)
	}
	return s.Serve(ctx, ln)
}

// Serve serves HTTP on ln until ctx is done.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	srv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		// Requests end with ctx, so Shutdown doesn't wait on event streams.
		BaseContext: func(net.Listener) context.Context { return ctx },
		ErrorLog:    zap.NewStdLog(s.log.Named("server")),
	}
	scheme := "http"
	if s.opts.CertFile != "" {
		scheme = "https"
	}
	s.log.Info("serving", zap.String("url", scheme+"://"+ln.Addr().String()+"/"),
		zap.Bool("auth", *s.token.Load() != ""))

	errc := make(chan error, 1)
	go func() {
		if s.opts.CertFile != "" {
			errc <- srv.ServeTLS(ln, s.opts.CertFile, s.opts.KeyFile)
		} else {
			errc <- srv.Serve(ln)
		}
	}()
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

// track keeps the link state and activity history current.
func (s *Server) track(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case e, ok := <-s.sub.C:
			if !ok {
				return
			}
			s.record(e)
		}
	}
}

func (s *Server) record(e eventbus.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e.Link != nil {
		s.link = newLink(e.Link, e.Time)
	}
	a, ok := newActivity(e)
	if !ok {
		return
	}
	if len(s.history) < s.opts.HistorySize {
		s.history = append(s.history, a)
		return
	}
	s.history[s.next] = a
	s.next = (s.next + 1) % len(s.history)
}

// activity returns the history, oldest first.
func (s *Server) activity() []Activity {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Activity, 0, len(s.history))
	out = append(out, s.history[s.next:]...)
	return append(out, s.history[:s.next]...)
}

func (s *Server) currentLink() Link {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.link
	l.Connected = s.opts.Commands.Connected()
	return l
}

func (s *Server) state() State {
	return newState(s.opts.Panel.Snapshot(), s.currentLink(), time.Now())
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	api := func(pattern string, h http.HandlerFunc) { mux.Handle(pattern, s.authed(h)) }

	mux.HandleFunc("GET /api/v1/session", s.session)
	mux.HandleFunc("POST /api/v1/login", s.login)
	mux.HandleFunc("POST /api/v1/logout", s.logout)
	api("GET /api/v1/state", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, http.StatusOK, s.state()) })
	api("GET /api/v1/zones", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, http.StatusOK, s.state().Zones) })
	api("GET /api/v1/zones/{n}", s.zone)
	api("GET /api/v1/partitions", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, s.state().Partitions)
	})
	api("GET /api/v1/partitions/{n}", s.partition)
	api("GET /api/v1/keypad", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, newKeypad(s.opts.Panel.Snapshot().Keypad))
	})
	api("GET /api/v1/activity", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, http.StatusOK, s.activity()) })
	api("GET /api/v1/events", s.events)
	api("POST /api/v1/partitions/{n}/arm", s.command(s.arm))
	api("POST /api/v1/partitions/{n}/disarm", s.command(s.disarm))
	api("POST /api/v1/partitions/{n}/outputs/{o}", s.command(s.output))
	api("POST /api/v1/keypad/keys", s.command(s.keys))
	api("POST /api/v1/panic", s.command(s.panicAlarm))
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "no such endpoint")
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintln(w, "ok")
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if !s.opts.Commands.Connected() {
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
	return s.logRequests(securityHeaders(csrf.Handler(mux)))
}

// Authentication.

func (s *Server) sessionValue(token string) string {
	m := hmac.New(sha256.New, []byte(token))
	m.Write([]byte("dscd-session-v1"))
	return hex.EncodeToString(m.Sum(nil))
}

func equal(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

func (s *Server) authenticated(r *http.Request) bool {
	token := *s.token.Load()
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

// command wraps a handler that sends commands: it fails at once when the
// IT-100 is disconnected, and bounds the request's time.
func (s *Server) command(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.opts.Commands.Connected() {
			writeError(w, http.StatusServiceUnavailable, "the IT-100 is not connected")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), commandTimeout)
		defer cancel()
		h(w, r.WithContext(ctx))
	}
}

func (s *Server) authed(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.authenticated(r) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="dscd"`)
			writeError(w, http.StatusUnauthorized, "authentication required")
			return
		}
		h.ServeHTTP(w, r)
	})
}

func (s *Server) session(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]bool{
		"auth_required": *s.token.Load() != "",
		"authenticated": s.authenticated(r),
	})
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Token string `json:"token"`
	}
	if !decode(w, r, &req) {
		return
	}
	token := *s.token.Load()
	if token == "" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if s.tooManyFailures() {
		writeError(w, http.StatusTooManyRequests, "too many failed logins; try again in a minute")
		return
	}
	if !equal(req.Token, token) {
		s.recordFailure()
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

func (s *Server) tooManyFailures() bool {
	s.failMu.Lock()
	defer s.failMu.Unlock()
	cutoff := time.Now().Add(-loginFailWindow)
	for len(s.failures) > 0 && s.failures[0].Before(cutoff) {
		s.failures = s.failures[1:]
	}
	return len(s.failures) >= maxLoginFails
}

func (s *Server) recordFailure() {
	s.failMu.Lock()
	defer s.failMu.Unlock()
	s.failures = append(s.failures, time.Now())
}

// Reading state.

func pathInt(w http.ResponseWriter, r *http.Request, name string, lo, hi int) (int, bool) {
	n, err := strconv.Atoi(r.PathValue(name))
	if err != nil || n < lo || n > hi {
		writeError(w, http.StatusNotFound, fmt.Sprintf("%s must be %d-%d", name, lo, hi))
		return 0, false
	}
	return n, true
}

func (s *Server) zone(w http.ResponseWriter, r *http.Request) {
	n, ok := pathInt(w, r, "n", 1, panel.MaxZones)
	if !ok {
		return
	}
	z, _ := s.opts.Panel.Zone(n)
	writeJSON(w, http.StatusOK, newZone(z))
}

// presentPartition reads {n} and checks that the panel has reported it.
func (s *Server) presentPartition(w http.ResponseWriter, r *http.Request) (panel.Partition, bool) {
	n, ok := pathInt(w, r, "n", 1, panel.MaxPartitions)
	if !ok {
		return panel.Partition{}, false
	}
	p, _ := s.opts.Panel.Partition(n)
	if !p.Present {
		writeError(w, http.StatusNotFound, fmt.Sprintf("the panel hasn't reported partition %d", n))
		return panel.Partition{}, false
	}
	return p, true
}

func (s *Server) partition(w http.ResponseWriter, r *http.Request) {
	if p, ok := s.presentPartition(w, r); ok {
		writeJSON(w, http.StatusOK, newPartition(p))
	}
}

// Commands.

func validCode(c string) bool {
	return (len(c) == 4 || len(c) == 6) && strings.Trim(c, "0123456789") == ""
}

func (s *Server) arm(w http.ResponseWriter, r *http.Request) {
	p, ok := s.presentPartition(w, r)
	if !ok {
		return
	}
	var req struct {
		Mode string `json:"mode"`
		Code string `json:"code"`
	}
	if !decode(w, r, &req) {
		return
	}
	if req.Code != "" && !validCode(req.Code) {
		writeError(w, http.StatusBadRequest, "code must be 4 or 6 digits")
		return
	}
	var err error
	switch req.Mode {
	case "away", "":
		if req.Code != "" {
			err = s.opts.Commands.ArmWithCode(r.Context(), p.Number, req.Code)
		} else {
			err = s.opts.Commands.ArmAway(r.Context(), p.Number)
		}
	case "stay", "night":
		if req.Code != "" {
			writeError(w, http.StatusBadRequest, "a code can only be given with mode away")
			return
		}
		if req.Mode == "stay" {
			err = s.opts.Commands.ArmStay(r.Context(), p.Number)
		} else {
			err = s.opts.Commands.ArmNoEntryDelay(r.Context(), p.Number)
		}
	default:
		writeError(w, http.StatusBadRequest, "mode must be away, stay or night")
		return
	}
	s.audit(r, "arm", zap.Int("partition", p.Number), zap.String("mode", req.Mode), zap.Bool("with_code", req.Code != ""))
	s.commandResult(w, err)
}

func (s *Server) disarm(w http.ResponseWriter, r *http.Request) {
	p, ok := s.presentPartition(w, r)
	if !ok {
		return
	}
	var req struct {
		Code string `json:"code"`
	}
	if !decode(w, r, &req) {
		return
	}
	if !validCode(req.Code) {
		writeError(w, http.StatusBadRequest, "code must be 4 or 6 digits")
		return
	}
	s.audit(r, "disarm", zap.Int("partition", p.Number))
	s.commandResult(w, s.opts.Commands.Disarm(r.Context(), p.Number, req.Code))
}

func (s *Server) output(w http.ResponseWriter, r *http.Request) {
	p, ok := s.presentPartition(w, r)
	if !ok {
		return
	}
	o, ok := pathInt(w, r, "o", 1, 4)
	if !ok {
		return
	}
	s.audit(r, "command output", zap.Int("partition", p.Number), zap.Int("output", o))
	s.commandResult(w, s.opts.Commands.CommandOutput(r.Context(), p.Number, o))
}

// keypadKeys are the keys a client may press; breaks (^) are sent for it.
const keypadKeys = "0123456789*#FAPabcde<>="

func (s *Server) keys(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Keys string `json:"keys"`
		Hold bool   `json:"hold"`
	}
	if !decode(w, r, &req) {
		return
	}
	switch {
	case req.Keys == "" || len(req.Keys) > maxKeys:
		writeError(w, http.StatusBadRequest, fmt.Sprintf("keys must be 1-%d keys", maxKeys))
		return
	case strings.Trim(req.Keys, keypadKeys) != "":
		writeError(w, http.StatusBadRequest, "keys may only contain "+keypadKeys)
		return
	case req.Hold && len(req.Keys) != 1:
		writeError(w, http.StatusBadRequest, "hold presses one key")
		return
	}
	// Keys may be an access code, so they aren't logged.
	s.audit(r, "keypad", zap.Int("keys", len(req.Keys)), zap.Bool("hold", req.Hold))
	var err error
	if req.Hold {
		err = s.opts.Commands.LongPress(r.Context(), req.Keys[0])
	} else {
		err = s.opts.Commands.PressKeys(r.Context(), req.Keys)
	}
	s.commandResult(w, err)
}

func (s *Server) panicAlarm(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Type string `json:"type"`
	}
	if !decode(w, r, &req) {
		return
	}
	var t protocol.PanicType
	switch req.Type {
	case "fire":
		t = protocol.PanicFire
	case "ambulance":
		t = protocol.PanicAmbulance
	case "police":
		t = protocol.PanicPolice
	default:
		writeError(w, http.StatusBadRequest, "type must be fire, ambulance or police")
		return
	}
	s.log.Warn("panic alarm requested", zap.String("type", req.Type), zap.String("remote", r.RemoteAddr))
	s.commandResult(w, s.opts.Commands.Panic(r.Context(), t))
}

func (s *Server) audit(r *http.Request, what string, fields ...zap.Field) {
	s.log.Info("command: "+what, append(fields, zap.String("remote", r.RemoteAddr))...)
}

// commandResult reports a command's outcome. Success means the IT-100
// acknowledged it; the panel's response arrives as events.
func (s *Server) commandResult(w http.ResponseWriter, err error) {
	switch {
	case err == nil:
		w.WriteHeader(http.StatusAccepted)
	case errors.Is(err, it100.ErrDisconnected), errors.Is(err, it100.ErrStopped):
		writeError(w, http.StatusServiceUnavailable, "the IT-100 is not connected")
	case errors.Is(err, it100.ErrAckTimeout):
		writeError(w, http.StatusGatewayTimeout, "the IT-100 didn't acknowledge the command")
	case errors.Is(err, it100.ErrCommandError):
		writeError(w, http.StatusBadGateway, "the IT-100 rejected the command")
	case errors.Is(err, context.DeadlineExceeded):
		writeError(w, http.StatusGatewayTimeout, "timed out waiting for the IT-100")
	case errors.Is(err, context.Canceled):
		// The client went away.
	default:
		s.log.Error("command failed", zap.Error(err))
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

// The event stream.

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	rc := http.NewResponseController(w)
	sub := s.opts.Bus.Subscribe("events "+r.RemoteAddr, sseBuffer)
	defer sub.Close()

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no") // don't let nginx buffer the stream
	w.WriteHeader(http.StatusOK)

	send := func(event string, v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b)
		return err
	}
	flush := func() error {
		_ = rc.SetWriteDeadline(time.Now().Add(sseWriteWait))
		return rc.Flush()
	}

	fmt.Fprint(w, "retry: 3000\n\n")
	if send("state", s.state()) != nil || flush() != nil {
		return
	}
	ping := time.NewTicker(ssePing)
	defer ping.Stop()
	var dropped uint64
	for {
		var err error
		select {
		case <-r.Context().Done():
			return
		case <-ping.C:
			_, err = fmt.Fprint(w, ": ping\n\n")
		case e, ok := <-sub.C:
			if !ok {
				return
			}
			if d := sub.Dropped(); d != dropped {
				// Events were lost: send everything again.
				dropped = d
				err = send("state", s.state())
				break
			}
			err = s.sendEvent(send, e)
		}
		if err != nil || flush() != nil {
			return
		}
	}
}

func (s *Server) sendEvent(send func(string, any) error, e eventbus.Event) error {
	for _, c := range e.Changes {
		var err error
		switch c := c.(type) {
		case panel.ZoneChange:
			err = send("zone", newZone(c.New))
		case panel.PartitionChange:
			if c.New.Present {
				err = send("partition", newPartition(c.New))
			}
		case panel.KeypadChange:
			err = send("keypad", newKeypad(c.New))
		case panel.TroublesChange:
			err = send("troubles", newTroubles(c.New))
		case panel.ThermostatChange:
			err = send("thermostat", newThermostat(c.New))
		}
		if err != nil {
			return err
		}
	}
	if e.Link != nil {
		if err := send("link", newLink(e.Link, e.Time)); err != nil {
			return err
		}
	}
	if a, ok := newActivity(e); ok {
		return send("activity", a)
	}
	return nil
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
