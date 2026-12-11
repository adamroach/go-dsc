package mcpapi_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/adamroach/go-dsc/internal/config"
	"github.com/adamroach/go-dsc/internal/daemon"
	"github.com/adamroach/go-dsc/it100/it100test"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const token = "0123456789abcdef-test"

type env struct {
	t   *testing.T
	sim *it100test.Sim
	d   *daemon.Daemon
	srv *httptest.Server
}

// start runs a daemon with MCP on a simulated IT-100, serves its HTTP API,
// and waits for the status report.
func start(t *testing.T, commands bool, tok string) *env {
	t.Helper()
	cfg := &config.Config{
		TCP: config.TCP{Address: "unused:0"},
		Panel: config.Panel{
			VirtualKeypad: true,
			Names: config.Names{
				Zones:      map[int]string{3: "Back Door", 5: "Hall Motion"},
				Partitions: map[int]string{1: "House"},
			},
		},
		Log:   config.Log{Level: "info", Format: "json"},
		Hooks: config.Hooks{MaxConcurrent: 1},
		HTTP:  config.Listener{Token: tok},
		MCP:   config.MCP{Enabled: true, Commands: commands},
	}
	sim := it100test.New()
	d, err := daemon.New(cfg, daemon.Options{Dialer: sim, HTTP: true, Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error)
	go func() { done <- d.Run(ctx) }()
	srv := httptest.NewServer(d.HTTPHandler())
	t.Cleanup(func() {
		srv.Close()
		cancel()
		<-done
	})
	waitFor(t, "status report", func() bool { z, _ := d.Panel().Zone(64); return z.Seen })
	return &env{t: t, sim: sim, d: d, srv: srv}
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

// bearer adds an Authorization header to every request.
type bearer struct {
	tok  string
	next http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.tok)
	return b.next.RoundTrip(r)
}

// connect opens an MCP session to the daemon.
func (e *env) connect(tok string, opts *mcp.ClientOptions) *mcp.ClientSession {
	e.t.Helper()
	hc := e.srv.Client()
	if tok != "" {
		hc = &http.Client{Transport: bearer{tok, http.DefaultTransport}}
	}
	c := mcp.NewClient(&mcp.Implementation{Name: "mcpapi-test", Version: "1"}, opts)
	cs, err := c.Connect(e.t.Context(), &mcp.StreamableClientTransport{Endpoint: e.srv.URL + "/mcp", HTTPClient: hc, MaxRetries: -1}, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { cs.Close() })
	return cs
}

// call calls a tool and decodes its structured result into out (if not
// nil). It returns the result's text and whether it was an error.
func call(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any, out any) (string, bool) {
	t.Helper()
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	var text strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text.WriteString(tc.Text)
		}
	}
	if out != nil && !res.IsError {
		b, _ := json.Marshal(res.StructuredContent)
		if err := json.Unmarshal(b, out); err != nil {
			t.Fatalf("%s: decoding %s: %v", name, b, err)
		}
	}
	return text.String(), res.IsError
}

func toolNames(t *testing.T, cs *mcp.ClientSession) []string {
	t.Helper()
	res, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tl := range res.Tools {
		names = append(names, tl.Name)
	}
	slices.Sort(names)
	return names
}

func TestReadTools(t *testing.T) {
	e := start(t, false, "")
	cs := e.connect("", nil)

	got := toolNames(t, cs)
	want := []string{"get_activity", "get_keypad", "get_status", "get_zone", "list_partitions", "list_zones"}
	if !slices.Equal(got, want) {
		t.Errorf("tools = %v, want %v (no commands without mcp.commands)", got, want)
	}

	if err := e.sim.OpenZone(3); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "zone 3 open", func() bool { z, _ := e.d.Panel().Zone(3); return z.Open })

	var st struct {
		Summary   string `json:"summary"`
		Connected bool   `json:"connected"`
		OpenZones []struct {
			Name string `json:"name"`
		} `json:"open_zones"`
		Partitions []struct {
			Name string `json:"name"`
		} `json:"partitions"`
	}
	if _, isErr := call(t, cs, "get_status", nil, &st); isErr {
		t.Fatal("get_status failed")
	}
	if !st.Connected || len(st.OpenZones) != 1 || st.OpenZones[0].Name != "Back Door" || len(st.Partitions) == 0 {
		t.Errorf("get_status = %+v", st)
	}
	if !strings.Contains(st.Summary, "1 zone open: Back Door") {
		t.Errorf("summary = %q", st.Summary)
	}

	var zl struct {
		Zones []struct {
			Number int  `json:"number"`
			Open   bool `json:"open"`
		} `json:"zones"`
	}
	call(t, cs, "list_zones", nil, &zl)
	if len(zl.Zones) != 2 { // only the named ones
		t.Errorf("list_zones (named) = %+v", zl)
	}
	call(t, cs, "list_zones", map[string]any{"filter": "open"}, &zl)
	if len(zl.Zones) != 1 || zl.Zones[0].Number != 3 {
		t.Errorf("list_zones open = %+v", zl)
	}
	if text, isErr := call(t, cs, "list_zones", map[string]any{"filter": "bogus"}, nil); !isErr || !strings.Contains(text, "filter must be") {
		t.Errorf("bad filter = %q, %v", text, isErr)
	}

	// Zones by name or number, as a number or a string.
	for _, arg := range []any{"back door", 3, "3"} {
		var z struct {
			Number int `json:"number"`
		}
		if text, isErr := call(t, cs, "get_zone", map[string]any{"zone": arg}, &z); isErr || z.Number != 3 {
			t.Errorf("get_zone %v = %+v (%s)", arg, z, text)
		}
	}
	if text, isErr := call(t, cs, "get_zone", map[string]any{"zone": "Attic"}, nil); !isErr || !strings.Contains(text, "no zone named") {
		t.Errorf("get_zone Attic = %q", text)
	}

	var al struct {
		Activity []struct {
			Event string `json:"event"`
			Zone  int    `json:"zone"`
		} `json:"activity"`
	}
	call(t, cs, "get_activity", map[string]any{"zone": "Back Door", "limit": 5}, &al)
	if len(al.Activity) == 0 || al.Activity[0].Event != "zone_open" || al.Activity[0].Zone != 3 {
		t.Errorf("get_activity = %+v", al)
	}

	var kp struct {
		LCD []string `json:"lcd"`
	}
	if _, isErr := call(t, cs, "get_keypad", nil, &kp); isErr || len(kp.LCD) != 2 {
		t.Errorf("get_keypad = %+v", kp)
	}

	// The state resource.
	res, err := cs.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "dsc://state"})
	if err != nil || len(res.Contents) != 1 || !strings.Contains(res.Contents[0].Text, `"Back Door"`) {
		t.Errorf("read dsc://state = %v, %v", res, err)
	}
}

func TestCommands(t *testing.T) {
	e := start(t, true, "")
	cs := e.connect("", nil)
	if got := toolNames(t, cs); !slices.Contains(got, "arm") || !slices.Contains(got, "disarm") ||
		!slices.Contains(got, "trigger_output") || slices.Contains(got, "panic") {
		t.Errorf("tools = %v", got)
	}

	var r struct {
		Result    string `json:"result"`
		Confirmed bool   `json:"confirmed"`
	}
	text, isErr := call(t, cs, "arm", map[string]any{"partition": "House", "mode": "stay"}, &r)
	if isErr || !r.Confirmed || !strings.Contains(text, "House is now armed stay") {
		t.Errorf("arm = %q %+v", text, r)
	}
	if p, _ := e.d.Panel().Partition(1); !p.Armed {
		t.Error("partition 1 not armed")
	}

	text, isErr = call(t, cs, "disarm", map[string]any{"partition": 1, "code": "9999"}, nil)
	if !isErr || !strings.Contains(text, "rejected the access code") {
		t.Errorf("disarm with a wrong code = %q, %v", text, isErr)
	}
	text, isErr = call(t, cs, "disarm", map[string]any{"partition": 1, "code": it100test.DefaultAccessCode}, &r)
	if isErr || !r.Confirmed || strings.Contains(text, "armed") {
		t.Errorf("disarm = %q %+v", text, r)
	}

	if text, isErr := call(t, cs, "arm", map[string]any{"partition": 1, "mode": "bogus"}, nil); !isErr || !strings.Contains(text, "mode must be") {
		t.Errorf("arm bogus = %q", text)
	}
	if text, isErr := call(t, cs, "trigger_output", map[string]any{"partition": 1, "output": 2}, nil); isErr {
		t.Errorf("trigger_output = %q", text)
	}

	// With the IT-100 down, commands fail at once.
	e.sim.SetDialError(context.DeadlineExceeded)
	e.sim.Disconnect()
	waitFor(t, "link down", func() bool { return !e.d.View().Connected() })
	if text, isErr := call(t, cs, "arm", map[string]any{"partition": 1, "mode": "away"}, nil); !isErr || !strings.Contains(text, "not connected") {
		t.Errorf("arm while down = %q", text)
	}
}

func TestAuth(t *testing.T) {
	e := start(t, false, token)
	resp, err := e.srv.Client().Post(e.srv.URL+"/mcp", "application/json",
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("without a token: %d, want 401", resp.StatusCode)
	}
	cs := e.connect(token, nil)
	if _, isErr := call(t, cs, "get_status", nil, nil); isErr {
		t.Error("get_status with a token failed")
	}
}

func TestStateSubscription(t *testing.T) {
	e := start(t, false, "")
	updated := make(chan string, 8)
	cs := e.connect("", &mcp.ClientOptions{
		ResourceUpdatedHandler: func(_ context.Context, r *mcp.ResourceUpdatedNotificationRequest) {
			updated <- r.Params.URI
		},
	})
	if err := cs.Subscribe(t.Context(), &mcp.SubscribeParams{URI: "dsc://state"}); err != nil {
		t.Fatal(err)
	}
	if err := e.sim.OpenZone(5); err != nil {
		t.Fatal(err)
	}
	select {
	case uri := <-updated:
		if uri != "dsc://state" {
			t.Errorf("updated %q", uri)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no resource update after a zone change")
	}
}
