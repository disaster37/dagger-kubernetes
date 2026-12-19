package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"io"
	"strings"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/handler"
	"github.com/disaster/dagger-kubernetes/internal/observ"
	"github.com/disaster/dagger-kubernetes/internal/repository"
	"github.com/disaster/dagger-kubernetes/internal/service"
)

// loopPreventionHeader is the follower->leader forward marker that makes a
// request be served locally, preventing a forwarding loop.
const loopPreventionHeader = "X-Dagger-Kubernetes-Leader-Forwarded"

// stubLeaderInfo stubs the Raft leadership view used by the forward middleware.
type stubLeaderInfo struct {
	leader bool
	addr   string
}

func (s *stubLeaderInfo) IsLeader() bool        { return s.leader }
func (s *stubLeaderInfo) LeaderAddress() string { return s.addr }

// probeTestEnv is a running control plane with Raft-backed probes wired.
type probeTestEnv struct {
	base string
}

// newProbeTestEnv builds the probe fixture. leader is the Raft clean-state view
// that gates /readyz, startup the Raft join view that gates /startup, and
// leaderInfo the leadership view used by the forward middleware.
func newProbeTestEnv(t *testing.T, leader domain.RaftCleanState, startup domain.StartupProvider, leaderInfo *stubLeaderInfo, opts ...func(*handler.ServerConfig)) *probeTestEnv {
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
	statusSvc := service.NewStatusService(&domain.Config{}, fleetManager, logger, leader)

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
		StartupProvider: startup,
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

	return &probeTestEnv{base: fmt.Sprintf("http://localhost%s", controlAddr)}
}

// get performs an unauthenticated GET and returns the status code and body.
func (e *probeTestEnv) get(t *testing.T, path string) (status int, body string) {
	t.Helper()
	req, err := http.NewRequest("GET", fmt.Sprintf("%s%s", e.base, path), http.NoBody)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

// TestProbeLivezIsNeverMembershipGated proves /livez answers 200 regardless of
// Raft membership state, so a draining or removed pod is never restarted
// mid-drain.
func TestProbeLivezIsNeverMembershipGated(t *testing.T) {
	env := newProbeTestEnv(t, &stubRaftCleanState{clean: false}, nil, &stubLeaderInfo{leader: false})

	status, body := env.get(t, "/livez")
	if status != http.StatusOK {
		t.Fatalf("/livez status = %d, want 200 (body %s)", status, body)
	}
	var payload map[string]string
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		t.Fatalf("decode /livez: %v", err)
	}
	if payload["status"] != "ok" {
		t.Fatalf("/livez status field = %q, want ok", payload["status"])
	}
}

// TestProbeStartupAndReadyzFollowRaftState proves /startup tracks IsStarted and
// /readyz tracks IsCleanState, which is what keeps traffic off pods that have
// not joined the cluster or are draining/removed.
func TestProbeStartupAndReadyzFollowRaftState(t *testing.T) {
	raftStore := newIntegrationStore(t) // joined: IsStarted + IsCleanState are true
	env := newProbeTestEnv(t, raftStore, raftStore, &stubLeaderInfo{leader: true})

	status, body := env.get(t, "/startup")
	if status != http.StatusOK {
		t.Fatalf("/startup status = %d, want 200 after WaitForLeader (body %s)", status, body)
	}
	status, body = env.get(t, "/readyz")
	if status != http.StatusOK {
		t.Fatalf("/readyz status = %d, want 200 for a clean Raft state (body %s)", status, body)
	}

	// The same pod with an unclean Raft state must be unready.
	unclean := newProbeTestEnv(t, &stubRaftCleanState{clean: false}, nil, &stubLeaderInfo{leader: true})
	status, body = unclean.get(t, "/readyz")
	if status != http.StatusServiceUnavailable {
		t.Fatalf("/readyz status = %d, want 503 while Raft is not clean (body %s)", status, body)
	}
}

// TestLeaderForwardLoopPrevention proves the public listener never trusts the
// loop-prevention marker: a client that sets it on a follower is still
// forwarded to the leader (and fails with 503 + Retry-After when no leader is
// reachable), instead of being served stale by the follower. The marker is
// honored only on the internal mTLS listener (see handler.TestStripForwardMarkers
// and handler.TestForwardMarkersStrippedOnPublicListener).
func TestLeaderForwardLoopPrevention(t *testing.T) {
	env := newProbeTestEnv(t, &stubRaftCleanState{clean: true}, nil, &stubLeaderInfo{leader: false},
		func(c *handler.ServerConfig) {
			c.ForwardRetry = domain.ForwardRetryConfig{
				Enabled:           true,
				MaxAttempts:       2,
				PerAttemptTimeout: 500 * time.Millisecond,
				TotalBudget:       time.Second,
				RetryAfterSeconds: 1,
			}
		})

	// postForward returns the status and Retry-After of the answer, closing the
	// body inside the helper so no caller can leak it.
	postForward := func(marker string) (int, string) {
		t.Helper()
		req, err := http.NewRequest("POST", fmt.Sprintf("%s/v1/engines", env.base), strings.NewReader("{}"))
		if err != nil {
			t.Fatalf("build request: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		if marker != "" {
			req.Header.Set(loopPreventionHeader, marker)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /v1/engines: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		return resp.StatusCode, resp.Header.Get("Retry-After")
	}

	status, retryAfter := postForward("")
	if status != http.StatusServiceUnavailable {
		t.Fatalf("forward without a leader = %d, want 503", status)
	}
	if retryAfter != "1" {
		t.Fatalf("Retry-After = %q, want 1 (the retry hint after the forward retries are exhausted)", retryAfter)
	}

	status, _ = postForward("true")
	if status != http.StatusServiceUnavailable {
		t.Fatalf("a public request carrying the marker must still be forwarded (=503), got %d", status)
	}
}
