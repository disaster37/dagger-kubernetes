package integration

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/disaster/dagger-kubernetes/internal/handler"
	"github.com/disaster/dagger-kubernetes/internal/observ"
	"github.com/disaster/dagger-kubernetes/internal/repository"
	"github.com/disaster/dagger-kubernetes/internal/service"
)

// connGuardServer is a real supervisor control plane used to prove the SEC-004
// connection cap and slot release end to end over HTTP.
type connGuardServer struct {
	base    string
	metrics *observ.Metrics
}

// startConnGuardServer boots the real server on a free listener with the given
// connection cap and a timed shutdown in t.Cleanup.
func startConnGuardServer(t *testing.T, maxConns int) *connGuardServer {
	t.Helper()
	logger := observ.NewTestLogger()
	store := newIntegrationStore(t)

	userRepo := repository.NewUserRepo(store)
	groupRepo := repository.NewGroupRepo(store)
	tokenRepo := repository.NewTokenRepo(store)
	traceMetaRepo := repository.NewTraceMetaRepo(store)
	usersSvc := service.NewUserService(userRepo, groupRepo, logger)
	groupsSvc := service.NewGroupService(groupRepo, userRepo, logger)
	tokensSvc := service.NewTokenService(tokenRepo, logger, nil)
	orgsSvc, _ := newIntegrationOrgService(t, store, groupRepo, tokensSvc, logger)
	jwtSvc := service.NewJWTService([]byte("integration-secret-32-bytes-ok!!"), 15*time.Minute, 168*time.Hour)
	authSvc := service.NewAuthService(usersSvc, groupRepo, tokensSvc, jwtSvc, nil, logger)
	sessions := service.NewStore(2 * time.Minute)
	store.SetSessionSink(sessions)
	fleetManager := service.NewManager(repository.NewStubProvider(), sessions, service.ManagerConfig{}, logger, observ.NewMetrics(nil))
	quotaSvc := service.NewQuotaService(sessions, groupRepo, logger)
	attributionSvc := service.NewAttributionService(service.NewProjectService(repository.NewProjectRepo(store), groupRepo, logger), groupRepo, traceMetaRepo, logger)
	mintingCA, err := repository.NewMintingCA(2 * time.Hour)
	if err != nil {
		t.Fatalf("NewMintingCA: %v", err)
	}
	versionResolver, err := service.NewResolver("v0.19.0", nil, nil)
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}

	// A private registry keeps the assertions independent of the /metrics
	// endpoint's process-wide gatherer and of every other test in this binary.
	metrics := observ.NewMetrics(prometheus.NewRegistry())
	control := freeListener(t)
	data := freeListener(t)
	srv := handler.NewServer(&handler.ServerConfig{
		ControlAddr:     listenerAddr(control),
		DataAddr:        listenerAddr(data),
		ControlListener: control,
		DataListener:    data,
		DataHost:        "localhost",
		PipelineURL:     "https://example.com",
		MaxControlConns: maxConns,
	}, &handler.Deps{
		Logger: logger, Metrics: metrics,
		MintingCA: mintingCA, FleetManager: fleetManager, Sessions: sessions,
		SessionRegistry: repository.NewSessionRepo(store), VersionResolver: versionResolver,
		Auth: authSvc, InternalAuthEnabled: true, Users: usersSvc, Groups: groupsSvc,
		Orgs: orgsSvc, Tokens: tokensSvc, Quota: quotaSvc, Attribution: attributionSvc,
		TraceMeta: traceMetaRepo, Traces: repository.NewSpanTreeReconstructor(""),
		Logs: repository.NewLogsClient(""), JWT: jwtSvc,
	})

	serverTLS, err := mintingCA.TLSCertificate()
	if err != nil {
		t.Fatalf("TLSCertificate: %v", err)
	}
	startCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Start(startCtx, serverTLS); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutdownCancel()
		_ = srv.Shutdown(shutdownCtx)
	})

	base := fmt.Sprintf("http://%s", control.Addr().String())
	return &connGuardServer{base: base, metrics: metrics}
}

// freshClient returns a client that opens a new connection per request, the
// shape of the per-pod /livez probe.
func freshClient() *http.Client {
	return &http.Client{
		Timeout:   10 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
	}
}

// getEventually performs one request, retrying while the previous connection's
// slot is still being released. A genuine slot leak never recovers and fails.
func (s *connGuardServer) getEventually(t *testing.T, client *http.Client, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		code, err := s.get(t, client, path)
		if err == nil && code == http.StatusOK {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("GET %s never succeeded: code=%d err=%v", path, code, err)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// get performs one request and returns the status code.
func (s *connGuardServer) get(t *testing.T, client *http.Client, path string) (int, error) {
	t.Helper()
	resp, err := client.Get(s.base + path)
	if err != nil {
		return 0, err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

// inUse reports the public control listener's in-use connection slots.
func (s *connGuardServer) inUse(t *testing.T) float64 {
	t.Helper()
	return testutil.ToFloat64(s.metrics.ControlConnectionsInUse.WithLabelValues("public"))
}

// dropped reports the shared control-plane drop counter.
func (s *connGuardServer) dropped(t *testing.T) float64 {
	t.Helper()
	return testutil.ToFloat64(s.metrics.ControlConnectionsDroppedTotal)
}

// waitForInUse polls the in-use gauge until it equals want.
func (s *connGuardServer) waitForInUse(t *testing.T, want float64) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if got := s.inUse(t); got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("in-use gauge never reached %v (last %v)", want, s.inUse(t))
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// TestConnGuardSequentialAndOverCap drives the SEC-004 connection cap through
// the real HTTP server: cap+50 sequential fresh-connection requests are all
// served and release their slots, an over-cap connection is dropped and
// counted, and the server keeps serving afterwards.
func TestConnGuardSequentialAndOverCap(t *testing.T) {
	const maxConns = 8
	srv := startConnGuardServer(t, maxConns)
	// A served request implies the listener is up.
	client := freshClient()
	deadline := time.Now().Add(10 * time.Second)
	for {
		code, err := srv.get(t, client, "/livez")
		if err == nil && code == http.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("/livez never became ready: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	srv.waitForInUse(t, 0)
	droppedBefore := srv.dropped(t)

	// cap+50 sequential requests over fresh connections: every slot must be
	// returned, so nothing is ever dropped as over-cap.
	for i := 0; i < maxConns+50; i++ {
		srv.getEventually(t, freshClient(), "/livez")
	}
	srv.waitForInUse(t, 0) // every sequential slot was released
	if got := srv.dropped(t); got != droppedBefore {
		t.Fatalf("dropped_total = %v after the sequential burst, want %v", got, droppedBefore)
	}

	// Saturate the cap with connections that never send a request, then prove
	// the next one is dropped instead of served.
	held := make([]net.Conn, 0, maxConns)
	for i := 0; i < maxConns; i++ {
		conn, err := net.DialTimeout("tcp", strings.TrimPrefix(srv.base, "http://"), 10*time.Second)
		if err != nil {
			t.Fatalf("hold connection %d: %v", i, err)
		}
		held = append(held, conn)
	}
	if _, err := srv.get(t, freshClient(), "/livez"); err == nil {
		t.Fatal("a request above the connection cap must not be served")
	}
	for _, conn := range held {
		_ = conn.Close()
	}

	// The over-cap connection is counted and the released slots are usable.
	deadline = time.Now().Add(10 * time.Second)
	for srv.dropped(t) <= droppedBefore {
		if time.Now().After(deadline) {
			t.Fatal("dropped_total did not count the over-cap connection")
		}
		time.Sleep(25 * time.Millisecond)
	}
	srv.waitForInUse(t, 0)
	if code, err := srv.get(t, freshClient(), "/livez"); err != nil || code != http.StatusOK {
		t.Fatalf("/livez after the over-cap burst: code=%d err=%v", code, err)
	}
}

// TestConnGuardKeepAliveHoldsOneSlot proves a keep-alive connection reuses one
// slot for many requests instead of consuming one per request, so it never
// counts toward the cap more than once.
func TestConnGuardKeepAliveHoldsOneSlot(t *testing.T) {
	const maxConns = 4
	srv := startConnGuardServer(t, maxConns)

	transport := &http.Transport{}
	client := &http.Client{Timeout: 10 * time.Second, Transport: transport}
	defer transport.CloseIdleConnections()
	deadline := time.Now().Add(10 * time.Second)
	for {
		code, err := srv.get(t, client, "/livez")
		if err == nil && code == http.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("/livez never became ready: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	for i := 0; i < 50; i++ {
		code, err := srv.get(t, client, "/livez")
		if err != nil || code != http.StatusOK {
			t.Fatalf("keep-alive request %d: code=%d err=%v", i+1, code, err)
		}
	}
	// 51 requests over one pooled connection consumed exactly one slot.
	if got := srv.inUse(t); got != 1 {
		t.Fatalf("in-use gauge = %v with one keep-alive connection open, want 1", got)
	}
}
