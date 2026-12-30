package httpapi_test

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/adamroach/go-dsc/internal/eventbus"
	"github.com/adamroach/go-dsc/internal/httpapi"
	"github.com/adamroach/go-dsc/internal/view"
	"github.com/adamroach/go-dsc/it100"
	"github.com/adamroach/go-dsc/it100/it100test"
	"github.com/adamroach/go-dsc/panel"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func newView() *view.Service {
	return view.New(view.Options{
		Panel: panel.New(), Commands: it100.New(it100test.New()), Bus: eventbus.NewBus(zap.NewNop()),
	})
}

func TestServeTailnet(t *testing.T) {
	core, logs := observer.New(zap.DebugLevel)
	// The certificate files must not matter: the listener does TLS.
	s := httpapi.New(httpapi.Options{
		View: newView(), Log: zap.New(core), Token: token, CertFile: "missing", KeyFile: "missing",
		MCP: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
	})
	certs := httptest.NewUnstartedServer(nil)
	certs.StartTLS()
	defer certs.Close()

	for public, want := range map[bool]int{true: http.StatusNotFound, false: http.StatusOK} {
		t.Run(fmt.Sprintf("public=%v", public), func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() {
				done <- s.ServeTailnet(ctx, tls.NewListener(ln, certs.TLS), func(net.Conn) bool { return public })
			}()
			status := func(path string) int {
				t.Helper()
				req, _ := http.NewRequestWithContext(t.Context(), "GET", "https://"+ln.Addr().String()+path, nil)
				req.Host = "dscd.example.ts.net"
				req.Header.Set("Authorization", "Bearer "+token)
				resp, err := certs.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				io.Copy(io.Discard, resp.Body)
				return resp.StatusCode
			}
			if got := status("/api/v1/session"); got != http.StatusOK {
				t.Errorf("/api/v1/session = %d", got)
			}
			for _, path := range []string{"/", "/app.js", "/healthz", "/mcp"} {
				if got := status(path); got != want {
					t.Errorf("%s = %d, want %d", path, got, want)
				}
			}
			if got := status("/" + strings.Repeat("x", 64<<10)); got != http.StatusRequestHeaderFieldsTooLarge {
				t.Errorf("huge request = %d", got)
			}
			status("/" + strings.Repeat("x", 4<<10))
			cancel()
			if err := <-done; err != nil {
				t.Errorf("ServeTailnet = %v", err)
			}
		})
	}
	refused := logs.FilterMessage("refused a request from the internet").All()
	if len(refused) != 5 {
		t.Errorf("%d refusals logged, want 5", len(refused))
	}
	for _, e := range refused {
		if path := e.ContextMap()["path"].(string); e.Level != zap.DebugLevel || len(path) > 100 {
			t.Errorf("logged at %v with a path of %d bytes", e.Level, len(path))
		}
	}
}

func TestTokenChangeEndsStreams(t *testing.T) {
	for _, path := range []string{"/api/v1/events", "/mcp"} {
		t.Run(path, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := httpapi.New(httpapi.Options{
					View: newView(), Token: token,
					// Like the MCP SDK's stream, open until the request ends.
					MCP: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						http.NewResponseController(w).Flush()
						<-r.Context().Done()
					}),
				})
				srv := httptest.NewTestServer(t, s.Handler())
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				req, _ := http.NewRequestWithContext(ctx, "GET", "http://localhost"+path, nil)
				req.Header.Set("Authorization", "Bearer "+token)
				stream, err := srv.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				if stream.StatusCode != http.StatusOK {
					t.Fatal(stream.Status)
				}
				ended := false
				go func() {
					defer stream.Body.Close()
					io.Copy(io.Discard, stream.Body)
					ended = true
				}()

				s.SetToken(token)
				synctest.Wait()
				if ended {
					t.Error("the stream ended with an unchanged token")
				}
				s.SetToken(token + "-new")
				synctest.Wait()
				if !ended {
					t.Error("the stream outlived its token")
				}
			})
		})
	}
}
