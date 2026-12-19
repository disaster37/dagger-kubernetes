package handler

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/config"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
	"github.com/cloudwego/hertz/pkg/route"
	"github.com/disaster37/go-raft/httpext"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/repository"
)

// fakeLeaderInfo implements leaderInfo for tests.
type fakeLeaderInfo struct {
	leader bool
	addr   string
}

func (f *fakeLeaderInfo) IsLeader() bool        { return f.leader }
func (f *fakeLeaderInfo) LeaderAddress() string { return f.addr }

type fakeCleanLeaderInfo struct {
	addr   string
	leader atomic.Bool
	clean  atomic.Bool
}

func (f *fakeCleanLeaderInfo) IsLeader() bool        { return f.leader.Load() }
func (f *fakeCleanLeaderInfo) LeaderAddress() string { return f.addr }
func (f *fakeCleanLeaderInfo) IsCleanState() bool    { return f.clean.Load() }

// leaderBackend is an httptest leader that records the last forwarded request.
// It serves TLS with a leaf minted by mintingCA so tests can point the
// forward hop's verification pool at the same CA (ADR-041).
type leaderBackend struct {
	srv       *httptest.Server
	mintingCA *repository.MintingCA

	mu        sync.Mutex
	hits      int
	method    string
	path      string
	body      string
	forwarded string
}

// newLeaderBackend builds a TLS leader backend: the leaf covers 127.0.0.1 +
// localhost (the dialed host) and is signed by a fresh minting CA the test
// injects via s.mintingCA.
func newLeaderBackend(t *testing.T) *leaderBackend {
	t.Helper()
	ca, err := repository.NewMintingCA(time.Hour)
	if err != nil {
		t.Fatalf("NewMintingCA: %v", err)
	}
	certPEM, keyPEM, err := ca.IssuePeerCertificate(
		"supervisor-internal", "dagger-kubernetes",
		[]string{"localhost"},
		[]net.IP{net.ParseIP("127.0.0.1")},
		time.Hour,
	)
	if err != nil {
		t.Fatalf("IssuePeerCertificate: %v", err)
	}
	leaf, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatalf("X509KeyPair: %v", err)
	}

	lb := &leaderBackend{mintingCA: ca}
	lb.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		lb.mu.Lock()
		lb.hits++
		lb.method = r.Method
		lb.path = r.URL.RequestURI()
		lb.body = string(b)
		lb.forwarded = r.Header.Get(leaderForwardedHeader)
		lb.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("from-leader"))
	}))
	lb.srv.TLS = &tls.Config{Certificates: []tls.Certificate{leaf}}
	lb.srv.StartTLS()
	t.Cleanup(lb.srv.Close)
	return lb
}

// hostPort returns the backend's host:port.
func (lb *leaderBackend) hostPort() string {
	return strings.TrimPrefix(lb.srv.URL, "https://")
}

func (lb *leaderBackend) snapshot() (hits int, method, path, body, forwarded string) {
	lb.mu.Lock()
	defer lb.mu.Unlock()
	return lb.hits, lb.method, lb.path, lb.body, lb.forwarded
}

func (lb *leaderBackend) reset() {
	lb.mu.Lock()
	defer lb.mu.Unlock()
	lb.hits, lb.method, lb.path, lb.body, lb.forwarded = 0, "", "", "", ""
}

// newLeaderForwardEngine builds a route engine with the leader-forward
// middleware and a catch-all local handler that echoes the request.
func newLeaderForwardEngine(s *Server) *route.Engine {
	e := route.NewEngine(config.NewOptions(nil))
	e.Use(s.leaderForward(true))
	e.Any("/*path", func(_ context.Context, c *app.RequestContext) {
		c.String(consts.StatusOK, "local:%s:%s", string(c.Method()), string(c.Path()))
	})
	return e
}

func TestLeaderPinnedRoute(t *testing.T) {
	tests := []struct {
		method string
		path   string
		want   bool
	}{
		{"POST", "/api/v1/users", true},
		{"PUT", "/api/v1/users/1", true},
		{"DELETE", "/api/v1/users/1", true},
		{"PATCH", "/api/v1/users/1", true},
		{"POST", "/v1/engines", true},
		{"POST", "/v1/logs", true},
		{"POST", "/v1/traces", true},
		{"GET", "/api/v1/traces/abc/live", true},
		// The list-level SSE stream matches the same prefix/suffix rule.
		{"GET", "/api/v1/traces/live", true},
		{"GET", "/api/v1/fleet/v0.19.0/purge-cache", true},
		// OAuth callbacks are GETs that perform Raft writes (EnsureOAuthUser
		// + group reconciliation), so they must be leader-pinned. The
		// provider-specific login GETs are read-only and follower-safe.
		{"GET", "/api/v1/auth/oauth/github/callback", true},
		{"GET", "/api/v1/auth/oauth/oidc/callback", true},
		{"GET", "/api/v1/auth/oauth/github/login", false},
		{"GET", "/api/v1/auth/oauth/oidc/login", false},
		{"GET", "/api/v1/auth/providers", false},
		{"GET", "/api/v1/traces", false},
		{"GET", "/api/v1/traces/abc", false},
		{"GET", "/api/v1/traces/abc/logs", false},
		{"GET", "/api/v1/traces/abc/metrics", false},
		{"GET", "/api/v1/fleet", false},
		{"GET", "/api/v1/fleet/v0.19.0", false},
		{"GET", "/api/v1/status", false},
		{"GET", "/api/v1/users", false},
		{"HEAD", "/api/v1/status", false},
		{"OPTIONS", "/api/v1/status", false},
	}
	for _, tc := range tests {
		if got := leaderPinnedRoute(tc.method, tc.path); got != tc.want {
			t.Errorf("leaderPinnedRoute(%q, %q) = %v, want %v", tc.method, tc.path, got, tc.want)
		}
	}
}

func TestLeaderForwardRouting(t *testing.T) {
	backend := newLeaderBackend(t)
	backendHostPort := backend.hostPort()
	_, backendPort, err := net.SplitHostPort(backendHostPort)
	if err != nil {
		t.Fatalf("split backend host:port: %v", err)
	}

	// A closed port for the transport-error case.
	deadLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen dead: %v", err)
	}
	deadAddr := deadLn.Addr().String()
	_ = deadLn.Close()
	_, deadPortStr, err := net.SplitHostPort(deadAddr)
	if err != nil {
		t.Fatalf("split dead host:port: %v", err)
	}
	deadPort, err := strconv.Atoi(deadPortStr)
	if err != nil {
		t.Fatalf("parse dead port: %v", err)
	}

	env := newTestEnv(t)
	s := env.server
	s.mintingCA = backend.mintingCA
	s.internalControlPort, err = strconv.Atoi(backendPort)
	if err != nil {
		t.Fatalf("parse backend port: %v", err)
	}
	e := newLeaderForwardEngine(s)

	tests := []struct {
		name          string
		leader        bool
		addr          string
		deadPort      bool
		method        string
		path          string
		body          string
		forwardHeader bool
		wantStatus    int
		wantBody      string
		wantForwarded bool
	}{
		{
			name:       "leader serves locally",
			leader:     true,
			addr:       backendHostPort,
			method:     "POST",
			path:       "/api/v1/users",
			body:       "payload",
			wantStatus: http.StatusOK,
			wantBody:   "local:POST:/api/v1/users",
		},
		{
			name:       "follower serves a read locally",
			leader:     false,
			addr:       backendHostPort,
			method:     "GET",
			path:       "/api/v1/traces/xyz",
			wantStatus: http.StatusOK,
			wantBody:   "local:GET:/api/v1/traces/xyz",
		},
		{
			name:          "follower forwards a write",
			leader:        false,
			addr:          backendHostPort,
			method:        "POST",
			path:          "/api/v1/users",
			body:          "payload",
			wantStatus:    http.StatusOK,
			wantBody:      "from-leader",
			wantForwarded: true,
		},
		{
			name:          "follower forwards SSE live (GET, leader-pinned)",
			leader:        false,
			addr:          backendHostPort,
			method:        "GET",
			path:          "/api/v1/traces/xyz/live",
			wantStatus:    http.StatusOK,
			wantBody:      "from-leader",
			wantForwarded: true,
		},
		{
			name:          "follower forwards pipelines-live stream (GET, leader-pinned)",
			leader:        false,
			addr:          backendHostPort,
			method:        "GET",
			path:          "/api/v1/traces/live",
			wantStatus:    http.StatusOK,
			wantBody:      "from-leader",
			wantForwarded: true,
		},
		{
			name:          "follower forwards purge-cache status (GET, leader-pinned)",
			leader:        false,
			addr:          backendHostPort,
			method:        "GET",
			path:          "/api/v1/fleet/v0.19.0/purge-cache",
			wantStatus:    http.StatusOK,
			wantBody:      "from-leader",
			wantForwarded: true,
		},
		{
			name:          "follower forwards github oauth callback (GET, Raft write)",
			leader:        false,
			addr:          backendHostPort,
			method:        "GET",
			path:          "/api/v1/auth/oauth/github/callback?code=abc&state=xyz",
			wantStatus:    http.StatusOK,
			wantBody:      "from-leader",
			wantForwarded: true,
		},
		{
			name:          "follower forwards oidc oauth callback (GET, Raft write)",
			leader:        false,
			addr:          backendHostPort,
			method:        "GET",
			path:          "/api/v1/auth/oauth/oidc/callback?code=abc&state=xyz",
			wantStatus:    http.StatusOK,
			wantBody:      "from-leader",
			wantForwarded: true,
		},
		{
			name:          "already-forwarded served locally",
			leader:        false,
			addr:          backendHostPort,
			method:        "POST",
			path:          "/api/v1/users",
			body:          "payload",
			forwardHeader: true,
			wantStatus:    http.StatusOK,
			wantBody:      "local:POST:/api/v1/users",
		},
		{
			name:       "no leader known",
			leader:     false,
			addr:       "",
			method:     "POST",
			path:       "/api/v1/users",
			body:       "payload",
			wantStatus: http.StatusServiceUnavailable,
			wantBody:   `{"message":"no raft leader available"}`,
		},
		{
			name:       "leader unreachable",
			leader:     false,
			addr:       deadAddr,
			deadPort:   true,
			method:     "POST",
			path:       "/api/v1/users",
			body:       "payload",
			wantStatus: http.StatusBadGateway,
			wantBody:   `{"message":"leader unreachable"}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			backend.reset()
			s.leaderInfo = &fakeLeaderInfo{leader: tc.leader, addr: tc.addr}
			if tc.deadPort {
				s.internalControlPort = deadPort
				t.Cleanup(func() {
					s.internalControlPort, _ = strconv.Atoi(backendPort)
				})
			} else {
				s.internalControlPort, _ = strconv.Atoi(backendPort)
			}

			var body *ut.Body
			if tc.body != "" {
				body = &ut.Body{Body: strings.NewReader(tc.body), Len: len(tc.body)}
			}
			var headers []ut.Header
			if tc.forwardHeader {
				headers = append(headers, ut.Header{Key: leaderForwardedHeader, Value: "1"})
			}
			resp := ut.PerformRequest(e, tc.method, tc.path, body, headers...)
			if got := resp.Result().StatusCode(); got != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body %s)", got, tc.wantStatus, resp.Result().Body())
			}
			if got := strings.TrimSpace(string(resp.Result().Body())); got != tc.wantBody {
				t.Fatalf("body = %q, want %q", got, tc.wantBody)
			}

			hits, method, path, gotBody, forwarded := backend.snapshot()
			if tc.wantForwarded {
				if hits != 1 {
					t.Fatalf("backend hits = %d, want 1", hits)
				}
				if method != tc.method || path != tc.path {
					t.Fatalf("backend got %s %s, want %s %s", method, path, tc.method, tc.path)
				}
				if gotBody != tc.body {
					t.Fatalf("backend body = %q, want %q", gotBody, tc.body)
				}
				if forwarded != "1" {
					t.Fatalf("backend forwarded header = %q, want 1", forwarded)
				}
			} else if hits != 0 {
				t.Fatalf("backend must not be hit for a locally-served request, hits = %d", hits)
			}
		})
	}
}

func TestLeaderForwardCleanStateBarrier(t *testing.T) {
	policy := func(budget time.Duration) domain.ForwardRetryConfig {
		return domain.ForwardRetryConfig{
			Enabled: true, MaxAttempts: 3, PerAttemptTimeout: time.Second,
			TotalBudget: budget, RetryAfterSeconds: 2,
		}
	}

	t.Run("leader waits for FSM catch-up", func(t *testing.T) {
		env := newTestEnv(t)
		s := env.server
		info := &fakeCleanLeaderInfo{}
		info.leader.Store(true)
		s.leaderInfo = info
		s.cfg.ForwardRetry = policy(500 * time.Millisecond)
		e := newLeaderForwardEngine(s)
		timer := time.AfterFunc(60*time.Millisecond, func() { info.clean.Store(true) })
		defer timer.Stop()

		started := time.Now()
		resp := ut.PerformRequest(e, "POST", "/api/v1/users", nil)
		if resp.Result().StatusCode() != consts.StatusOK {
			t.Fatalf("status = %d, want 200 (body %s)", resp.Result().StatusCode(), resp.Result().Body())
		}
		if elapsed := time.Since(started); elapsed < 40*time.Millisecond {
			t.Fatalf("served after %s without waiting for clean state", elapsed)
		}
	})

	t.Run("catch-up wait is independent of retry enablement", func(t *testing.T) {
		env := newTestEnv(t)
		s := env.server
		info := &fakeCleanLeaderInfo{}
		info.leader.Store(true)
		s.leaderInfo = info
		s.cfg.ForwardRetry = policy(500 * time.Millisecond)
		s.cfg.ForwardRetry.Enabled = false
		e := newLeaderForwardEngine(s)
		timer := time.AfterFunc(60*time.Millisecond, func() { info.clean.Store(true) })
		defer timer.Stop()

		resp := ut.PerformRequest(e, "POST", "/api/v1/users", nil)
		if resp.Result().StatusCode() != consts.StatusOK {
			t.Fatalf("status = %d, want 200 after catch-up with retries disabled (body %s)", resp.Result().StatusCode(), resp.Result().Body())
		}
	})

	t.Run("trusted marker waits on a catching-up follower", func(t *testing.T) {
		env := newTestEnv(t)
		s := env.server
		info := &fakeCleanLeaderInfo{}
		s.leaderInfo = info
		s.cfg.ForwardRetry = policy(500 * time.Millisecond)
		e := newLeaderForwardEngine(s)
		timer := time.AfterFunc(60*time.Millisecond, func() { info.clean.Store(true) })
		defer timer.Stop()

		resp := ut.PerformRequest(e, "POST", "/api/v1/users", nil,
			ut.Header{Key: leaderForwardedHeader, Value: "1"})
		if resp.Result().StatusCode() != consts.StatusOK {
			t.Fatalf("status = %d, want 200 after catch-up (body %s)", resp.Result().StatusCode(), resp.Result().Body())
		}
	})

	t.Run("unclean local serve times out as no leader", func(t *testing.T) {
		env := newTestEnv(t)
		s := env.server
		info := &fakeCleanLeaderInfo{}
		info.leader.Store(true)
		s.leaderInfo = info
		s.cfg.ForwardRetry = policy(60 * time.Millisecond)
		e := newLeaderForwardEngine(s)

		resp := ut.PerformRequest(e, "POST", "/api/v1/users", nil)
		if resp.Result().StatusCode() != consts.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503 (body %s)", resp.Result().StatusCode(), resp.Result().Body())
		}
		if got := string(resp.Result().Header.Peek("Retry-After")); got != "2" {
			t.Fatalf("Retry-After = %q, want 2", got)
		}
		if !strings.Contains(string(resp.Result().Body()), "raft state is catching up") {
			t.Fatalf("body = %q, want catch-up error", resp.Result().Body())
		}
		counter := s.metrics.LeaderForwardTotal.WithLabelValues("POST", "catching_up")
		if got := testutil.ToFloat64(counter); got != 1 {
			t.Fatalf("catching_up metric = %v, want 1", got)
		}
	})

	t.Run("leadership loss during wait falls through to forward", func(t *testing.T) {
		env := newTestEnv(t)
		s := env.server
		info := &fakeCleanLeaderInfo{addr: "127.0.0.1:8082"}
		info.leader.Store(true)
		s.leaderInfo = info
		s.internalControlPort = 8082
		s.cfg.ForwardRetry = policy(500 * time.Millisecond)
		fake := &fakeForwarder{}
		s.forwardFn = fake.forward
		e := newLeaderForwardEngine(s)
		timer := time.AfterFunc(60*time.Millisecond, func() { info.leader.Store(false) })
		defer timer.Stop()

		resp := ut.PerformRequest(e, "POST", "/api/v1/users", nil)
		if resp.Result().StatusCode() != consts.StatusOK || string(resp.Result().Body()) != "from-leader" {
			t.Fatalf("response = %d %q, want forwarded 200", resp.Result().StatusCode(), resp.Result().Body())
		}
		if fake.attempts != 1 {
			t.Fatalf("forward attempts = %d, want 1", fake.attempts)
		}
	})

	t.Run("follower-safe GET never waits for clean state", func(t *testing.T) {
		env := newTestEnv(t)
		s := env.server
		s.leaderInfo = &fakeCleanLeaderInfo{}
		s.cfg.ForwardRetry = policy(60 * time.Millisecond)
		e := newLeaderForwardEngine(s)

		resp := ut.PerformRequest(e, "GET", "/api/v1/status", nil)
		if resp.Result().StatusCode() != consts.StatusOK {
			t.Fatalf("status = %d, want immediate local 200", resp.Result().StatusCode())
		}
	})
}

func TestLeaderForwardCleanStateWaitHonorsContext(t *testing.T) {
	env := newTestEnv(t)
	s := env.server
	info := &fakeCleanLeaderInfo{}
	info.leader.Store(true)
	s.leaderInfo = info
	s.cfg.ForwardRetry = domain.ForwardRetryConfig{
		Enabled: true, MaxAttempts: 3, TotalBudget: 5 * time.Second,
	}
	var c app.RequestContext
	c.Request.Header.SetMethod("POST")
	c.Request.URI().SetPath("/api/v1/users")
	ctx, cancel := context.WithCancel(context.Background())
	timer := time.AfterFunc(20*time.Millisecond, cancel)
	defer timer.Stop()
	defer cancel()

	started := time.Now()
	local, err := s.localServeReady(ctx, &c, "", true)
	if local || !errors.Is(err, context.Canceled) {
		t.Fatalf("local = %v, error = %v, want false/context.Canceled", local, err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("cancellation took %s; clean-state wait did not honor the context", elapsed)
	}
}

func TestForwarderTarget(t *testing.T) {
	env := newTestEnv(t)
	s := env.server

	tests := []struct {
		name       string
		port       int
		leaderAddr string
		wantScheme string
		wantHost   string
		wantOK     bool
		wantErr    bool
	}{
		{
			name:       "internal port https",
			port:       8082,
			leaderAddr: "pod-0.headless.ns.svc.cluster.local:8081",
			wantScheme: "https",
			wantHost:   "pod-0.headless.ns.svc.cluster.local:8082",
			wantOK:     true,
		},
		{
			name:       "svc-short leader address",
			port:       8082,
			leaderAddr: "pod-1.headless.ns.svc:8081",
			wantScheme: "https",
			wantHost:   "pod-1.headless.ns.svc:8082",
			wantOK:     true,
		},
		{
			name:       "no leader address",
			port:       8082,
			leaderAddr: "",
			wantOK:     true,
			wantErr:    true,
		},
		{
			name:       "malformed leader address",
			port:       8082,
			leaderAddr: "not-a-hostport",
			wantOK:     true,
			wantErr:    true,
		},
		{
			name:       "internal port not derived",
			port:       0,
			leaderAddr: "pod-0.headless.ns.svc:8081",
			wantOK:     false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s.internalControlPort = tc.port
			s.leaderInfo = &fakeLeaderInfo{leader: false, addr: tc.leaderAddr}
			fwd, ok := s.getOrBuildForwarder()
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if !ok {
				return
			}
			scheme, host, err := fwd.Target()
			if tc.wantErr {
				if err == nil {
					t.Fatalf("Target() = %s://%s, want error", scheme, host)
				}
				return
			}
			if err != nil {
				t.Fatalf("Target: %v", err)
			}
			if scheme != tc.wantScheme || host != tc.wantHost {
				t.Fatalf("target = %s://%s, want %s://%s", scheme, host, tc.wantScheme, tc.wantHost)
			}
		})
	}
}

func TestLeaderForwardTLSConfig(t *testing.T) {
	env := newTestEnv(t)
	s := env.server

	cfg := s.effectiveForwardTLSProvider().DialTLSConfig("leader.headless.ns.svc.cluster.local")
	if cfg.RootCAs == nil {
		t.Fatal("the forward hop must set a RootCAs pool")
	}
	if !cfg.RootCAs.Equal(s.mintingCA.CertPool()) {
		t.Fatal("the forward hop must unconditionally use the minting CA pool as RootCAs")
	}
	if cfg.ServerName != "leader.headless.ns.svc.cluster.local" {
		t.Fatalf("ServerName = %q, want the dialed leader FQDN", cfg.ServerName)
	}
	if cfg.MinVersion != tls.VersionTLS12 {
		t.Fatalf("MinVersion = %x, want TLS 1.2", cfg.MinVersion)
	}
	if cfg.InsecureSkipVerify {
		t.Fatal("InsecureSkipVerify must never be enabled for the forward hop")
	}
}

// TestLeaderForwardTLSVerification proves exact-FQDN verification works with
// the minting CA pool produced by the embedded provider: a leaf whose SAN is
// the leader's exact FQDN verifies, a non-matching name fails.
func TestLeaderForwardTLSVerification(t *testing.T) {
	ca, err := repository.NewMintingCA(time.Hour)
	if err != nil {
		t.Fatalf("NewMintingCA: %v", err)
	}
	certPEM, keyPEM, err := ca.IssuePeerCertificate(
		"supervisor-server", "dagger-kubernetes",
		[]string{"leader.headless.ns.svc.cluster.local"},
		[]net.IP{net.ParseIP("127.0.0.1")},
		time.Hour,
	)
	if err != nil {
		t.Fatalf("IssuePeerCertificate: %v", err)
	}
	leaf, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatalf("X509KeyPair: %v", err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{leaf},
		MinVersion:   tls.VersionTLS12,
	})
	if err != nil {
		t.Fatalf("tls.Listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				if tc, ok := conn.(*tls.Conn); ok {
					_ = tc.Handshake()
				}
			}(conn)
		}
	}()

	env := newTestEnv(t)
	s := env.server
	s.mintingCA = ca

	good := s.effectiveForwardTLSProvider().DialTLSConfig("leader.headless.ns.svc.cluster.local")
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 3 * time.Second}, "tcp", ln.Addr().String(), good)
	if err != nil {
		t.Fatalf("dial with exact FQDN SAN: %v", err)
	}
	_ = conn.Close()

	bad := s.effectiveForwardTLSProvider().DialTLSConfig("wrong.headless.ns.svc.cluster.local")
	if _, err := tls.DialWithDialer(&net.Dialer{Timeout: 3 * time.Second}, "tcp", ln.Addr().String(), bad); err == nil {
		t.Fatal("dial with a non-matching name must fail verification")
	}
}

// TestLeaderForwardStreamsSSE proves the /live route is forwarded with
// incremental flush (not buffered until EOF): the backend holds the second
// event until the test has read the first.
func TestLeaderForwardStreamsSSE(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseNow := func() { releaseOnce.Do(func() { close(release) }) }
	ca, err := repository.NewMintingCA(time.Hour)
	if err != nil {
		t.Fatalf("NewMintingCA: %v", err)
	}
	certPEM, keyPEM, err := ca.IssuePeerCertificate(
		"supervisor-internal", "dagger-kubernetes",
		[]string{"localhost"},
		[]net.IP{net.ParseIP("127.0.0.1")},
		time.Hour,
	)
	if err != nil {
		t.Fatalf("IssuePeerCertificate: %v", err)
	}
	leaf, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatalf("X509KeyPair: %v", err)
	}
	backend := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		_, _ = w.Write([]byte("event: one\ndata: {\"n\":1}\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
		<-release
		_, _ = w.Write([]byte("event: two\ndata: {\"n\":2}\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
	}))
	backend.TLS = &tls.Config{Certificates: []tls.Certificate{leaf}}
	backend.StartTLS()
	t.Cleanup(func() {
		releaseNow()
		backend.Close()
	})
	backendHostPort := strings.TrimPrefix(backend.URL, "https://")
	_, backendPort, err := net.SplitHostPort(backendHostPort)
	if err != nil {
		t.Fatalf("split backend: %v", err)
	}

	env := newTestEnv(t)
	s := env.server
	s.leaderInfo = &fakeLeaderInfo{leader: false, addr: backendHostPort}
	s.mintingCA = ca
	s.internalControlPort, err = strconv.Atoi(backendPort)
	if err != nil {
		t.Fatalf("parse backend port: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	h := server.Default(server.WithListener(ln))
	h.Use(s.leaderForward(true))
	h.GET("/api/v1/traces/:traceID/live", func(_ context.Context, c *app.RequestContext) {
		c.String(consts.StatusOK, "local-live")
	})
	go h.Spin()
	t.Cleanup(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = h.Shutdown(shutdownCtx)
	})
	time.Sleep(200 * time.Millisecond)

	streamURL := "http://" + ln.Addr().String() + "/api/v1/traces/abc/live"
	firstLine := make(chan string, 1)
	restCh := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		resp, err := http.Get(streamURL)
		if err != nil {
			errCh <- err
			return
		}
		defer resp.Body.Close()

		reader := bufio.NewReader(resp.Body)
		line, err := reader.ReadString('\n')
		if err != nil {
			errCh <- err
			return
		}
		firstLine <- line
		// Wait until the test has observed the first event before the backend
		// is allowed to produce the second.
		<-release
		rest, err := io.ReadAll(reader)
		if err != nil {
			errCh <- err
			return
		}
		restCh <- string(rest)
	}()

	select {
	case line := <-firstLine:
		if !strings.Contains(line, "event: one") {
			t.Fatalf("first line = %q, want the first SSE event", line)
		}
	case err := <-errCh:
		t.Fatalf("read first SSE event: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("first SSE event was buffered: the forward hop did not stream incrementally")
	}

	// Only now let the backend send the second event.
	releaseNow()
	select {
	case rest := <-restCh:
		if !strings.Contains(rest, "event: two") {
			t.Fatalf("rest of stream = %q, want the second SSE event", rest)
		}
	case err := <-errCh:
		t.Fatalf("read rest of stream: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out reading the second SSE event")
	}
}

// TestLeaderForwardRetryPolicyPreservesStreamedBody proves the per-attempt
// timeout of the forward retry policy bounds only the time to the leader's
// response headers: a forwarded body that keeps streaming past the timeout
// must arrive complete, on the first attempt. A deadline (or an eager cancel)
// on the attempt context would abort every forwarded response body, because
// httpext.Forward ties the body to that context for its whole lifetime.
func TestLeaderForwardRetryPolicyPreservesStreamedBody(t *testing.T) {
	ca, err := repository.NewMintingCA(time.Hour)
	if err != nil {
		t.Fatalf("NewMintingCA: %v", err)
	}
	certPEM, keyPEM, err := ca.IssuePeerCertificate(
		"supervisor-internal", "dagger-kubernetes",
		[]string{"localhost"},
		[]net.IP{net.ParseIP("127.0.0.1")},
		time.Hour,
	)
	if err != nil {
		t.Fatalf("IssuePeerCertificate: %v", err)
	}
	leaf, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatalf("X509KeyPair: %v", err)
	}
	var hits atomic.Int64
	backend := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		_, _ = w.Write([]byte("event: one\ndata: {\"n\":1}\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
		// The second chunk arrives well after the per-attempt timeout below.
		time.Sleep(600 * time.Millisecond)
		_, _ = w.Write([]byte("event: two\ndata: {\"n\":2}\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
	}))
	backend.TLS = &tls.Config{Certificates: []tls.Certificate{leaf}}
	backend.StartTLS()
	t.Cleanup(backend.Close)
	backendHostPort := strings.TrimPrefix(backend.URL, "https://")
	_, backendPort, err := net.SplitHostPort(backendHostPort)
	if err != nil {
		t.Fatalf("split backend: %v", err)
	}

	env := newTestEnv(t)
	s := env.server
	s.leaderInfo = &fakeLeaderInfo{leader: false, addr: backendHostPort}
	s.mintingCA = ca
	s.internalControlPort, err = strconv.Atoi(backendPort)
	if err != nil {
		t.Fatalf("parse backend port: %v", err)
	}
	s.cfg.ForwardRetry = domain.ForwardRetryConfig{
		Enabled:           true,
		MaxAttempts:       3,
		PerAttemptTimeout: 300 * time.Millisecond,
		TotalBudget:       10 * time.Second,
		RetryAfterSeconds: 1,
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	h := server.Default(server.WithListener(ln))
	h.Use(s.leaderForward(true))
	h.GET("/api/v1/traces/:traceID/live", func(_ context.Context, c *app.RequestContext) {
		c.String(consts.StatusOK, "local-live")
	})
	go h.Spin()
	t.Cleanup(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = h.Shutdown(shutdownCtx)
	})
	time.Sleep(200 * time.Millisecond)

	resp, err := http.Get("http://" + ln.Addr().String() + "/api/v1/traces/abc/live")
	if err != nil {
		t.Fatalf("GET live stream: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read forwarded stream: %v", err)
	}
	if !strings.Contains(string(body), "event: two") {
		t.Fatalf("stream = %q, want both SSE events (the body must outlive the per-attempt timeout)", body)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("backend hits = %d, want 1 (a successful forward must not be retried)", got)
	}
}

// TestForwardOnceTimeoutArmedOnlyWhenRetryable proves the per-attempt timeout
// only cuts an attempt when a retry can actually follow (ADR-073 D1): slow
// writes and final GET attempts are bounded by the parent context and the
// transport response-header timeout, not by per_attempt_timeout.
func TestForwardOnceTimeoutArmedOnlyWhenRetryable(t *testing.T) {
	const slowDelay = 300 * time.Millisecond
	tests := []struct {
		name              string
		method            string
		policy            domain.ForwardRetryConfig
		failOnFinal       bool
		wantAttempts      int
		wantErr           bool
		wantFirstCanceled bool
		wantFinalCanceled bool
		wantMinElapsed    time.Duration
	}{
		{
			name:   "slow POST write is not cut by per-attempt timeout",
			method: "POST",
			policy: domain.ForwardRetryConfig{
				Enabled: true, MaxAttempts: 3, PerAttemptTimeout: 100 * time.Millisecond, TotalBudget: 5 * time.Second,
			},
			wantAttempts:      1,
			wantFirstCanceled: false,
			wantMinElapsed:    slowDelay,
		},
		{
			name:   "GET arms timeout on early attempts only",
			method: "GET",
			policy: domain.ForwardRetryConfig{
				Enabled: true, MaxAttempts: 2, PerAttemptTimeout: 100 * time.Millisecond, TotalBudget: 5 * time.Second,
			},
			wantAttempts:      2,
			wantFirstCanceled: true,
			wantFinalCanceled: false,
			wantMinElapsed:    slowDelay,
		},
		{
			name:   "GET retries canceled attempt and exhausts attempts",
			method: "GET",
			policy: domain.ForwardRetryConfig{
				Enabled: true, MaxAttempts: 2, PerAttemptTimeout: 100 * time.Millisecond, TotalBudget: 5 * time.Second,
			},
			failOnFinal:       true,
			wantAttempts:      2,
			wantErr:           true,
			wantFirstCanceled: true,
			wantFinalCanceled: false,
		},
		{
			name:   "disabled policy makes one uncut attempt",
			method: "GET",
			policy: domain.ForwardRetryConfig{
				Enabled: false, MaxAttempts: 3, PerAttemptTimeout: 100 * time.Millisecond, TotalBudget: 5 * time.Second,
			},
			wantAttempts:      1,
			wantFirstCanceled: false,
			wantMinElapsed:    slowDelay,
		},
		{
			name:   "single-attempt GET is not cut",
			method: "GET",
			policy: domain.ForwardRetryConfig{
				Enabled: true, MaxAttempts: 1, PerAttemptTimeout: 100 * time.Millisecond, TotalBudget: 5 * time.Second,
			},
			wantAttempts:      1,
			wantFirstCanceled: false,
			wantMinElapsed:    slowDelay,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t)
			s := env.server
			s.cfg.ForwardRetry = tc.policy
			slow := &slowTestForwarder{delay: slowDelay, failOnFinal: tc.failOnFinal, maxAttempts: tc.policy.MaxAttempts}
			s.forwardFn = slow.forward

			start := time.Now()
			resp, err := s.forwardWithRetry(context.Background(), tc.method, "/v1/engines", map[string][]string{}, []byte("payload"), nil)
			elapsed := time.Since(start)

			if (err != nil) != tc.wantErr {
				t.Fatalf("error = %v, wantErr %v", err, tc.wantErr)
			}
			if !tc.wantErr && (resp == nil || resp.StatusCode != consts.StatusOK) {
				t.Fatalf("response = %+v, want 200", resp)
			}
			if slow.attempts != tc.wantAttempts {
				t.Fatalf("attempts = %d, want %d", slow.attempts, tc.wantAttempts)
			}
			if slow.canceled[0] != tc.wantFirstCanceled {
				t.Fatalf("first attempt canceled = %v, want %v", slow.canceled[0], tc.wantFirstCanceled)
			}
			if tc.wantAttempts > 1 && slow.canceled[len(slow.canceled)-1] != tc.wantFinalCanceled {
				t.Fatalf("final attempt canceled = %v, want %v", slow.canceled[len(slow.canceled)-1], tc.wantFinalCanceled)
			}
			if elapsed < tc.wantMinElapsed {
				t.Fatalf("elapsed = %s, want >= %s", elapsed, tc.wantMinElapsed)
			}
		})
	}
}

// slowTestForwarder blocks for delay (or until its attempt ctx is canceled)
// and records whether each attempt's ctx was canceled.
type slowTestForwarder struct {
	delay       time.Duration
	failOnFinal bool
	maxAttempts int
	attempts    int
	canceled    []bool
}

func (f *slowTestForwarder) forward(ctx context.Context, _ *httpext.ForwardRequest) (*httpext.ForwardResponse, error) {
	f.attempts++
	attempt := f.attempts
	if f.failOnFinal && attempt >= f.maxAttempts {
		f.canceled = append(f.canceled, ctx.Err() != nil)
		return nil, errors.New("transport failure on final attempt")
	}
	timer := time.NewTimer(f.delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		f.canceled = append(f.canceled, true)
		return nil, ctx.Err()
	case <-timer.C:
		f.canceled = append(f.canceled, ctx.Err() != nil)
		return &httpext.ForwardResponse{
			StatusCode: consts.StatusOK,
			Header:     map[string][]string{},
			Body:       io.NopCloser(strings.NewReader("ok")),
		}, nil
	}
}

type timeoutNetErr struct{}

func (timeoutNetErr) Error() string   { return "i/o timeout" }
func (timeoutNetErr) Timeout() bool   { return true }
func (timeoutNetErr) Temporary() bool { return true }

// TestMapForwardError pins the forward middleware error contract (ADR-073
// D3/§7): honest 503/504/502 mapping, Retry-After hints, OAuth redirect
// preservation, and the outcome metric.
func TestMapForwardError(t *testing.T) {
	tests := []struct {
		name           string
		method         string
		path           string
		err            error
		wantStatus     int
		wantMessage    string
		wantRetryAfter string
		wantRedirect   bool
		wantOutcome    string
	}{
		{
			name:           "no leader is 503 with retry-after",
			method:         "POST",
			path:           "/api/v1/users",
			err:            httpext.ErrNoLeader,
			wantStatus:     http.StatusServiceUnavailable,
			wantMessage:    "no raft leader available",
			wantRetryAfter: "2",
			wantOutcome:    "no_leader",
		},
		{
			name:           "url timeout is 504 with retry-after",
			method:         "POST",
			path:           "/v1/engines",
			err:            &url.Error{Op: "Post", URL: "https://leader:8082/v1/engines", Err: timeoutNetErr{}},
			wantStatus:     http.StatusGatewayTimeout,
			wantMessage:    "leader forward timed out; the request may have been applied on the leader",
			wantRetryAfter: "2",
			wantOutcome:    "timeout",
		},
		{
			name:           "wrapped deadline exceeded is 504",
			method:         "POST",
			path:           "/v1/engines",
			err:            fmt.Errorf("forward: %w", context.DeadlineExceeded),
			wantStatus:     http.StatusGatewayTimeout,
			wantMessage:    "leader forward timed out; the request may have been applied on the leader",
			wantRetryAfter: "2",
			wantOutcome:    "timeout",
		},
		{
			name:           "wrapped canceled with live parent is 504",
			method:         "POST",
			path:           "/v1/engines",
			err:            fmt.Errorf("forward: %w", context.Canceled),
			wantStatus:     http.StatusGatewayTimeout,
			wantMessage:    "leader forward timed out; the request may have been applied on the leader",
			wantRetryAfter: "2",
			wantOutcome:    "timeout",
		},
		{
			name:        "connection refused is 502 leader unreachable",
			method:      "POST",
			path:        "/v1/engines",
			err:         &url.Error{Op: "Post", URL: "https://leader:8082/v1/engines", Err: errors.New("connection refused")},
			wantStatus:  http.StatusBadGateway,
			wantMessage: "leader unreachable",
			wantOutcome: "unreachable",
		},
		{
			name:        "invalid leader address is 502 address unavailable",
			method:      "POST",
			path:        "/v1/engines",
			err:         httpext.ErrInvalidLeaderAddr,
			wantStatus:  http.StatusBadGateway,
			wantMessage: "leader address unavailable",
			wantOutcome: "unreachable",
		},
		{
			name:           "oauth browser GET keeps redirect on no leader",
			method:         "GET",
			path:           "/api/v1/auth/oauth/github/callback?code=abc",
			err:            httpext.ErrNoLeader,
			wantStatus:     http.StatusFound,
			wantRetryAfter: "2",
			wantRedirect:   true,
			wantOutcome:    "no_leader",
		},
		{
			name:           "oauth browser GET keeps redirect on timeout",
			method:         "GET",
			path:           "/api/v1/auth/oauth/github/callback?code=abc",
			err:            fmt.Errorf("forward: %w", context.DeadlineExceeded),
			wantStatus:     http.StatusFound,
			wantRetryAfter: "2",
			wantRedirect:   true,
			wantOutcome:    "timeout",
		},
		{
			name:        "successful forward counts success",
			method:      "POST",
			path:        "/v1/engines",
			err:         nil,
			wantStatus:  http.StatusOK,
			wantMessage: "from-leader",
			wantOutcome: "success",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t)
			s := env.server
			s.leaderInfo = &fakeLeaderInfo{leader: false, addr: "127.0.0.1:8082"}
			s.internalControlPort = 8082
			s.cfg.ForwardRetry = domain.ForwardRetryConfig{
				Enabled:           true,
				MaxAttempts:       1,
				PerAttemptTimeout: time.Second,
				TotalBudget:       5 * time.Second,
				RetryAfterSeconds: 2,
			}
			fake := &fakeForwarder{}
			if tc.err != nil {
				fake.errs = []error{tc.err}
			}
			s.forwardFn = fake.forward
			e := newLeaderForwardEngine(s)

			resp := ut.PerformRequest(e, tc.method, tc.path, nil)
			if got := resp.Result().StatusCode(); got != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body %s)", got, tc.wantStatus, resp.Result().Body())
			}
			switch {
			case tc.wantRedirect:
				loc := string(resp.Result().Header.Peek("Location"))
				if !strings.Contains(loc, "error=oauth") {
					t.Fatalf("Location = %q, want oauth error redirect", loc)
				}
			case tc.err == nil:
				if got := string(resp.Result().Body()); got != tc.wantMessage {
					t.Fatalf("body = %q, want %q", got, tc.wantMessage)
				}
			default:
				var body ErrorResponse
				if err := json.Unmarshal(resp.Result().Body(), &body); err != nil {
					t.Fatalf("decode body %q: %v", resp.Result().Body(), err)
				}
				if body.Message != tc.wantMessage {
					t.Fatalf("message = %q, want %q", body.Message, tc.wantMessage)
				}
			}
			if got := string(resp.Result().Header.Peek("Retry-After")); got != tc.wantRetryAfter {
				t.Fatalf("Retry-After = %q, want %q", got, tc.wantRetryAfter)
			}
			counter := s.metrics.LeaderForwardTotal.WithLabelValues(tc.method, tc.wantOutcome)
			if got := testutil.ToFloat64(counter); got != 1 {
				t.Fatalf("LeaderForwardTotal{%s,%s} = %v, want 1", tc.method, tc.wantOutcome, got)
			}
		})
	}
}

func TestMapForwardErrorClientCanceledWritesNothing(t *testing.T) {
	env := newTestEnv(t)
	s := env.server
	c := ut.CreateUtRequestContext("POST", "/v1/engines", nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	s.mapForwardError(ctx, c, context.Canceled)

	if status := c.Response.StatusCode(); status >= 500 {
		t.Fatalf("status = %d, want no 5xx status written to a canceled client", status)
	}
	if body := c.Response.Body(); len(body) != 0 {
		t.Fatalf("body = %q, want nothing written", body)
	}
	if got := testutil.ToFloat64(s.metrics.LeaderForwardTotal.WithLabelValues("POST", "client_canceled")); got != 1 {
		t.Fatalf("client_canceled metric = %v, want 1", got)
	}
}

// TestLeaderForwardPassesRedirectThrough proves the forward hop passes a 302
// redirect (and its Set-Cookie headers) through unchanged instead of following
// it. Following the redirect would drop the OAuth callback's session cookies
// and hand the browser the SPA body instead of the redirect itself.
func TestLeaderForwardPassesRedirectThrough(t *testing.T) {
	ca, err := repository.NewMintingCA(time.Hour)
	if err != nil {
		t.Fatalf("NewMintingCA: %v", err)
	}
	certPEM, keyPEM, err := ca.IssuePeerCertificate(
		"supervisor-internal", "dagger-kubernetes",
		[]string{"localhost"},
		[]net.IP{net.ParseIP("127.0.0.1")},
		time.Hour,
	)
	if err != nil {
		t.Fatalf("IssuePeerCertificate: %v", err)
	}
	leaf, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatalf("X509KeyPair: %v", err)
	}
	backend := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Set-Cookie", "dagger_kubernetes_access=jwt; Path=/; HttpOnly")
		w.Header().Set("Location", "/auth/callback?redirect=%2Fpipelines")
		w.WriteHeader(http.StatusFound)
	}))
	backend.TLS = &tls.Config{Certificates: []tls.Certificate{leaf}}
	backend.StartTLS()
	t.Cleanup(backend.Close)
	backendHostPort := strings.TrimPrefix(backend.URL, "https://")
	_, backendPort, err := net.SplitHostPort(backendHostPort)
	if err != nil {
		t.Fatalf("split backend: %v", err)
	}

	env := newTestEnv(t)
	s := env.server
	s.leaderInfo = &fakeLeaderInfo{leader: false, addr: backendHostPort}
	s.mintingCA = ca
	s.internalControlPort, err = strconv.Atoi(backendPort)
	if err != nil {
		t.Fatalf("parse backend port: %v", err)
	}

	e := newLeaderForwardEngine(s)
	resp := ut.PerformRequest(e, "GET", "/api/v1/auth/oauth/github/callback?code=abc&state=xyz", nil)
	if got := resp.Result().StatusCode(); got != http.StatusFound {
		t.Fatalf("status = %d, want 302 (redirect must be passed through, not followed)", got)
	}
	if got := resp.Result().Header.Get("Set-Cookie"); !strings.Contains(got, "dagger_kubernetes_access") {
		t.Fatalf("Set-Cookie = %q, want the session cookie to be preserved", got)
	}
	if got := string(resp.Result().Header.Peek("Location")); got != "/auth/callback?redirect=%2Fpipelines" {
		t.Fatalf("Location = %q, want the redirect target", got)
	}
}

// fakeForwarder scripts per-attempt outcomes for the retry policy tests. Each
// entry in errs is the outcome of one attempt: a nil entry (or running past the
// end of errs) means the attempt succeeded with status.
type fakeForwarder struct {
	mu         sync.Mutex
	attempts   int
	bodies     []string
	errs       []error
	status     int
	lastHeader http.Header
}

// reset clears the recorded attempts so one fake can drive several subtests.
func (f *fakeForwarder) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attempts, f.bodies, f.lastHeader = 0, nil, nil
}

func (f *fakeForwarder) forward(_ context.Context, req *httpext.ForwardRequest) (*httpext.ForwardResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attempts++
	f.lastHeader = req.Header.Clone()
	if req.Body != nil {
		raw, _ := io.ReadAll(req.Body)
		f.bodies = append(f.bodies, string(raw))
	}
	idx := f.attempts - 1
	if idx < len(f.errs) && f.errs[idx] != nil {
		return nil, f.errs[idx]
	}
	status := f.status
	if status == 0 {
		status = consts.StatusOK
	}
	return &httpext.ForwardResponse{
		StatusCode: status,
		Header:     map[string][]string{},
		Body:       io.NopCloser(strings.NewReader("from-leader")),
	}, nil
}

func TestForwardWithRetryPolicy(t *testing.T) {
	transportErr := errors.New("dial tcp 10.0.0.1:8082: connect: connection refused")
	defaultPolicy := domain.ForwardRetryConfig{
		Enabled:           true,
		MaxAttempts:       3,
		PerAttemptTimeout: time.Second,
		TotalBudget:       5 * time.Second,
		RetryAfterSeconds: 1,
	}
	oversized := make([]byte, maxReplayableForwardBody+1)

	tests := []struct {
		name         string
		method       string
		body         []byte
		stream       io.Reader
		errs         []error
		status       int
		policy       domain.ForwardRetryConfig
		wantAttempts int
		wantErr      bool
		wantStatus   int
	}{
		{
			name:         "no leader then success on a write (never reached a leader)",
			method:       "POST",
			body:         []byte("payload"),
			errs:         []error{httpext.ErrNoLeader, nil},
			policy:       defaultPolicy,
			wantAttempts: 2,
			wantStatus:   consts.StatusOK,
		},
		{
			name:         "transport error on a write is never replayed",
			method:       "POST",
			body:         []byte("payload"),
			errs:         []error{transportErr, nil},
			policy:       defaultPolicy,
			wantAttempts: 1,
			wantErr:      true,
		},
		{
			name:         "transport error on a read is retried",
			method:       "GET",
			errs:         []error{transportErr, transportErr, nil},
			policy:       defaultPolicy,
			wantAttempts: 3,
			wantStatus:   consts.StatusOK,
		},
		{
			name:         "transport error on DELETE is retried (idempotent)",
			method:       "DELETE",
			errs:         []error{transportErr, nil},
			policy:       defaultPolicy,
			wantAttempts: 2,
			wantStatus:   consts.StatusOK,
		},
		{
			name:         "exhausted attempts surface the last error",
			method:       "GET",
			errs:         []error{transportErr, transportErr, transportErr, nil},
			policy:       defaultPolicy,
			wantAttempts: 3,
			wantErr:      true,
		},
		{
			name:         "exhausted budget stops retrying",
			method:       "GET",
			errs:         []error{httpext.ErrNoLeader, nil},
			policy:       domain.ForwardRetryConfig{Enabled: true, MaxAttempts: 3, TotalBudget: time.Nanosecond},
			wantAttempts: 1,
			wantErr:      true,
		},
		{
			name:         "disabled policy makes a single attempt",
			method:       "POST",
			errs:         []error{httpext.ErrNoLeader, nil},
			policy:       domain.ForwardRetryConfig{MaxAttempts: 3},
			wantAttempts: 1,
			wantErr:      true,
		},
		{
			name:         "a streamed body is never replayed",
			method:       "POST",
			stream:       strings.NewReader("streamed"),
			errs:         []error{httpext.ErrNoLeader, nil},
			policy:       defaultPolicy,
			wantAttempts: 1,
			wantErr:      true,
		},
		{
			name:         "an oversized buffered body is never replayed",
			method:       "POST",
			body:         oversized,
			errs:         []error{httpext.ErrNoLeader, nil},
			policy:       defaultPolicy,
			wantAttempts: 1,
			wantErr:      true,
		},
		{
			name:         "a leader error response is returned as-is",
			method:       "POST",
			body:         []byte("payload"),
			status:       consts.StatusServiceUnavailable,
			policy:       defaultPolicy,
			wantAttempts: 1,
			wantStatus:   consts.StatusServiceUnavailable,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t)
			s := env.server
			s.cfg.ForwardRetry = tc.policy
			fake := &fakeForwarder{errs: tc.errs, status: tc.status}
			s.forwardFn = fake.forward

			resp, err := s.forwardWithRetry(context.Background(), tc.method, "/api/v1/users", map[string][]string{}, tc.body, tc.stream)

			if tc.wantErr {
				if err == nil {
					t.Fatal("expected an error, got nil")
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if fake.attempts != tc.wantAttempts {
				t.Fatalf("attempts = %d, want %d", fake.attempts, tc.wantAttempts)
			}
			if !tc.wantErr && resp != nil && resp.StatusCode != tc.wantStatus {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.wantStatus)
			}
			// A buffered body must be replayed from the start on every attempt.
			for i, body := range fake.bodies {
				if len(tc.body) != 0 && body != string(tc.body) {
					t.Fatalf("attempt %d replayed body %q, want %q", i+1, body, string(tc.body))
				}
			}
		})
	}
}

func TestForwardNoLeaderRetriesSpanBudget(t *testing.T) {
	env := newTestEnv(t)
	s := env.server
	s.cfg.ForwardRetry = domain.ForwardRetryConfig{
		Enabled: true, MaxAttempts: 3, PerAttemptTimeout: time.Millisecond, TotalBudget: 60 * time.Millisecond,
	}
	fake := &fakeForwarder{errs: []error{httpext.ErrNoLeader, httpext.ErrNoLeader, nil}}
	s.forwardFn = fake.forward

	started := time.Now()
	resp, err := s.forwardWithRetry(context.Background(), "POST", "/api/v1/users", map[string][]string{}, []byte("payload"), nil)
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("forward with no-leader retries: %v", err)
	}
	if resp == nil || resp.StatusCode != consts.StatusOK {
		t.Fatalf("response = %+v, want 200", resp)
	}
	if fake.attempts != 3 {
		t.Fatalf("attempts = %d, want 3", fake.attempts)
	}
	if elapsed < 50*time.Millisecond {
		t.Fatalf("no-leader retries completed in %s; attempts were not spaced across the 60ms budget", elapsed)
	}
}

func TestForwardNoLeaderRetryWaitHonorsContext(t *testing.T) {
	env := newTestEnv(t)
	s := env.server
	s.cfg.ForwardRetry = domain.ForwardRetryConfig{
		Enabled: true, MaxAttempts: 3, PerAttemptTimeout: time.Millisecond, TotalBudget: 5 * time.Second,
	}
	fake := &fakeForwarder{errs: []error{httpext.ErrNoLeader}}
	s.forwardFn = fake.forward
	ctx, cancel := context.WithCancel(context.Background())
	timer := time.AfterFunc(20*time.Millisecond, cancel)
	defer timer.Stop()
	defer cancel()

	started := time.Now()
	_, err := s.forwardWithRetry(ctx, "POST", "/api/v1/users", map[string][]string{}, []byte("payload"), nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if fake.attempts != 1 {
		t.Fatalf("attempts = %d, want 1 after cancellation", fake.attempts)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("cancellation took %s; retry wait did not honor the context", elapsed)
	}
}

// TestLeaderForwardRetryAfter asserts the follower answers 503 with a
// Retry-After hint (never a silent 502) once the forward retries are
// exhausted, and that the marker header cannot pin a public request locally.
func TestLeaderForwardRetryAfter(t *testing.T) {
	env := newTestEnv(t)
	s := env.server
	s.leaderInfo = &fakeLeaderInfo{leader: false, addr: "127.0.0.1:8082"}
	s.internalControlPort = 8082
	s.cfg.ForwardRetry = domain.ForwardRetryConfig{
		Enabled:           true,
		MaxAttempts:       2,
		PerAttemptTimeout: time.Second,
		TotalBudget:       2 * time.Second,
		RetryAfterSeconds: 3,
	}
	fake := &fakeForwarder{errs: []error{httpext.ErrNoLeader, httpext.ErrNoLeader}}
	s.forwardFn = fake.forward

	h := server.Default(server.WithHostPorts("127.0.0.1:0"))
	s.registerRoutes(h, false)
	// The public boundary strips the marker: a client cannot pin itself.
	w := ut.PerformRequest(h.Engine, "POST", "/api/v1/users",
		&ut.Body{Body: strings.NewReader("payload"), Len: len("payload")},
		ut.Header{Key: leaderForwardedHeader, Value: "1"})
	if w.Result().StatusCode() != consts.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", w.Result().StatusCode())
	}
	if got := string(w.Result().Header.Peek("Retry-After")); got != "3" {
		t.Fatalf("Retry-After = %q, want %q", got, "3")
	}
	if fake.attempts != 2 {
		t.Fatalf("attempts = %d, want 2", fake.attempts)
	}
}
