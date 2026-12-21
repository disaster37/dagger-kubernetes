package integration

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	rafttransport "github.com/disaster37/go-raft/transport"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/handler"
	"github.com/disaster/dagger-kubernetes/internal/observ"
	"github.com/disaster/dagger-kubernetes/internal/repository"
	"github.com/disaster/dagger-kubernetes/internal/service"
)

// slowWriteLeaderInfo stubs the Raft leadership view used by the forward
// middleware. It is local to this file so the test stays self-contained.
type slowWriteLeaderInfo struct {
	leader bool
	addr   string
}

func (s *slowWriteLeaderInfo) IsLeader() bool        { return s.leader }
func (s *slowWriteLeaderInfo) LeaderAddress() string { return s.addr }

// slowWriteEnv is a running follower control plane.
type slowWriteEnv struct {
	base string
}

// newSlowWriteEnv builds a real follower supervisor with the forward
// middleware wired to leaderInfo. The fixture is local to this file (mirroring
// the shared integration fixtures) so the test compiles standalone.
func newSlowWriteEnv(t *testing.T, leaderInfo *slowWriteLeaderInfo, opts ...func(*handler.ServerConfig)) *slowWriteEnv {
	t.Helper()
	logger := observ.NewTestLogger()
	store := newIntegrationStore(t)

	userRepo := repository.NewUserRepo(store)
	groupRepo := repository.NewGroupRepo(store)
	usersSvc := service.NewUserService(userRepo, groupRepo, logger)
	tokensSvc := service.NewTokenService(repository.NewTokenRepo(store), logger, nil)
	jwtSvc := service.NewJWTService([]byte("integration-secret-32-bytes-ok!!"), 15*time.Minute, 168*time.Hour)
	authSvc := service.NewAuthService(usersSvc, groupRepo, tokensSvc, jwtSvc, nil, logger)
	mintingCA, _ := repository.NewMintingCA(2 * time.Hour)
	versionResolver, _ := service.NewResolver("v0.19.0", nil, nil)
	sessions := service.NewStore(2 * time.Minute)
	provider := repository.NewStubProvider()
	fleetManager := service.NewManager(provider, sessions, service.ManagerConfig{
		MaxReplicasPerVersion: 3, MaxSessionsPerReplica: 8, ReplicaIdleTTL: 5 * time.Minute,
	}, logger, observ.NewMetrics(nil))
	statusSvc := service.NewStatusService(&domain.Config{}, fleetManager, logger, &stubRaftCleanState{clean: true})

	controlLn, dataLn := freeListener(t), freeListener(t)
	controlAddr := listenerAddr(controlLn)
	serverCfg := &handler.ServerConfig{
		ControlAddr:     controlAddr,
		DataAddr:        listenerAddr(dataLn),
		ControlListener: controlLn,
		DataListener:    dataLn,
		DataHost:        "localhost",
	}
	for _, opt := range opts {
		opt(serverCfg)
	}
	srv := handler.NewServer(serverCfg, &handler.Deps{
		Logger:          logger,
		Metrics:         observ.NewMetrics(nil),
		MintingCA:       mintingCA,
		FleetManager:    fleetManager,
		Sessions:        sessions,
		VersionResolver: versionResolver,
		Auth:            authSvc,
		Users:           usersSvc,
		Groups:          service.NewGroupService(groupRepo, userRepo, logger),
		Tokens:          tokensSvc,
		JWT:             jwtSvc,
		StatusProvider:  statusSvc,
		LeaderInfo:      leaderInfo,
	})

	serverTLS, _ := mintingCA.TLSCertificate()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Start(ctx, serverTLS); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutdownCancel()
		_ = srv.Shutdown(shutdownCtx)
	})
	time.Sleep(300 * time.Millisecond)

	return &slowWriteEnv{base: fmt.Sprintf("http://localhost%s", controlAddr)}
}

// startFakeTLSLeader starts a TLS httptest server on a free listener and
// returns it together with its port. The listener is assigned by the OS so no
// port is hardcoded, and the server is shut down with a timed context.
func startFakeTLSLeader(t *testing.T, h http.Handler) (srv *httptest.Server, port int) {
	t.Helper()
	srv = httptest.NewUnstartedServer(h)
	srv.Listener = freeListener(t)
	srv.StartTLS()
	t.Cleanup(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Config.Shutdown(shutdownCtx)
		srv.Close()
	})
	_, portStr, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("split fake leader address: %v", err)
	}
	port, err = strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("parse fake leader port: %v", err)
	}
	return srv, port
}

// slowWriteFollowerEnv starts a real follower supervisor whose internal
// control port is derived from the fake leader's port and whose forward TLS
// provider trusts the fake leader's certificate.
func slowWriteFollowerEnv(t *testing.T, leaderAddr string, leaderPort int, leaderCert *x509.Certificate, policy domain.ForwardRetryConfig) *slowWriteEnv {
	t.Helper()
	if leaderPort <= 2 {
		t.Fatalf("leader port %d is too low to derive control+2", leaderPort)
	}
	pool := x509.NewCertPool()
	if leaderCert != nil {
		pool.AddCert(leaderCert)
	}
	provider := rafttransport.NewDynamicTLSProvider(tls.Certificate{}, pool, pool, false)
	internalCA, err := repository.NewMintingCA(time.Hour)
	if err != nil {
		t.Fatalf("NewMintingCA: %v", err)
	}
	internalCert, err := internalCA.TLSCertificate()
	if err != nil {
		t.Fatalf("internal minting CA cert: %v", err)
	}
	return newSlowWriteEnv(t, &slowWriteLeaderInfo{
		leader: false,
		addr:   leaderAddr,
	}, func(c *handler.ServerConfig) {
		c.ControlAddr = fmt.Sprintf("127.0.0.1:%d", leaderPort-2)
		c.InternalListener = freeListener(t)
		c.InternalTLSCert = &internalCert
		c.ForwardTLSProvider = provider
		c.ForwardRetry = policy
	})
}

// TestFollowerForwardsSlowWritePastPerAttemptTimeout is the incident
// regression test (ADR-073 D1): a slow leader-pinned POST that outlives
// per_attempt_timeout must complete with the leader's real response instead of
// being cut at the per-attempt timeout and turned into a 502.
func TestFollowerForwardsSlowWritePastPerAttemptTimeout(t *testing.T) {
	const delay = 3 * time.Second
	leader, port := startFakeTLSLeader(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(delay)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"status":"provisioned"}`))
	}))
	env := slowWriteFollowerEnv(t, fmt.Sprintf("127.0.0.1:%d", port), port, leader.Certificate(),
		domain.ForwardRetryConfig{
			Enabled:               true,
			MaxAttempts:           3,
			PerAttemptTimeout:     300 * time.Millisecond,
			TotalBudget:           time.Second,
			RetryAfterSeconds:     1,
			ResponseHeaderTimeout: 10 * time.Second,
		})

	start := time.Now()
	resp, err := http.Post(env.base+"/v1/traces", "application/json", strings.NewReader(`{"resourceSpans":[]}`))
	if err != nil {
		t.Fatalf("POST /v1/traces: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	elapsed := time.Since(start)

	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body %s)", resp.StatusCode, body)
	}
	var payload map[string]string
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode body %q: %v", body, err)
	}
	if payload["status"] != "provisioned" {
		t.Fatalf("body status = %q, want provisioned", payload["status"])
	}
	if elapsed < delay {
		t.Fatalf("elapsed = %s, want >= %s (the slow write must not be cut early)", elapsed, delay)
	}
}

// TestFollowerForwardHeaderTimeoutReturns504 proves a leader that never sends
// response headers within response_header_timeout yields an honest 504 with a
// Retry-After hint (ADR-073 D2/D3).
func TestFollowerForwardHeaderTimeoutReturns504(t *testing.T) {
	leader, port := startFakeTLSLeader(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	env := slowWriteFollowerEnv(t, fmt.Sprintf("127.0.0.1:%d", port), port, leader.Certificate(),
		domain.ForwardRetryConfig{
			Enabled:               true,
			MaxAttempts:           3,
			PerAttemptTimeout:     300 * time.Millisecond,
			TotalBudget:           time.Second,
			RetryAfterSeconds:     1,
			ResponseHeaderTimeout: time.Second,
		})

	start := time.Now()
	resp, err := http.Post(env.base+"/v1/traces", "application/json", strings.NewReader(`{"resourceSpans":[]}`))
	if err != nil {
		t.Fatalf("POST /v1/traces: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	elapsed := time.Since(start)

	if resp.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want 504 (body %s)", resp.StatusCode, body)
	}
	if got := resp.Header.Get("Retry-After"); got != "1" {
		t.Fatalf("Retry-After = %q, want 1", got)
	}
	if !strings.Contains(string(body), "leader forward timed out") {
		t.Fatalf("body = %q, want the timeout message", body)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("elapsed = %s, want bounded by response_header_timeout", elapsed)
	}
}

// TestFollowerForwardNoLeaderReturns503 proves a follower without a known
// leader answers 503 with Retry-After rather than a misleading 502.
func TestFollowerForwardNoLeaderReturns503(t *testing.T) {
	env := newSlowWriteEnv(t, &slowWriteLeaderInfo{leader: false},
		func(c *handler.ServerConfig) {
			ca, err := repository.NewMintingCA(time.Hour)
			if err != nil {
				t.Fatalf("NewMintingCA: %v", err)
			}
			cert, err := ca.TLSCertificate()
			if err != nil {
				t.Fatalf("TLSCertificate: %v", err)
			}
			c.InternalListener = freeListener(t)
			c.InternalTLSCert = &cert
			c.ForwardRetry = domain.ForwardRetryConfig{
				Enabled:           true,
				MaxAttempts:       3,
				PerAttemptTimeout: 300 * time.Millisecond,
				TotalBudget:       500 * time.Millisecond,
				RetryAfterSeconds: 2,
			}
		})

	resp, err := http.Post(env.base+"/v1/traces", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("POST /v1/traces: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (body %s)", resp.StatusCode, body)
	}
	if got := resp.Header.Get("Retry-After"); got != "2" {
		t.Fatalf("Retry-After = %q, want 2", got)
	}
	if !strings.Contains(string(body), "no raft leader available") {
		t.Fatalf("body = %q, want the no-leader message", body)
	}
}

// TestFollowerForwardUnreachableReturns502 proves a leader address that fails
// the TLS handshake (a plain-HTTP endpoint) maps to 502 "leader unreachable".
func TestFollowerForwardUnreachableReturns502(t *testing.T) {
	plain := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	plain.Listener = freeListener(t)
	plain.Start()
	t.Cleanup(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = plain.Config.Shutdown(shutdownCtx)
		plain.Close()
	})
	_, portStr, err := net.SplitHostPort(plain.Listener.Addr().String())
	if err != nil {
		t.Fatalf("split plain server address: %v", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("parse plain server port: %v", err)
	}
	env := slowWriteFollowerEnv(t, fmt.Sprintf("127.0.0.1:%d", port), port, nil,
		domain.ForwardRetryConfig{
			Enabled:               true,
			MaxAttempts:           3,
			PerAttemptTimeout:     300 * time.Millisecond,
			TotalBudget:           time.Second,
			RetryAfterSeconds:     1,
			ResponseHeaderTimeout: 5 * time.Second,
		})

	resp, err := http.Post(env.base+"/v1/traces", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("POST /v1/traces: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (body %s)", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "leader unreachable") {
		t.Fatalf("body = %q, want leader unreachable", body)
	}
}
