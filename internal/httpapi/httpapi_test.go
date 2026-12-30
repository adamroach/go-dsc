package httpapi_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/adamroach/go-dsc/internal/config"
	"github.com/adamroach/go-dsc/internal/daemon"
	"github.com/adamroach/go-dsc/internal/view"
	"github.com/adamroach/go-dsc/it100/it100test"
	"github.com/adamroach/go-dsc/protocol"
)

const token = "0123456789abcdef-test"

type env struct {
	t   *testing.T
	sim *it100test.Sim
	d   *daemon.Daemon
	srv *httptest.Server
}

// start runs a daemon against a simulated IT-100 and serves its HTTP API,
// and waits for the status report.
func start(t *testing.T, tok string) *env {
	t.Helper()
	cfg := &config.Config{
		TCP: config.TCP{Address: "unused:0"},
		Panel: config.Panel{
			VirtualKeypad: true,
			Names: config.Names{
				Zones:      map[int]string{3: "Back Door"},
				Partitions: map[int]string{1: "House"},
				Users:      map[int]string{1: "Adam"},
			},
		},
		Log:   config.Log{Level: "info", Format: "json"},
		Hooks: config.Hooks{MaxConcurrent: 1},
		HTTP:  config.Listener{Token: tok},
	}
	sim := it100test.New()
	d, err := daemon.New(cfg, daemon.Options{Dialer: sim, HTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error)
	go func() { done <- d.Run(ctx) }()
	srv := httptest.NewServer(d.HTTPHandler())
	t.Cleanup(func() {
		cancel()
		<-done
		srv.Close()
	})
	e := &env{t: t, sim: sim, d: d, srv: srv}
	waitFor(t, "status report", func() bool {
		z, _ := d.Panel().Zone(64)
		return z.Seen
	})
	return e
}

func waitFor(t *testing.T, what string, f func() bool) {
	t.Helper()
	for range 500 {
		if f() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// do sends a request; body, if not nil, is sent as JSON.
func (e *env) do(method, path string, body any, hdr ...string) (*http.Response, string) {
	e.t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = strings.NewReader(string(b))
	}
	req, _ := http.NewRequestWithContext(e.t.Context(), method, e.srv.URL+path, r)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := e.srv.Client().Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func (e *env) status(method, path string, body any, want int, hdr ...string) string {
	e.t.Helper()
	resp, b := e.do(method, path, body, hdr...)
	if resp.StatusCode != want {
		e.t.Errorf("%s %s = %d %s, want %d", method, path, resp.StatusCode, b, want)
	}
	return b
}

func TestState(t *testing.T) {
	e := start(t, "")
	var s view.State
	if err := json.Unmarshal([]byte(e.status("GET", "/api/v1/state", nil, 200)), &s); err != nil {
		t.Fatal(err)
	}
	if !s.Link.Connected || len(s.Zones) != 64 || len(s.Partitions) != 1 || s.Firmware != it100test.FirmwareVersion {
		t.Errorf("state = link %+v, %d zones, %d partitions, firmware %q", s.Link, len(s.Zones), len(s.Partitions), s.Firmware)
	}
	if p := s.Partitions[0]; p.Name != "House" || p.Status != "ready" {
		t.Errorf("partition = %+v", p)
	}
	if z := s.Zones[2]; z.Name != "Back Door" || !z.Named || !z.Seen || z.Open {
		t.Errorf("zone 3 = %+v", z)
	}
	if len(s.Keypad.LEDs) != 9 || s.Troubles.Active == nil {
		t.Errorf("keypad %+v troubles %+v", s.Keypad, s.Troubles)
	}

	e.status("GET", "/api/v1/zones/3", nil, 200)
	e.status("GET", "/api/v1/zones/65", nil, 404)
	e.status("GET", "/api/v1/partitions/1", nil, 200)
	e.status("GET", "/api/v1/partitions/2", nil, 404)
	e.status("GET", "/api/v1/nope", nil, 404)
	e.status("GET", "/healthz", nil, 200)
	e.status("GET", "/readyz", nil, 200)
}

// sseReader reads Server-Sent Events.
type sseReader struct {
	events chan [2]string
}

func newSSEReader(body io.Reader) *sseReader {
	r := &sseReader{events: make(chan [2]string, 1024)}
	go func() {
		defer close(r.events)
		sc := bufio.NewScanner(body)
		var event, data string
		for sc.Scan() {
			line := sc.Text()
			switch {
			case line == "" && event != "":
				r.events <- [2]string{event, data}
				event, data = "", ""
			case strings.HasPrefix(line, "event: "):
				event = line[7:]
			case strings.HasPrefix(line, "data: "):
				data = line[6:]
			}
		}
	}()
	return r
}

func (r *sseReader) next(t *testing.T) (event, data string) {
	t.Helper()
	select {
	case ev, ok := <-r.events:
		if !ok {
			t.Fatal("stream ended")
		}
		return ev[0], ev[1]
	case <-time.After(5 * time.Second):
		t.Fatal("no event for 5s")
	}
	return "", ""
}

// until reads events until one named name whose data contains substr.
func (r *sseReader) until(t *testing.T, name, substr string) string {
	t.Helper()
	for {
		if ev, data := r.next(t); ev == name && strings.Contains(data, substr) {
			return data
		}
	}
}

func (e *env) stream() *sseReader {
	e.t.Helper()
	req, _ := http.NewRequestWithContext(e.t.Context(), "GET", e.srv.URL+"/api/v1/events", nil)
	resp, err := e.srv.Client().Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { resp.Body.Close() })
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		e.t.Fatalf("Content-Type = %q", ct)
	}
	return newSSEReader(resp.Body)
}

func TestEventStream(t *testing.T) {
	e := start(t, "")
	r := e.stream()
	if ev, data := r.next(t); ev != "state" || !strings.Contains(data, `"Back Door"`) {
		t.Fatalf("first event = %s %.100s", ev, data)
	}

	if err := e.sim.OpenZone(3); err != nil {
		t.Fatal(err)
	}
	var z view.Zone
	json.Unmarshal([]byte(r.until(t, "zone", `"number":3`)), &z)
	if !z.Open || z.Name != "Back Door" || z.Changed.IsZero() {
		t.Errorf("zone event = %+v", z)
	}
	var a view.Activity
	json.Unmarshal([]byte(r.until(t, "activity", `"zone_open"`)), &a)
	if a.ZoneName != "Back Door" || a.Severity.String() != "info" || a.Title != "Zone Open" {
		t.Errorf("activity = %+v", a)
	}
	r.until(t, "partition", `"status":"not_ready"`)
	e.sim.CloseZone(3)
	r.until(t, "partition", `"status":"ready"`)

	// The link going down is streamed too.
	e.sim.Disconnect()
	r.until(t, "link", `"connected":false`)
	r.until(t, "activity", `"link_down"`)
	r.until(t, "link", `"connected":true`)

	// Activity history skips the status report's restatements.
	var hist []view.Activity
	json.Unmarshal([]byte(e.status("GET", "/api/v1/activity", nil, 200)), &hist)
	var events []string
	for _, a := range hist {
		events = append(events, a.Event)
	}
	for _, want := range []string{"link_up", "zone_open", "zone_restored", "link_down"} {
		if !slices.Contains(events, want) {
			t.Errorf("history %v lacks %s", events, want)
		}
	}
	if n := strings.Count(strings.Join(events, " "), "zone_restored"); n != 1 {
		t.Errorf("history has %d zone_restored, want 1: %v", n, events)
	}
}

func TestCommands(t *testing.T) {
	e := start(t, "")
	received := func(want protocol.Message) {
		t.Helper()
		waitFor(t, want.Code().Title(), func() bool { return slices.Contains(e.sim.Received(), want) })
	}

	r := e.stream()
	e.status("POST", "/api/v1/partitions/1/arm", map[string]string{"mode": "stay"}, 202)
	received(protocol.PartitionArmStay{Partition: 1})
	r.until(t, "partition", `"status":"armed_stay"`)

	e.status("POST", "/api/v1/partitions/1/disarm", map[string]string{"code": "9999"}, 202)
	r.until(t, "activity", `"invalid_access_code"`)
	e.status("POST", "/api/v1/partitions/1/disarm", map[string]string{"code": it100test.DefaultAccessCode}, 202)
	received(protocol.PartitionDisarm{Partition: 1, AccessCode: it100test.DefaultAccessCode + "00"})
	data := r.until(t, "activity", `"user_opening"`)
	if !strings.Contains(data, `"user_name":"Adam"`) {
		t.Errorf("user opening = %s", data)
	}

	e.status("POST", "/api/v1/partitions/1/arm", map[string]string{"mode": "away", "code": "123456"}, 202)
	received(protocol.PartitionArmWithCode{Partition: 1, AccessCode: "123456"})
	e.status("POST", "/api/v1/partitions/1/arm", map[string]string{"mode": "night"}, 202)
	received(protocol.PartitionArmNoEntryDelay{Partition: 1})
	e.status("POST", "/api/v1/partitions/1/outputs/2", struct{}{}, 202)
	received(protocol.CommandOutputControl{Partition: 1, Output: 2})
	e.status("POST", "/api/v1/panic", map[string]string{"type": "ambulance"}, 202)
	received(protocol.TriggerPanicAlarm{Type: protocol.PanicAmbulance})

	e.sim.ClearReceived()
	e.status("POST", "/api/v1/keypad/keys", map[string]any{"keys": "*4"}, 202)
	if got := e.sim.Received(); !slices.Equal(got, []protocol.Message{
		protocol.KeyPressed{Key: '*'}, protocol.KeyPressed{Key: '^'},
		protocol.KeyPressed{Key: '4'}, protocol.KeyPressed{Key: '^'},
	}) {
		t.Errorf("keys sent %v", got)
	}

	// Bad requests never reach the panel.
	e.sim.ClearReceived()
	for _, tc := range []struct {
		path string
		body any
		want int
	}{
		{"/api/v1/partitions/1/disarm", map[string]string{"code": "12"}, 400},
		{"/api/v1/partitions/1/disarm", map[string]string{"code": "12ab"}, 400},
		{"/api/v1/partitions/1/disarm", map[string]string{}, 400},
		{"/api/v1/partitions/1/arm", map[string]string{"mode": "sideways"}, 400},
		{"/api/v1/partitions/1/arm", map[string]string{"mode": "stay", "code": "1234"}, 400},
		{"/api/v1/partitions/1/arm", map[string]any{"mode": "away", "extra": 1}, 400},
		{"/api/v1/partitions/3/arm", map[string]string{"mode": "away"}, 404},
		{"/api/v1/partitions/9/arm", map[string]string{"mode": "away"}, 404},
		{"/api/v1/partitions/1/outputs/5", struct{}{}, 404},
		{"/api/v1/keypad/keys", map[string]any{"keys": "1^"}, 400},
		{"/api/v1/keypad/keys", map[string]any{"keys": ""}, 400},
		{"/api/v1/keypad/keys", map[string]any{"keys": "12", "hold": true}, 400},
		{"/api/v1/keypad/keys", map[string]any{"keys": strings.Repeat("1", 33)}, 400},
		{"/api/v1/panic", map[string]string{"type": "zombies"}, 400},
	} {
		e.status("POST", tc.path, tc.body, tc.want)
	}
	// Not JSON, and cross-site.
	resp, _ := e.do("POST", "/api/v1/panic", nil)
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Errorf("no content type: %d", resp.StatusCode)
	}
	e.status("POST", "/api/v1/panic", map[string]string{"type": "fire"}, 403, "Sec-Fetch-Site", "cross-site")
	if got := e.sim.Received(); len(got) != 0 {
		t.Errorf("bad requests sent %v", got)
	}

	// With the IT-100 gone, commands fail fast.
	e.sim.SetDialError(io.ErrUnexpectedEOF)
	e.sim.Disconnect()
	waitFor(t, "disconnect", func() bool { return !e.d.Client().Connected() })
	e.status("POST", "/api/v1/partitions/1/arm", map[string]string{"mode": "away"}, 503)
	e.status("GET", "/readyz", nil, 503)
}

func TestAuth(t *testing.T) {
	e := start(t, token)

	e.status("GET", "/api/v1/state", nil, 401)
	e.status("GET", "/api/v1/events", nil, 401)
	e.status("POST", "/api/v1/panic", map[string]string{"type": "fire"}, 401)
	e.status("GET", "/api/v1/state", nil, 401, "Authorization", "Bearer wrong")
	e.status("GET", "/api/v1/state", nil, 200, "Authorization", "Bearer "+token)
	e.status("GET", "/", nil, 200)
	e.status("GET", "/healthz", nil, 200)
	if b := e.status("GET", "/api/v1/session", nil, 200); !strings.Contains(b, `"auth_required":true,"authenticated":false`) {
		t.Errorf("session = %s", b)
	}

	e.status("POST", "/api/v1/login", map[string]string{"token": "wrong"}, 401)
	resp, _ := e.do("POST", "/api/v1/login", map[string]string{"token": token})
	if resp.StatusCode != 204 {
		t.Fatalf("login = %d", resp.StatusCode)
	}
	cookies := resp.Cookies()
	if len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode || strings.Contains(cookies[0].Value, token) {
		t.Fatalf("cookie = %+v", cookies)
	}
	cookie := cookies[0].Name + "=" + cookies[0].Value
	e.status("GET", "/api/v1/state", nil, 200, "Cookie", cookie)
	if b := e.status("GET", "/api/v1/session", nil, 200, "Cookie", cookie); !strings.Contains(b, `"authenticated":true`) {
		t.Errorf("session = %s", b)
	}

	req, _ := http.NewRequestWithContext(t.Context(), "GET", e.srv.URL+"/api/v1/events", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	stream, err := e.srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()

	// A reload with the same token leaves streams open; a new token ends
	// them, and old sessions.
	e.d.Reload(mustConfig(t, token))
	ended := make(chan struct{})
	go func() {
		io.Copy(io.Discard, stream.Body)
		close(ended)
	}()
	select {
	case <-ended:
		t.Error("the event stream ended with an unchanged token")
	case <-time.After(100 * time.Millisecond):
	}
	e.d.Reload(mustConfig(t, token+"-new"))
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the event stream outlived its token")
	}
	e.status("GET", "/api/v1/state", nil, 401, "Cookie", cookie)
	e.status("GET", "/api/v1/state", nil, 200, "Authorization", "Bearer "+token+"-new")

	// Strangers' wrong guesses don't lock out the owner.
	for range 20 {
		e.do("POST", "/api/v1/login", map[string]string{"token": "guess"})
	}
	e.status("POST", "/api/v1/login", map[string]string{"token": token + "-new"}, 204)
}

func mustConfig(t *testing.T, tok string) *config.Config {
	t.Helper()
	return &config.Config{
		TCP:   config.TCP{Address: "unused:0"},
		Log:   config.Log{Level: "info", Format: "json"},
		Hooks: config.Hooks{MaxConcurrent: 1},
		HTTP:  config.Listener{Token: tok},
	}
}

func TestDashboard(t *testing.T) {
	e := start(t, "")
	resp, body := e.do("GET", "/", nil)
	if resp.StatusCode != 200 || !strings.Contains(body, `<script type="module" src="app.js">`) {
		t.Fatalf("GET / = %d %.200s", resp.StatusCode, body)
	}
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'self'") {
		t.Errorf("CSP = %q", csp)
	}
	etag := resp.Header.Get("ETag")
	if r, _ := e.do("GET", "/", nil, "If-None-Match", etag); etag == "" || r.StatusCode != http.StatusNotModified {
		t.Errorf("revalidation: etag %q, status %d", etag, r.StatusCode)
	}
	for path, ctype := range map[string]string{
		"/app.js":               "text/javascript",
		"/app.css":              "text/css",
		"/icon.svg":             "image/svg+xml",
		"/manifest.webmanifest": "application/manifest+json",
	} {
		if r, _ := e.do("GET", path, nil); r.StatusCode != 200 || !strings.HasPrefix(r.Header.Get("Content-Type"), ctype) {
			t.Errorf("GET %s = %d %s", path, r.StatusCode, r.Header.Get("Content-Type"))
		}
	}
	e.status("GET", "/missing.js", nil, 404)
}

func TestHostCheck(t *testing.T) {
	status := func(e *env, host, path string) int {
		req, _ := http.NewRequestWithContext(t.Context(), "GET", e.srv.URL+path, nil)
		req.Host = host
		// What a browser sends for a page that rebound its own name.
		req.Header.Set("Origin", "http://"+host)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		resp, err := e.srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	e := start(t, "")
	for host, want := range map[string]int{
		"evil.example:8080": 403, "evil.example": 403, "127.0.0.1.evil.example": 403,
		"localhost:8080": 200, "localhost": 200, "127.0.0.1:8080": 200, "[::1]:8080": 200, "[::1]": 200,
	} {
		if got := status(e, host, "/api/v1/state"); got != want {
			t.Errorf("Host %s: HTTP %d, want %d", host, got, want)
		}
	}
	if got := status(e, "monitor.example", "/healthz"); got != 200 {
		t.Errorf("/healthz for another host: HTTP %d", got)
	}
	// With a token, any name works; the token does the protecting.
	e = start(t, "0123456789abcdef")
	if got := status(e, "alarm.example", "/api/v1/session"); got != 200 {
		t.Errorf("with a token: HTTP %d", got)
	}
}
