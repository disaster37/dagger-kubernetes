package handler

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
)

// writeTokenFile creates a metrics token file and returns its path.
func writeTokenFile(t *testing.T, token string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte(token+"\n"), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}
	return path
}

// bindMetricsListener binds the /metrics test listener without serving yet, so
// a test can publish the port (e.g. s.internalControlPort) BEFORE any request
// handler can read it — the production Server only ever writes that field
// before a listener serves, and writing it after Spin is a data race.
func bindMetricsListener(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return ln
}

// serveMetrics serves /metrics from a pre-bound listener so the
// internal-listener bypass (which compares the connection's local port) and the
// Prometheus adapter both run for real. It returns the base URL.
func serveMetrics(t *testing.T, s *Server, ln net.Listener) string {
	t.Helper()
	h := server.Default(server.WithListener(ln))
	h.GET("/metrics", s.handleMetrics)
	go h.Spin()
	time.Sleep(100 * time.Millisecond)
	return fmt.Sprintf("http://%s", ln.Addr().String())
}

// TestMetricsAuthMatrix covers SEC-005: the scrape endpoint requires the bearer
// token by default, answers 503 when a required token is not configured, and
// skips the token only on the mTLS-enforced internal listener.
func TestMetricsAuthMatrix(t *testing.T) {
	tokenFile := writeTokenFile(t, "s3cret-metrics-token")

	cases := []struct {
		name       string
		requireAut bool
		tokenFile  string
		bearer     string
		internal   bool
		want       int
	}{
		{name: "correct token is accepted", requireAut: true, tokenFile: tokenFile, bearer: "Bearer s3cret-metrics-token", want: http.StatusOK},
		{name: "wrong token is rejected", requireAut: true, tokenFile: tokenFile, bearer: "Bearer nope", want: http.StatusUnauthorized},
		{name: "missing token is rejected", requireAut: true, tokenFile: tokenFile, want: http.StatusUnauthorized},
		{name: "wrong scheme is rejected", requireAut: true, tokenFile: tokenFile, bearer: "Basic s3cret-metrics-token", want: http.StatusUnauthorized},
		{name: "required but unconfigured fails closed", requireAut: true, tokenFile: "", bearer: "Bearer anything", want: http.StatusServiceUnavailable},
		{name: "unreadable token file fails closed", requireAut: true, tokenFile: filepath.Join(t.TempDir(), "missing"), bearer: "Bearer anything", want: http.StatusServiceUnavailable},
		{name: "explicit opt-out serves without a token", requireAut: false, tokenFile: "", want: http.StatusOK},
		{name: "internal listener bypasses the token", requireAut: true, tokenFile: tokenFile, internal: true, want: http.StatusOK},
		{name: "internal listener needs no token file", requireAut: true, tokenFile: "", internal: true, want: http.StatusOK},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t)
			s := env.server
			s.cfg.MetricsRequireAuth = tc.requireAut
			s.cfg.MetricsAuthTokenFile = tc.tokenFile
			ln := bindMetricsListener(t)
			if tc.internal {
				s.internalControlPort = ln.Addr().(*net.TCPAddr).Port
			}
			base := serveMetrics(t, s, ln)

			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, base+"/metrics", http.NoBody)
			if err != nil {
				t.Fatalf("build request: %v", err)
			}
			if tc.bearer != "" {
				req.Header.Set("Authorization", tc.bearer)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("GET /metrics: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != tc.want {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.want)
			}
			if tc.want == http.StatusUnauthorized && resp.Header.Get("WWW-Authenticate") == "" {
				t.Fatal("a 401 must advertise the bearer challenge")
			}
		})
	}
}

// TestControlServerOptionsEnforceTimeouts proves the SEC-004 timeouts are
// actually applied to the control listener built by controlServerOptions: an
// idle keep-alive connection is closed within the configured idle timeout, while
// a slowly-streamed request body that progresses inside the read timeout still
// completes. The listener is wrapped by the SEC-004 connection guard exactly as
// configure() wraps it.
func TestControlServerOptionsEnforceTimeouts(t *testing.T) {
	env := newTestEnv(t)
	s := env.server
	s.cfg.ControlReadTimeout = 2 * time.Second
	s.cfg.ControlWriteTimeout = 2 * time.Second
	s.cfg.ControlIdleTimeout = 300 * time.Millisecond
	s.cfg.ControlKeepAliveTimeout = 300 * time.Millisecond
	s.cfg.MaxControlConns = 8

	body := make(chan struct{}, 1)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	opts, err := s.controlServerOptions(s.guardFor(false).wrapListener(ln))
	if err != nil {
		t.Fatalf("control server options: %v", err)
	}
	h := server.Default(opts...)
	h.POST("/upload", func(_ context.Context, c *app.RequestContext) {
		body <- struct{}{}
		c.SetStatusCode(http.StatusOK)
	})
	go h.Spin()
	time.Sleep(100 * time.Millisecond)

	// A streamed upload that pauses between chunks fits inside the read timeout
	// and must still be served (streaming bodies are not buffered up front).
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.Write([]byte("POST /upload HTTP/1.1\r\nHost: control\r\nContent-Length: 6\r\n\r\n")); err != nil {
		t.Fatalf("write headers: %v", err)
	}
	for _, chunk := range []string{"abc", "def"} {
		time.Sleep(50 * time.Millisecond)
		if _, err := conn.Write([]byte(chunk)); err != nil {
			t.Fatalf("write chunk: %v", err)
		}
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("streamed upload status = %d, want 200", resp.StatusCode)
	}

	// An idle keep-alive connection is closed by the server instead of pinning
	// a slot forever (the slow-client hole). This is the idle/read timeout the
	// pinned standard transporter applies to a connection that has already
	// served a request: the same configuration the production TLS listener has.
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	start := time.Now()
	if _, err := io.Copy(io.Discard, conn); err != nil {
		if errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("idle connection still open after %v, want closure within the idle timeout", time.Since(start))
		}
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("idle connection closed after %v, want within the configured idle timeout", elapsed)
	}
}

// TestValidateMetricsAuthStartup pins the SEC-005 (plan §8) startup contract:
// with metrics auth required, a missing, unreadable or empty token file aborts
// startup; a readable non-empty file passes; and the explicit dev/test opt-out
// (metrics_require_auth=false) skips the check entirely.
func TestValidateMetricsAuthStartup(t *testing.T) {
	valid := writeTokenFile(t, "s3cret-metrics-token")
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(empty, []byte("   \n"), 0o600); err != nil {
		t.Fatalf("write empty token file: %v", err)
	}
	unreadable := filepath.Join(t.TempDir(), "missing")

	cases := []struct {
		name      string
		require   bool
		tokenFile string
		wantErr   bool
	}{
		{name: "valid token file passes", require: true, tokenFile: valid},
		{name: "missing token file fails startup", require: true, tokenFile: unreadable, wantErr: true},
		{name: "empty token file fails startup", require: true, tokenFile: empty, wantErr: true},
		{name: "unconfigured token file fails startup", require: true, tokenFile: "", wantErr: true},
		{name: "explicit opt-out needs no token file", require: false, tokenFile: ""},
		{name: "explicit opt-out tolerates a broken path", require: false, tokenFile: unreadable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateMetricsAuthStartup(tc.require, tc.tokenFile)
			if tc.wantErr && err == nil {
				t.Fatalf("ValidateMetricsAuthStartup(%v, %q) = nil, want an error", tc.require, tc.tokenFile)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("ValidateMetricsAuthStartup(%v, %q) = %v, want nil", tc.require, tc.tokenFile, err)
			}
		})
	}
}
