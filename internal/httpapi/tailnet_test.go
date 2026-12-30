package httpapi_test

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/adamroach/go-dsc/internal/eventbus"
	"github.com/adamroach/go-dsc/internal/httpapi"
	"github.com/adamroach/go-dsc/internal/view"
	"github.com/adamroach/go-dsc/it100"
	"github.com/adamroach/go-dsc/it100/it100test"
	"github.com/adamroach/go-dsc/panel"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestServeTailnet(t *testing.T) {
	const caller = "203.0.113.9:4321"
	core, logs := observer.New(zap.InfoLevel)
	// The certificate files must not matter: the listener does TLS.
	s := httpapi.New(httpapi.Options{
		View: view.New(view.Options{
			Panel: panel.New(), Commands: it100.New(it100test.New()), Bus: eventbus.NewBus(zap.NewNop()),
		}),
		Log: zap.New(core), Token: token,
		CertFile: "missing", KeyFile: "missing",
		MCP: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}),
	})
	certs := httptest.NewUnstartedServer(nil)
	certs.StartTLS()
	defer certs.Close()

	for _, public := range []bool{true, false} {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			done <- s.ServeTailnet(ctx, tls.NewListener(ln, certs.TLS), func(c net.Conn) (string, bool) {
				if _, ok := c.(*tls.Conn); !ok {
					t.Errorf("source got a %T", c)
				}
				return caller, public
			})
		}()
		status := func(path string) int {
			req, _ := http.NewRequestWithContext(t.Context(), "GET", "https://"+ln.Addr().String()+path, nil)
			req.Host = "dscd.example.ts.net"
			req.Header.Set("Authorization", "Bearer "+token)
			// Not from a proxy, so not to be believed.
			req.Header.Set("X-Forwarded-For", "127.0.0.1")
			resp, err := certs.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			io.Copy(io.Discard, resp.Body)
			return resp.StatusCode
		}
		if got := status("/api/v1/session"); got != 200 {
			t.Errorf("public %v: /api/v1/session = %d", public, got)
		}
		want := 200
		if public {
			want = 404
		}
		for _, path := range []string{"/", "/app.js", "/healthz", "/mcp"} {
			if got := status(path); got != want {
				t.Errorf("public %v: %s = %d, want %d", public, path, got, want)
			}
		}
		cancel()
		if err := <-done; err != nil {
			t.Errorf("ServeTailnet = %v", err)
		}
	}
	refused := logs.FilterMessage("refused a request from the internet").All()
	if len(refused) == 0 || refused[0].ContextMap()["remote"] != caller {
		t.Errorf("refusals logged: %v", refused)
	}
}
