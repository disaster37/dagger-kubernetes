package handler

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/disaster37/go-secguard"
	sgconfig "github.com/disaster37/go-secguard/config"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/observ"
	"github.com/disaster/dagger-kubernetes/internal/repository"
	"github.com/disaster/dagger-kubernetes/internal/service"
)

// testEnv bundles a Server with its backing services + repos for handler tests.
type testEnv struct {
	orgID    string
	server   *Server
	users    *service.UserService
	groups   *service.GroupService
	projects *service.ProjectService
	tokens   *service.TokenService
	auth     *service.AuthService
	jwt      *service.JWTService
	sessions *service.Store
	store    *repository.RaftStore
	device   *service.MemoryDeviceAuthStore
}

// newTestStore builds a single-node in-memory Raft store for handler tests.
func newTestStore(t *testing.T) *repository.RaftStore {
	t.Helper()
	store, err := repository.NewInmemRaftStore("handler-test", observ.NewTestLogger(), 5*time.Second)
	if err != nil {
		t.Fatalf("NewInmemRaftStore: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := store.WaitForLeader(ctx); err != nil {
		t.Fatalf("WaitForLeader: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// newTestEnv builds a Server wired to a temp in-memory Raft store + stub fleet,
// with auth always enabled and a default security guard.
func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	guard, err := secguard.New(sgconfig.DefaultConfig())
	if err != nil {
		t.Fatalf("secguard.New: %v", err)
	}
	return newTestEnvWithGuard(t, guard)
}

// newTestEnvWithGuard builds a Server with an explicit security guard (used by
// tests that need a controllable clock).
func newTestEnvWithGuard(t *testing.T, guard *secguard.Guard) *testEnv {
	t.Helper()
	return newTestEnvFull(t, guard, nil)
}

// newTestEnvFull builds a Server with an explicit security guard and CORS
// allowlist.
func newTestEnvFull(t *testing.T, guard *secguard.Guard, corsOrigins []string) *testEnv {
	t.Helper()
	logger := observ.NewTestLogger()

	store := newTestStore(t)

	userRepo := repository.NewUserRepo(store)
	groupRepo := repository.NewGroupRepo(store)
	projectRepo := repository.NewProjectRepo(store)
	tokenRepo := repository.NewTokenRepo(store)
	traceMetaRepo := repository.NewTraceMetaRepo(store)
	orgRepo := repository.NewOrgRepo(store)

	usersSvc := service.NewUserService(userRepo, groupRepo, logger)
	groupsSvc := service.NewGroupService(groupRepo, userRepo, logger)
	projectsSvc := service.NewProjectService(projectRepo, groupRepo, logger)
	tokensSvc := service.NewTokenService(tokenRepo, logger, testTokenEncKey())
	metaStore := repository.NewMetaStore(store)
	orgsSvc := service.NewOrgService(orgRepo, groupRepo, tokensSvc, logger).
		WithMetaStore(metaStore).
		WithDefaultQuotas(domain.OrgQuotas{})
	bootOrg, err := orgsSvc.EnsureBootstrap(context.Background(), domain.DefaultOrgDisplayName)
	if err != nil {
		t.Fatalf("bootstrap org: %v", err)
	}
	usersSvc.SetOrgRepository(orgRepo)
	jwtSvc := service.NewJWTService([]byte("test-secret-32-bytes-long-enough!!"), 15*time.Minute, 168*time.Hour)

	// Bootstrap an admin user so admin routes work in tests.
	admin, err := usersSvc.Create(context.Background(), service.CreateUserParams{Username: "admin", Password: "password123", Role: domain.RoleAdmin})
	if err != nil {
		t.Fatalf("bootstrap admin: %v", err)
	}
	_ = admin

	var legacy domain.TokenValidator
	authSvc := service.NewAuthService(usersSvc, groupRepo, tokensSvc, jwtSvc, legacy, logger)
	authSvc.SetOrgRepository(orgRepo)

	sessions := service.NewStore(2 * time.Minute)
	store.SetSessionSink(sessions)
	deviceStore := service.NewMemoryDeviceAuthStore()
	deviceAuthSvc := service.NewDeviceAuthService(deviceStore, usersSvc, groupRepo, jwtSvc, 10*time.Minute, 5*time.Second, logger)
	quotaSvc := service.NewQuotaService(sessions, groupRepo, logger).
		WithOrgRepository(orgRepo, projectRepo)
	attributionSvc := service.NewAttributionService(projectsSvc, groupRepo, traceMetaRepo, logger)
	attributionSvc.SetOrgRepository(orgRepo)

	liveHub := repository.NewLiveHub()
	pipelineLifecycle := service.NewPipelineLifecycle(attributionSvc, traceMetaRepo, sessions, liveHub, domain.PipelineConfig{}, logger, observ.NewMetrics(nil))

	mintingCA, err := repository.NewMintingCA(2 * time.Hour)
	if err != nil {
		t.Fatalf("NewMintingCA: %v", err)
	}
	versionResolver, err := service.NewResolver("v0.19.0", nil, nil)
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}
	provider := repository.NewStubProvider()
	fleetManager := service.NewManager(provider, sessions, service.ManagerConfig{
		MaxReplicasPerVersion: 3,
		MaxSessionsPerReplica: 8,
		ReplicaIdleTTL:        5 * time.Minute,
	}, logger, observ.NewMetrics(nil))
	traces := repository.NewSpanTreeReconstructor("")
	logsClient := repository.NewLogsClient("")

	connectSvc := service.NewConnectService(&domain.Config{
		Server:  domain.ServerConfig{PublicURL: "https://supv.example.com", DataHost: "data.example.com"},
		Version: domain.VersionConfig{Floor: "v0.19.0"},
	}, versionResolver, tokensSvc, logger)

	srv := NewServer(&ServerConfig{
		ControlAddr: ":0",
		DataAddr:    ":0",
		DataHost:    "localhost",
		PipelineURL: "https://supv.example.com",
	}, &Deps{
		Logger:              logger,
		Metrics:             observ.NewMetrics(nil),
		MintingCA:           mintingCA,
		FleetManager:        fleetManager,
		Sessions:            sessions,
		SessionRegistry:     repository.NewSessionRepo(store),
		VersionResolver:     versionResolver,
		Auth:                authSvc,
		InternalAuthEnabled: true,
		CookieCfg: domain.CookieConfig{
			AccessName:  "dagger_kubernetes_access",
			RefreshName: "dagger_kubernetes_refresh",
		},
		Orgs:          orgsSvc,
		Users:         usersSvc,
		Groups:        groupsSvc,
		Projects:      projectsSvc,
		Tokens:        tokensSvc,
		Quota:         quotaSvc,
		Attribution:   attributionSvc,
		TraceMeta:     traceMetaRepo,
		Traces:        traces,
		Logs:          logsClient,
		JWT:           jwtSvc,
		DeviceAuth:    deviceAuthSvc,
		OAuthProvider: "",
		HistoryStatsProvider: &stubHistoryStatsProvider{
			stats: &domain.HistoryStats{TraceCount: 0, GC: domain.HistoryGCRules{}},
		},
		HistoryPurger:      &stubHistoryPurger{result: &domain.HistoryPurgeResult{}},
		StatusProvider:     &stubStatusProvider{status: &domain.PlatformStatus{State: domain.ServiceOK, Services: []domain.ServiceStatus{}}},
		Connect:            connectSvc,
		LiveHub:            liveHub,
		Lifecycle:          pipelineLifecycle,
		LeaderInfo:         store,
		Security:           guard,
		CORSAllowedOrigins: corsOrigins,
	})

	return &testEnv{
		server:   srv,
		orgID:    bootOrg.ID,
		users:    usersSvc,
		groups:   groupsSvc,
		projects: projectsSvc,
		tokens:   tokensSvc,
		auth:     authSvc,
		jwt:      jwtSvc,
		sessions: sessions,
		store:    store,
		device:   deviceStore,
	}
}

// orgPath builds an org-scoped API path for the bootstrap org, e.g.
// orgPath("/groups") or orgPath("/groups/%s", id).
func (e *testEnv) orgPath(format string, args ...any) string {
	return fmt.Sprintf("/api/v1/orgs/%s%s", e.orgID, fmt.Sprintf(format, args...))
}

// loginAsAdmin returns an Authorization header value for the bootstrap admin.
func (e *testEnv) loginAsAdmin(t *testing.T) string {
	t.Helper()
	access, _, _, err := e.auth.Login(context.Background(), "admin", "password123")
	if err != nil {
		t.Fatalf("admin login: %v", err)
	}
	return fmt.Sprintf("Bearer %s", access)
}

// createUserAndToken creates a user named "alice" (RoleUser) + API token and
// returns the bearer header.
func (e *testEnv) createUserAndToken(t *testing.T) (string, *domain.User) {
	t.Helper()
	u, err := e.users.Create(context.Background(), service.CreateUserParams{Username: "alice", Password: "password123", Role: domain.RoleUser})
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	plaintext, _, err := e.tokens.Generate(context.Background(), u.ID)
	if err != nil {
		t.Fatalf("generate token: %v", err)
	}
	return fmt.Sprintf("Bearer %s", plaintext), u
}

// testTokenEncKey returns a fixed 32-byte AES key for handler tests so tokens
// are recoverable via the Connect-env flow.
func testTokenEncKey() []byte {
	return []byte("0123456789abcdef0123456789abcdef")
}

// --- stub collaborators for history/status handlers ---

type stubStatusProvider struct {
	status *domain.PlatformStatus
	err    error
}

func (p *stubStatusProvider) Status(context.Context) (*domain.PlatformStatus, error) {
	return p.status, p.err
}

type stubHistoryStatsProvider struct {
	stats *domain.HistoryStats
	err   error
}

func (s *stubHistoryStatsProvider) Stats(context.Context) (*domain.HistoryStats, error) {
	return s.stats, s.err
}
func (s *stubHistoryStatsProvider) StatsForOrg(ctx context.Context, _ string) (*domain.HistoryStats, error) {
	return s.Stats(ctx)
}

func (s *stubHistoryStatsProvider) GCRules() domain.HistoryGCRules { return domain.HistoryGCRules{} }

type stubHistoryPurger struct {
	result *domain.HistoryPurgeResult
	err    error
}

func (p *stubHistoryPurger) Purge(context.Context, domain.HistoryPurgeRequest) (*domain.HistoryPurgeResult, error) {
	return p.result, p.err
}
func (p *stubHistoryPurger) PurgeAll(context.Context) (*domain.HistoryPurgeResult, error) {
	return p.result, p.err
}

type stubTraceRepo struct {
	trace *domain.TraceInfo
	err   error
	calls int
}

func (s *stubTraceRepo) GetTrace(ctx context.Context, traceID string) (*domain.TraceInfo, error) {
	s.calls++
	return s.trace, s.err
}
