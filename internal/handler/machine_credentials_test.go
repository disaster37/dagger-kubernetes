package handler

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/common/config"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/cloudwego/hertz/pkg/route"
	"github.com/cloudwego/hertz/pkg/route/param"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/repository"
	"github.com/disaster/dagger-kubernetes/internal/service"
)

// machineCredEnv is a handler test environment whose auth service resolves
// per-run credentials and re-checks service-account org membership, i.e. the
// full machine-credential model (SEC-001/SEC-003).
type machineCredEnv struct {
	*testEnv
	creds *repository.ScopedCredentialRepo
}

// newMachineCredEnv wires the per-run credential store and the membership
// re-check into the test environment's auth service.
func newMachineCredEnv(t *testing.T) *machineCredEnv {
	t.Helper()
	env := newTestEnv(t)
	creds := repository.NewScopedCredentialRepo(env.store)
	env.auth.SetScopedCredentialRepository(creds)
	env.auth.SetOrgMembership(env.server.orgs)
	// Wire the real GraphQL executor so the credential gate is exercised on the
	// live /query path rather than short-circuiting on "graphql disabled".
	env.server.cloudGraphQL = repository.NewCloudGraphQL(
		repository.NewUserRepo(env.store),
		repository.NewOrgRepo(env.store),
		repository.NewGroupRepo(env.store),
		repository.NewTraceMetaRepo(env.store),
		repository.NewCheckRunRepo(env.store),
		domain.GraphQLConfig{MaxDepth: 15, MaxSelections: 250, MaxQueryBytes: 65536, MaxParallelism: 10},
	)
	// A real (empty) remote cache keeps /v1/engine on its authorization path
	// instead of short-circuiting with "remote cache disabled".
	index, err := repository.OpenBboltCacheIndex(t.TempDir() + "/cache-index.db")
	if err != nil {
		t.Fatalf("open cache index: %v", err)
	}
	t.Cleanup(func() { _ = index.Close() })
	env.server.remoteCache = service.NewRemoteCacheService(index, nil, time.Hour, 0, 1, 0, time.Hour, env.server.metrics, env.server.logger)
	return &machineCredEnv{testEnv: env, creds: creds}
}

// seedRunCredential stores a per-run credential and returns its plaintext
// bearer. Only the hash is persisted; the plaintext is what a job pod sees.
func (e *machineCredEnv) seedRunCredential(t *testing.T, runID, repo, kind string, fork bool) string {
	t.Helper()
	plaintext := fmt.Sprintf("runcred-%s-%d", runID, time.Now().UnixNano())
	cred := &domain.ScopedCredential{
		Hash:      service.HashRunCredential(plaintext),
		RunID:     runID,
		Kind:      kind,
		OrgID:     e.orgID,
		Repo:      repo,
		IsFork:    fork,
		ExpiresAt: time.Now().Add(time.Hour),
	}
	if err := e.creds.Put(context.Background(), cred); err != nil {
		t.Fatalf("seed run credential: %v", err)
	}
	return plaintext
}

// seedServiceAccount creates a least-privilege service account in the
// bootstrap organization and returns its dct_ bearer.
func (e *machineCredEnv) seedServiceAccount(t *testing.T, username, scope string, repos []string) string {
	t.Helper()
	ctx := context.Background()
	u, err := e.users.Create(ctx, service.CreateUserParams{
		Username:      username,
		Password:      "password123",
		Role:          domain.RoleUser,
		AccountType:   string(domain.AccountTypeService),
		ServiceScope:  scope,
		ServiceRepos:  repos,
		AssignedOrgID: e.orgID,
	})
	if err != nil {
		t.Fatalf("create %s service account: %v", scope, err)
	}
	if err := e.server.orgs.SetMember(ctx, e.orgID, u.ID, domain.OrgMember); err != nil {
		t.Fatalf("add %s service account to its organization: %v", scope, err)
	}
	plaintext, _, err := e.tokens.Generate(ctx, u.ID)
	if err != nil {
		t.Fatalf("generate %s service-account token: %v", scope, err)
	}
	return plaintext
}

// seedEngineToken mints the organization's trusted engine credential.
func (e *machineCredEnv) seedEngineToken(t *testing.T) string {
	t.Helper()
	token, err := e.server.orgs.EnsureEngineToken(context.Background(), e.orgID)
	if err != nil {
		t.Fatalf("mint engine token: %v", err)
	}
	return token
}

// machineCredRoutes registers the endpoints the credential policy governs.
func machineCredRoutes(s *Server) *route.Engine {
	e := route.NewEngine(config.NewOptions(nil))
	e.POST("/v1/engines", s.handleEngines)
	e.POST("/v1/traces", s.handleOTel("traces"))
	e.POST("/v1/logs", s.handleOTel("logs"))
	e.POST("/v1/metrics", s.handleOTel("metrics"))
	e.GET("/v1/engine", s.handleRemoteCacheWS)
	e.POST("/query", s.handleCloudGraphQL)
	e.GET("/metrics", s.handleMetrics)
	e.GET("/api/v1/tokens/me", s.handleMyTokenMeta)
	e.POST("/api/v1/checks/runs/:id/load", s.handleCheckRunLoad)
	e.POST("/api/v1/checks/runs/:id/approve", s.handleCheckRunApprove)
	e.GET("/api/v1/cli/:version", s.handleCLIDownload)
	return e
}

// countingCollector is an OTLP collector stand-in that records how many
// requests reached it, so "zero collector proxy" is observable.
type countingCollector struct {
	*httptest.Server
	requests atomic.Int64
}

func newCountingCollector(t *testing.T) *countingCollector {
	t.Helper()
	c := &countingCollector{}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		c.requests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(c.Close)
	return c
}

func (c *countingCollector) count() int64 { return c.requests.Load() }

// postOTLP performs a control-plane request with a bearer and org header.
func postOTLP(e *route.Engine, method, path, bearer, orgID, repo string, body []byte) *ut.ResponseRecorder {
	headers := []ut.Header{{Key: "Authorization", Value: "Bearer " + bearer}}
	if orgID != "" {
		headers = append(headers, ut.Header{Key: orgHeaderName, Value: orgID})
	}
	if repo != "" {
		headers = append(headers, ut.Header{Key: "X-Dagger-Repo", Value: repo})
	}
	if body != nil {
		headers = append(headers, ut.Header{Key: "Content-Type", Value: "application/x-protobuf"})
	}
	var req *ut.Body
	if body != nil {
		req = &ut.Body{Body: bytes.NewReader(body), Len: len(body)}
	}
	return ut.PerformRequest(e, method, path, req, headers...)
}

// TestMachineRouteDeniedIsDenyDefault proves the single enforcement point: every
// machine credential is denied by default and only its explicit allowlist
// passes. Fork run credentials have NO OTLP route and no cache route at all.
func TestMachineRouteDeniedIsDenyDefault(t *testing.T) {
	reqCtx := func(name, value string) *app.RequestContext {
		c := app.NewContext(0)
		if name != "" {
			c.Params = append(c.Params, param.Param{Key: name, Value: value})
		}
		return c
	}
	forkRun := &domain.Identity{Method: domain.AuthRunCredential, RunID: "check-fork-1", IsForkRun: true, OrgID: "org-1", Repo: "acme/repo"}
	trustedRun := &domain.Identity{Method: domain.AuthRunCredential, RunID: "check-trusted-1", OrgID: "org-1", Repo: "acme/repo"}
	engine := &domain.Identity{Method: domain.AuthEngineToken, OrgID: "org-1"}
	ciAccount := &domain.Identity{Method: domain.AuthServiceAccountToken, ServiceScope: string(domain.ServiceScopeCI), OrgID: "org-1"}
	telemetryAccount := &domain.Identity{Method: domain.AuthServiceAccountToken, ServiceScope: string(domain.ServiceScopeTelemetry), OrgID: "org-1", ServiceRepos: []string{"acme/repo"}}
	// A service-account JWT session carries the machine flags, so it is held to
	// the self-service allowlist even though its method is AuthJWT.
	ciSession := &domain.Identity{Method: domain.AuthJWT, AccountType: string(domain.AccountTypeService), ServiceScope: string(domain.ServiceScopeCI), OrgID: "org-1"}
	human := &domain.Identity{Method: domain.AuthAPIToken, UserID: "u-1"}

	cases := []struct {
		name   string
		id     *domain.Identity
		method string
		path   string
		param  string
		value  string
		want   bool
	}{
		{name: "human is never gated here", id: human, method: "POST", path: "/v1/traces", want: false},

		// Engine credential (dge_): cache + OTLP only.
		{name: "engine may read the org cache", id: engine, method: "GET", path: "/v1/engine", want: false},
		{name: "engine may ingest traces", id: engine, method: "POST", path: "/v1/traces", want: false},
		{name: "engine may ingest logs", id: engine, method: "POST", path: "/v1/logs", want: false},
		{name: "engine may ingest metrics", id: engine, method: "POST", path: "/v1/metrics", want: false},
		{name: "engine may not provision engines", id: engine, method: "POST", path: "/v1/engines", want: true},
		{name: "engine may not use graphql", id: engine, method: "POST", path: "/query", want: true},
		{name: "engine may not approve runs", id: engine, method: "POST", path: "/api/v1/checks/runs/:id/approve", want: true},

		// Trusted run credential: cache, OTLP, own-run callbacks, GraphQL.
		{name: "trusted run may use the cache", id: trustedRun, method: "GET", path: "/v1/engine", want: false},
		{name: "trusted run may ingest traces", id: trustedRun, method: "POST", path: "/v1/traces", want: false},
		{name: "trusted run may provision engines", id: trustedRun, method: "POST", path: "/v1/engines", want: false},
		{name: "trusted run may use graphql", id: trustedRun, method: "POST", path: "/query", want: false},
		{name: "trusted run may load its own run", id: trustedRun, method: "POST", path: "/api/v1/checks/runs/:id/load", param: "id", value: "check-trusted-1", want: false},
		{name: "trusted run may not load another run", id: trustedRun, method: "POST", path: "/api/v1/checks/runs/:id/load", param: "id", value: "check-other", want: true},
		{name: "trusted run may not approve", id: trustedRun, method: "POST", path: "/api/v1/checks/runs/:id/approve", want: true},

		// Fork run credential: own-run callbacks + fork fleet only.
		{name: "fork run may provision onto the fork fleet", id: forkRun, method: "POST", path: "/v1/engines", want: false},
		{name: "fork run may load its own run", id: forkRun, method: "POST", path: "/api/v1/checks/runs/:id/load", param: "id", value: "check-fork-1", want: false},
		{name: "fork run may not use the cache", id: forkRun, method: "GET", path: "/v1/engine", want: true},
		{name: "fork run may not ingest traces", id: forkRun, method: "POST", path: "/v1/traces", want: true},
		{name: "fork run may not ingest logs", id: forkRun, method: "POST", path: "/v1/logs", want: true},
		{name: "fork run may not ingest metrics", id: forkRun, method: "POST", path: "/v1/metrics", want: true},
		{name: "fork run may not approve", id: forkRun, method: "POST", path: "/api/v1/checks/runs/:id/approve", want: true},

		// CI service account: self-service + CLI downloads + read-only GraphQL.
		{name: "ci account may read its own token", id: ciAccount, method: "GET", path: "/api/v1/tokens/me", want: false},
		{name: "ci account may download the cli", id: ciAccount, method: "GET", path: "/api/v1/cli/:version", want: false},
		{name: "ci account may query graphql", id: ciAccount, method: "POST", path: "/query", want: false},
		{name: "ci account may not provision engines", id: ciAccount, method: "POST", path: "/v1/engines", want: true},
		{name: "ci account may not use the cache", id: ciAccount, method: "GET", path: "/v1/engine", want: true},
		{name: "ci account may not approve", id: ciAccount, method: "POST", path: "/api/v1/checks/runs/:id/approve", want: true},
		{name: "ci session may not query graphql", id: ciSession, method: "POST", path: "/query", want: true},

		// Telemetry service account: OTLP ingest only.
		{name: "telemetry may ingest traces", id: telemetryAccount, method: "POST", path: "/v1/traces", want: false},
		{name: "telemetry may ingest logs", id: telemetryAccount, method: "POST", path: "/v1/logs", want: false},
		{name: "telemetry may ingest metrics", id: telemetryAccount, method: "POST", path: "/v1/metrics", want: false},
		{name: "telemetry may not query graphql", id: telemetryAccount, method: "POST", path: "/query", want: true},
		{name: "telemetry may not read the cache", id: telemetryAccount, method: "GET", path: "/v1/engine", want: true},
		{name: "telemetry may not provision engines", id: telemetryAccount, method: "POST", path: "/v1/engines", want: true},
		{name: "telemetry may not scrap legal endpoints", id: telemetryAccount, method: "POST", path: "/api/v1/checks/runs/:id/load", want: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := machineRouteDenied(tc.id, tc.method, tc.path, reqCtx(tc.param, tc.value))
			if got != tc.want {
				t.Fatalf("machineRouteDenied(%s %s) = %v, want %v", tc.method, tc.path, got, tc.want)
			}
		})
	}
}

// TestForkRunCredentialDeniedEveryOTLPRoute is the mandatory integrity check: a
// fork run credential is refused on /v1/traces, /v1/logs and /v1/metrics inside
// resolveIdentity, before handleOTel runs, with zero side effects on the
// collector, the live streams, the OTLP archive, trace attribution and the
// remote cache. A cross-run trace-ID injection attempt is included.
func TestForkRunCredentialDeniedEveryOTLPRoute(t *testing.T) {
	env := newMachineCredEnv(t)
	s := env.server

	collector := newCountingCollector(t)
	s.otelProxy = s.newHertzProxy(collector.URL, nil)
	archive := repository.NewMemoryOTLPArchive()
	s.otlpStream = service.NewOTLPStreamService(archive, nil, s.logger)

	otherTraceID := "ffffffffffffffffffffffffffffffff"
	liveConn := subscribeCaptureClient(t, s.liveHub, otherTraceID)

	forkToken := env.seedRunCredential(t, "check-fork-run-1", "acme/repo", service.RunKindCheck, true)
	routes := machineCredRoutes(s)

	cacheHits := s.metrics.RemoteCacheLookupHits.WithLabelValues(s.remoteCacheNamespaceFor(env.orgID))
	cacheHitsBefore := testutil.ToFloat64(cacheHits)
	ctx := context.Background()

	bodies := map[string][]byte{
		"/v1/traces": otlpTraceBody(t),
		// A log record naming another run's trace: the classic cross-run
		// trace-ID injection attempt.
		"/v1/logs":    otlpLogsBody(t, otherTraceID),
		"/v1/metrics": otlpTraceBody(t),
	}
	for path, body := range bodies {
		resp := postOTLP(routes, "POST", path, forkToken, env.orgID, "acme/repo", body)
		if got := resp.Result().StatusCode(); got != http.StatusForbidden {
			t.Fatalf("POST %s with a fork run credential = %d, want 403 (body=%s)", path, got, resp.Result().Body())
		}
	}

	if got := collector.count(); got != 0 {
		t.Fatalf("collector proxied %d fork requests, want 0", got)
	}
	chunks, err := archive.ChunksAfter(ctx, env.orgID, otherTraceID, "logs", 0)
	if err != nil {
		t.Fatalf("read archive: %v", err)
	}
	if len(chunks) != 0 {
		t.Fatalf("archived %d fork chunks, want 0", len(chunks))
	}
	if chunks, err := archive.ChunksAfter(ctx, env.orgID, testTraceID, "traces", 0); err != nil {
		t.Fatalf("read archive: %v", err)
	} else if len(chunks) != 0 {
		t.Fatalf("archived %d fork trace chunks, want 0", len(chunks))
	}
	// Live-stream side effect: nothing may be broadcast for the injected trace.
	if got := liveConn.String(); got != "" {
		t.Fatalf("fork credential produced live-stream output %q, want none", got)
	}
	// Trace attribution side effect: no trace_meta row may exist.
	for _, traceID := range []string{testTraceID, otherTraceID} {
		if _, err := s.traceMeta.Get(ctx, traceID); err == nil {
			t.Fatalf("fork credential attributed trace %s, want no trace_meta row", traceID)
		}
	}
	if got := testutil.ToFloat64(cacheHits); got != cacheHitsBefore {
		t.Fatalf("fork credential touched the remote cache (%v -> %v)", cacheHitsBefore, got)
	}
	// Fork credentials also must not reach the org cache or check approvals.
	if resp := postOTLP(routes, "GET", "/v1/engine", forkToken, env.orgID, "", nil); resp.Result().StatusCode() != http.StatusForbidden {
		t.Fatalf("GET /v1/engine with a fork run credential = %d, want 403", resp.Result().StatusCode())
	}
}

// TestTrustedRunCredentialOTLPSideEffects is the positive control for the test
// above: the same OTLP body under a trusted run credential does reach the
// collector, the live stream and trace attribution, so the negative assertions
// above are not vacuous.
func TestTrustedRunCredentialOTLPSideEffects(t *testing.T) {
	env := newMachineCredEnv(t)
	s := env.server

	collector := newCountingCollector(t)
	s.otelProxy = s.newHertzProxy(collector.URL, nil)
	archive := repository.NewMemoryOTLPArchive()
	s.otlpStream = service.NewOTLPStreamService(archive, nil, s.logger)
	liveConn := subscribeCaptureClient(t, s.liveHub, testTraceID)

	trustedToken := env.seedRunCredential(t, "check-trusted-run-1", "acme/repo", service.RunKindCheck, false)
	routes := machineCredRoutes(s)

	resp := postOTLP(routes, "POST", "/v1/traces", trustedToken, env.orgID, "acme/repo", otlpTraceBody(t))
	if got := resp.Result().StatusCode(); got != http.StatusOK {
		t.Fatalf("trusted run credential POST /v1/traces = %d, want 200 (body=%s)", got, resp.Result().Body())
	}
	if got := collector.count(); got != 1 {
		t.Fatalf("collector proxied %d requests, want 1", got)
	}
	waitForString(t, liveConn, `"type":"trace_update"`)
	if _, err := s.traceMeta.Get(context.Background(), testTraceID); err != nil {
		t.Fatalf("trusted ingest must attribute the trace: %v", err)
	}
}

// TestTelemetryServiceAccountRepoBinding proves the telemetry ingest policy: the
// credential may only export telemetry for its own repositories, and any other
// repository is refused before the collector is reached.
func TestTelemetryServiceAccountRepoBinding(t *testing.T) {
	env := newMachineCredEnv(t)
	s := env.server

	collector := newCountingCollector(t)
	s.otelProxy = s.newHertzProxy(collector.URL, nil)
	routes := machineCredRoutes(s)

	token := env.seedServiceAccount(t, "telemetry-bot", string(domain.ServiceScopeTelemetry), []string{"acme/allowed"})

	// Metrics binding comes from the required X-Dagger-Repo header.
	if resp := postOTLP(routes, "POST", "/v1/metrics", token, env.orgID, "acme/other", otlpTraceBody(t)); resp.Result().StatusCode() != http.StatusForbidden {
		t.Fatalf("metrics for a foreign repo = %d, want 403", resp.Result().StatusCode())
	}
	if got := collector.count(); got != 0 {
		t.Fatalf("collector proxied %d rejected requests, want 0", got)
	}
	if resp := postOTLP(routes, "POST", "/v1/metrics", token, env.orgID, "acme/allowed", otlpTraceBody(t)); resp.Result().StatusCode() != http.StatusOK {
		t.Fatalf("metrics for the allowed repo = %d, want 200 (body=%s)", resp.Result().StatusCode(), resp.Result().Body())
	}
	if got := collector.count(); got != 1 {
		t.Fatalf("collector proxied %d requests, want 1", got)
	}

	// The telemetry credential cannot reach any other data route.
	for _, tc := range []struct{ method, path string }{
		{"POST", "/query"},
		{"GET", "/v1/engine"},
		{"POST", "/v1/engines"},
		{"POST", "/api/v1/checks/runs/check-1/approve"},
	} {
		resp := postOTLP(routes, tc.method, tc.path, token, env.orgID, "", []byte(`{}`))
		if got := resp.Result().StatusCode(); got != http.StatusForbidden {
			t.Fatalf("%s %s as a telemetry account = %d, want 403", tc.method, tc.path, got)
		}
	}
}

// TestCIAccountGraphQLAndApprovalDenials proves the ci service-account policy:
// read-only GraphQL inside its organization and nothing that mutates or
// approves.
func TestCIAccountGraphQLAndApprovalDenials(t *testing.T) {
	env := newMachineCredEnv(t)
	s := env.server
	routes := machineCredRoutes(s)
	token := env.seedServiceAccount(t, "ci-bot", string(domain.ServiceScopeCI), nil)

	mutation := []byte(`{"query":"mutation { rerunChecks(id: \"check-1\") { id } }"}`)
	if resp := postOTLP(routes, "POST", "/query", token, env.orgID, "", mutation); resp.Result().StatusCode() != http.StatusForbidden {
		t.Fatalf("graphql mutation as a ci account = %d, want 403 (body=%s)", resp.Result().StatusCode(), resp.Result().Body())
	}
	orgwide := []byte(`{"query":"{ sources { nodes { id } } }"}`)
	if resp := postOTLP(routes, "POST", "/query", token, env.orgID, "", orgwide); resp.Result().StatusCode() != http.StatusForbidden {
		t.Fatalf("org-wide graphql as a ci account = %d, want 403 (body=%s)", resp.Result().StatusCode(), resp.Result().Body())
	}
	if resp := postOTLP(routes, "POST", "/api/v1/checks/runs/check-1/approve", token, env.orgID, "", []byte(`{}`)); resp.Result().StatusCode() != http.StatusForbidden {
		t.Fatalf("REST approve as a ci account = %d, want 403", resp.Result().StatusCode())
	}
	if resp := postOTLP(routes, "POST", "/v1/engines", token, env.orgID, "", []byte(`{}`)); resp.Result().StatusCode() != http.StatusForbidden {
		t.Fatalf("engine provisioning as a ci account = %d, want 403", resp.Result().StatusCode())
	}
}

// TestEngineTokenRouteMatrix proves the dge_ allowlist end to end: the org cache
// and OTLP ingest pass the identity gate, every other data route is refused.
func TestEngineTokenRouteMatrix(t *testing.T) {
	env := newMachineCredEnv(t)
	s := env.server
	collector := newCountingCollector(t)
	s.otelProxy = s.newHertzProxy(collector.URL, nil)
	routes := machineCredRoutes(s)
	token := env.seedEngineToken(t)

	for _, tc := range []struct{ method, path string }{
		{"POST", "/v1/engines"},
		{"POST", "/query"},
		{"POST", "/api/v1/checks/runs/check-1/approve"},
	} {
		resp := postOTLP(routes, tc.method, tc.path, token, "", "", []byte(`{"query":"{ user { id } }"}`))
		if got := resp.Result().StatusCode(); got != http.StatusForbidden {
			t.Fatalf("%s %s as an engine token = %d, want 403", tc.method, tc.path, got)
		}
	}
	if resp := postOTLP(routes, "POST", "/v1/traces", token, "", "", otlpTraceBody(t)); resp.Result().StatusCode() != http.StatusOK {
		t.Fatalf("engine OTLP ingest = %d, want 200 (body=%s)", resp.Result().StatusCode(), resp.Result().Body())
	}
	if got := collector.count(); got != 1 {
		t.Fatalf("collector proxied %d engine requests, want 1", got)
	}
}

// TestServiceAccountIdentitySurvivesReplicatedStore is a regression guard: the
// replicated user command must carry account_type, service_scope, service_repos
// and assigned_org_id. Dropping them silently turns a least-privilege service
// account into a human account with human rights.
func TestServiceAccountIdentitySurvivesReplicatedStore(t *testing.T) {
	env := newMachineCredEnv(t)
	for _, scope := range []domain.ServiceScope{domain.ServiceScopeCI, domain.ServiceScopeTelemetry} {
		repos := []string(nil)
		if scope == domain.ServiceScopeTelemetry {
			repos = []string{"acme/repo"}
		}
		token := env.seedServiceAccount(t, "svc-"+string(scope), string(scope), repos)
		id, err := env.auth.Resolve(context.Background(), token)
		if err != nil {
			t.Fatalf("resolve %s service account: %v", scope, err)
		}
		if id.Method != domain.AuthServiceAccountToken {
			t.Fatalf("%s account method = %q, want %q", scope, id.Method, domain.AuthServiceAccountToken)
		}
		if id.AccountType != string(domain.AccountTypeService) {
			t.Fatalf("%s account type = %q, want service", scope, id.AccountType)
		}
		if id.ServiceScope != string(scope) {
			t.Fatalf("%s account scope = %q", scope, id.ServiceScope)
		}
		if id.OrgID != env.orgID {
			t.Fatalf("%s account org = %q, want %q", scope, id.OrgID, env.orgID)
		}
		if len(id.ServiceRepos) != len(repos) {
			t.Fatalf("%s account repos = %v, want %v", scope, id.ServiceRepos, repos)
		}
	}
}

// memArtifactStore is a handler-test ArtifactStore with the production key
// layout ([prefix/]orgs/<org>/artifacts/<project>/<run>/<name>).
type memArtifactStore struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func newMemArtifactStore() *memArtifactStore { return &memArtifactStore{objects: map[string][]byte{}} }

func (m *memArtifactStore) Put(_ context.Context, orgID, projectID, runID, name string, data []byte) (string, error) {
	key := fmt.Sprintf("orgs/%s/artifacts/%s/%s/%s", orgID, projectID, runID, name)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[key] = data
	return key, nil
}

func (m *memArtifactStore) Get(_ context.Context, key string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.objects[key]
	if !ok {
		return nil, domain.ErrNotFound
	}
	return data, nil
}

func (m *memArtifactStore) List(_ context.Context, orgID, projectID, runID string) ([]string, error) {
	return nil, nil
}

func (m *memArtifactStore) DeleteRun(_ context.Context, orgID, projectID, runID string) error {
	return nil
}

// postArtifactJSON performs a JSON request with a bearer credential.
func postArtifactJSON(e *route.Engine, method, path, bearer string, body []byte) *ut.ResponseRecorder {
	return ut.PerformRequest(e, method, path, &ut.Body{Body: bytes.NewReader(body), Len: len(body)},
		ut.Header{Key: "Authorization", Value: "Bearer " + bearer},
		ut.Header{Key: "Content-Type", Value: "application/json"},
	)
}

// TestRunCredentialArtifactsOwnRunOnly proves the own-run artifact binding
// (SEC-003): a per-run credential — including a fork one — may only upload and
// download artifacts of the run it was minted for, never another run's.
func TestRunCredentialArtifactsOwnRunOnly(t *testing.T) {
	env := newMachineCredEnv(t)
	s := env.server
	s.artifacts = newMemArtifactStore()
	if _, err := s.artifacts.Put(context.Background(), env.orgID, "p1", "other-run", "leak.bin", []byte("secret")); err != nil {
		t.Fatal(err)
	}

	forkToken := env.seedRunCredential(t, "wf-fork-run-9", "acme/repo", service.RunKindWorkflow, true)
	routes := route.NewEngine(config.NewOptions(nil))
	routes.POST("/api/v1/artifacts", s.handleArtifactUpload)
	routes.GET("/api/v1/artifacts/download", s.handleArtifactDownload)

	// Uploading an artifact for another run of the same org is forbidden.
	foreign := fmt.Sprintf(`{"org":%q,"project_id":"p1","run_id":"other-run","name":"poison.bin","data":"aGk="}`, env.orgID)
	if resp := postArtifactJSON(routes, "POST", "/api/v1/artifacts", forkToken, []byte(foreign)); resp.Result().StatusCode() != http.StatusForbidden {
		t.Fatalf("cross-run artifact upload = %d, want 403 (body=%s)", resp.Result().StatusCode(), resp.Result().Body())
	}
	// Own-run upload is allowed.
	own := fmt.Sprintf(`{"org":%q,"project_id":"p1","run_id":"wf-fork-run-9","name":"ok.bin","data":"aGk="}`, env.orgID)
	if resp := postArtifactJSON(routes, "POST", "/api/v1/artifacts", forkToken, []byte(own)); resp.Result().StatusCode() != http.StatusCreated {
		t.Fatalf("own-run artifact upload = %d, want 201 (body=%s)", resp.Result().StatusCode(), resp.Result().Body())
	}

	// Downloading another run's artifact of the same org is forbidden.
	foreignKey := fmt.Sprintf("orgs/%s/artifacts/p1/other-run/leak.bin", env.orgID)
	ownKey := fmt.Sprintf("orgs/%s/artifacts/p1/wf-fork-run-9/ok.bin", env.orgID)
	for _, tc := range []struct {
		key  string
		want int
	}{
		{foreignKey, http.StatusForbidden},
		{ownKey, http.StatusOK},
		{"not-an-artifact-key", http.StatusForbidden},
	} {
		resp := postArtifactJSON(routes, "GET", "/api/v1/artifacts/download?key="+tc.key, forkToken, nil)
		if got := resp.Result().StatusCode(); got != tc.want {
			t.Fatalf("download %s = %d, want %d", tc.key, got, tc.want)
		}
	}

	// A human member of the org keeps its existing org-scoped access.
	human, err := env.users.Create(context.Background(), service.CreateUserParams{Username: "alice", Password: "password123", Role: domain.RoleUser})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.server.orgs.SetMember(context.Background(), env.orgID, human.ID, domain.OrgMember); err != nil {
		t.Fatal(err)
	}
	humanPlaintext, _, err := env.tokens.Generate(context.Background(), human.ID)
	if err != nil {
		t.Fatal(err)
	}
	if resp := postArtifactJSON(routes, "GET", "/api/v1/artifacts/download?key="+foreignKey, humanPlaintext, nil); resp.Result().StatusCode() != http.StatusOK {
		t.Fatalf("human org member download = %d, want 200", resp.Result().StatusCode())
	}
}

// TestTelemetryIngestRateLimitBudgetsOnlyTelemetry proves the per-account/repo
// ingest budget applies to telemetry service accounts (SEC-001 §4.5) and NOT to
// trusted engine credentials, whose existing body-size and memory bounds stay
// the only limits.
func TestTelemetryIngestRateLimitBudgetsOnlyTelemetry(t *testing.T) {
	env := newMachineCredEnv(t)
	s := env.server
	s.otelLimiter = service.NewIngestRateLimiter(2)

	collector := newCountingCollector(t)
	s.otelProxy = s.newHertzProxy(collector.URL, nil)
	routes := machineCredRoutes(s)

	token := env.seedServiceAccount(t, "telemetry-budget-bot", string(domain.ServiceScopeTelemetry), []string{"acme/allowed"})
	for i, want := range []int{http.StatusOK, http.StatusOK, http.StatusTooManyRequests} {
		resp := postOTLP(routes, "POST", "/v1/metrics", token, env.orgID, "acme/allowed", otlpTraceBody(t))
		if got := resp.Result().StatusCode(); got != want {
			t.Fatalf("telemetry metrics request %d = %d, want %d", i+1, got, want)
		}
	}

	// The engine token is not budgeted by the telemetry ingest limiter.
	engineToken := env.seedEngineToken(t)
	for i := 0; i < 5; i++ {
		resp := postOTLP(routes, "POST", "/v1/traces", engineToken, env.orgID, "acme/allowed", otlpTraceBody(t))
		if got := resp.Result().StatusCode(); got != http.StatusOK {
			t.Fatalf("engine traces request %d = %d, want 200 (body=%s)", i+1, got, resp.Result().Body())
		}
	}
}
