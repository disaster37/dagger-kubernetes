package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/common/config"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/cloudwego/hertz/pkg/route"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/sirupsen/logrus"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/observ"
	"github.com/disaster/dagger-kubernetes/internal/repository"
	"github.com/disaster/dagger-kubernetes/internal/service"
)

// newTestServer builds a Server with auth enabled plus an admin bearer for the
// pre-existing engine/fleet tests that authenticate explicitly.
func newTestServer(t *testing.T) (s *Server, addr string) {
	t.Helper()
	env := newTestEnv(t)
	return env.server, env.loginAsAdmin(t)
}

// newTestEngine creates a route.Engine and registers all handlers for testing.
func newTestEngine(s *Server) *route.Engine {
	e := route.NewEngine(config.NewOptions(nil))
	e.GET("/livez", s.handleLivez)
	e.GET("/healthz", s.handleHealthz)
	e.GET("/readyz", s.handleReadyz)
	e.POST("/v1/engines", s.handleEngines)
	e.GET("/api/v1/traces/live", s.handleTracesListLive)
	e.GET("/api/v1/traces/:traceID", s.handleTracesDetail)
	e.GET("/api/v1/traces/:traceID/logs", s.handleTracesLogs)
	e.GET("/api/v1/fleet", s.handleFleetInfo)
	e.GET("/api/v1/history", s.handleHistoryInfo)
	e.POST("/api/v1/history/purge", s.adminOnly(s.handleHistoryPurge))
	e.POST("/api/v1/history/purge-all", s.adminOnly(s.handleHistoryPurgeAll))
	e.GET("/api/v1/status", s.handlePlatformStatus)
	e.GET("/api/v1/cli/versions/latest", s.handleCLILatest)
	e.GET("/api/v1/cli/:version", s.handleCLIDownload)
	e.GET("/api/v1/cli/ci-wrapper/latest", s.handleCIWrapperDownload)
	e.NoRoute(s.handleNoRoute)
	return e
}

func TestHandleHealthz(t *testing.T) {
	s, _ := newTestServer(t)
	e := newTestEngine(s)

	resp := ut.PerformRequest(e, "GET", "/healthz", nil)
	if resp.Result().StatusCode() != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.Result().StatusCode())
	}

	var body map[string]domain.ServiceState
	if err := json.Unmarshal(resp.Result().Body(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body["state"] != domain.ServiceOK {
		t.Fatalf("state = %q, want ok", body["state"])
	}
}

func TestHandleReadyz(t *testing.T) {
	s, _ := newTestServer(t)
	e := newTestEngine(s)

	resp := ut.PerformRequest(e, "GET", "/readyz", nil)
	if resp.Result().StatusCode() != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.Result().StatusCode())
	}

	var body map[string]domain.ServiceState
	if err := json.Unmarshal(resp.Result().Body(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body["state"] != domain.ServiceOK {
		t.Fatalf("state = %q, want ok", body["state"])
	}
}

func TestHandleEnginesSuccess(t *testing.T) {
	s, bearer := newTestServer(t)
	e := newTestEngine(s)

	body := `{"image":"registry.dagger.io/engine:v0.21.4","trace_id":"test-001"}`
	resp := ut.PerformRequest(e, "POST", "/v1/engines", &ut.Body{
		Body: strings.NewReader(body),
		Len:  len(body),
	}, ut.Header{Key: "Content-Type", Value: "application/json"}, ut.Header{Key: "Authorization", Value: bearer})

	if resp.Result().StatusCode() != http.StatusCreated {
		t.Fatalf("expected 201, got %d", resp.Result().StatusCode())
	}

	var engResp EngineSpecResponse
	if err := json.Unmarshal(resp.Result().Body(), &engResp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if engResp.InstanceID == "" {
		t.Fatal("empty instance_id")
	}
	if engResp.Cert == nil || len(engResp.Cert.CertificateChain) == 0 {
		t.Fatal("empty cert in response")
	}
}

func TestHandleEnginesInvalidJSON(t *testing.T) {
	s, bearer := newTestServer(t)
	e := newTestEngine(s)

	body := `not-json`
	resp := ut.PerformRequest(e, "POST", "/v1/engines", &ut.Body{
		Body: strings.NewReader(body),
		Len:  len(body),
	}, ut.Header{Key: "Content-Type", Value: "application/json"}, ut.Header{Key: "Authorization", Value: bearer})

	if resp.Result().StatusCode() != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", resp.Result().StatusCode())
	}
}

func TestHandleEnginesBadVersion(t *testing.T) {
	s, bearer := newTestServer(t)
	e := newTestEngine(s)

	body := `{"image":"registry.dagger.io/engine:invalid","trace_id":"test-001"}`
	resp := ut.PerformRequest(e, "POST", "/v1/engines", &ut.Body{
		Body: strings.NewReader(body),
		Len:  len(body),
	}, ut.Header{Key: "Content-Type", Value: "application/json"}, ut.Header{Key: "Authorization", Value: bearer})

	if resp.Result().StatusCode() != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", resp.Result().StatusCode())
	}
}

func TestHandleMetricsProxyNoVictora(t *testing.T) {
	s, bearer := newTestServer(t)
	e := newTestEngine(s)
	e.GET("/api/v1/metrics", s.handleMetricsProxy)

	resp := ut.PerformRequest(e, "GET", "/api/v1/metrics", nil, ut.Header{Key: "Authorization", Value: bearer})
	if resp.Result().StatusCode() != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.Result().StatusCode())
	}

	var help map[string]interface{}
	if err := json.Unmarshal(resp.Result().Body(), &help); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if help["fleet"] == nil {
		t.Fatal("expected fleet endpoint in help response")
	}
}

func TestWriteError(t *testing.T) {
	e := route.NewEngine(config.NewOptions(nil))
	e.GET("/test-error", func(ctx context.Context, c *app.RequestContext) {
		writeError(c, http.StatusNotFound, "test error message")
	})

	resp := ut.PerformRequest(e, "GET", "/test-error", nil)
	if resp.Result().StatusCode() != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", resp.Result().StatusCode())
	}

	var errResp ErrorResponse
	if err := json.Unmarshal(resp.Result().Body(), &errResp); err != nil {
		t.Fatalf("decode error: %v", err)
	}
	if errResp.Message != "test error message" {
		t.Fatalf("message = %q", errResp.Message)
	}
}

func TestWriteJSON(t *testing.T) {
	e := route.NewEngine(config.NewOptions(nil))
	e.GET("/test-json", func(ctx context.Context, c *app.RequestContext) {
		writeJSON(c, map[string]string{"key": "value"})
	})

	resp := ut.PerformRequest(e, "GET", "/test-json", nil)
	if resp.Result().StatusCode() != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.Result().StatusCode())
	}

	var data map[string]string
	if err := json.Unmarshal(resp.Result().Body(), &data); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if data["key"] != "value" {
		t.Fatalf("key = %q", data["key"])
	}
}

func TestHandleEnginesBodyTooLarge(t *testing.T) {
	s, bearer := newTestServer(t)
	e := newTestEngine(s)

	largeBody := strings.Repeat("x", 2*1024*1024)
	body := fmt.Sprintf(`{"image":"%s","trace_id":"test-001"}`, largeBody)
	resp := ut.PerformRequest(e, "POST", "/v1/engines", &ut.Body{
		Body: strings.NewReader(body),
		Len:  len(body),
	}, ut.Header{Key: "Content-Type", Value: "application/json"}, ut.Header{Key: "Authorization", Value: bearer})

	if resp.Result().StatusCode() != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413, got %d", resp.Result().StatusCode())
	}
}

// TestHandleOTelBodyLimit verifies the OTLP ingest path uses the dedicated
// (configurable) body cap rather than the 4 MiB control-API cap.
func TestHandleOTelBodyLimit(t *testing.T) {
	s, bearer := newTestServer(t)

	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer collector.Close()
	s.otelProxy = s.newHertzProxy(collector.URL, nil, "collector")
	s.cfg.OTelMaxBodyBytes = 1024

	e := route.NewEngine(config.NewOptions(nil))
	e.POST("/v1/logs", s.handleOTel("logs"))

	over := bytes.Repeat([]byte("x"), 2048)
	resp := ut.PerformRequest(e, "POST", "/v1/logs", &ut.Body{
		Body: bytes.NewReader(over),
		Len:  len(over),
	}, ut.Header{Key: "Authorization", Value: bearer})
	if resp.Result().StatusCode() != http.StatusRequestEntityTooLarge {
		t.Fatalf("over limit: status %d, want 413", resp.Result().StatusCode())
	}

	under := bytes.Repeat([]byte("x"), 512)
	resp = ut.PerformRequest(e, "POST", "/v1/logs", &ut.Body{
		Body: bytes.NewReader(under),
		Len:  len(under),
	}, ut.Header{Key: "Authorization", Value: bearer})
	if resp.Result().StatusCode() != http.StatusOK {
		t.Fatalf("under limit: status %d, want 200", resp.Result().StatusCode())
	}
}

// TestClampLimit verifies the limit query-param helper.
func TestClampLimit(t *testing.T) {
	cases := []struct {
		in   string
		want int
	}{
		{"", 100},
		{"0", 100},
		{"-1", 100},
		{"abc", 100},
		{"50", 50},
		{"500", 500},
		{"1000", 500},
		{"100", 100},
	}
	for _, tc := range cases {
		if got := clampLimit(tc.in); got != tc.want {
			t.Errorf("clampLimit(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

// TestValidTraceID verifies the client-supplied trace ID bounds.
func TestValidTraceID(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"", true}, // optional field
		{"abc123", true},
		{"trace-rbac-1", true},
		{"DEADBEEF0123456789abcdef", true},
		{strings.Repeat("a", 128), true},
		{strings.Repeat("a", 129), false}, // too long
		{"bad space", false},
		{"bad/slash", false},
		{"bad\nline", false},
		{"-leading-dash", false},
	}
	for _, tc := range cases {
		if got := validTraceID(tc.in); got != tc.want {
			t.Errorf("validTraceID(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

// TestHandleEnginesInvalidTraceID verifies oversized/malformed trace IDs are
// rejected before persistence (CWE-770/CWE-20).
func TestHandleEnginesInvalidTraceID(t *testing.T) {
	s, bearer := newTestServer(t)
	e := newTestEngine(s)

	body := fmt.Sprintf(`{"image":"registry.dagger.io/engine:v0.21.4","trace_id":"%s"}`, strings.Repeat("a", 200))
	resp := ut.PerformRequest(e, "POST", "/v1/engines", &ut.Body{
		Body: strings.NewReader(body),
		Len:  len(body),
	}, ut.Header{Key: "Content-Type", Value: "application/json"}, ut.Header{Key: "Authorization", Value: bearer})

	if resp.Result().StatusCode() != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", resp.Result().StatusCode())
	}
}

// TestSecurityHeaders verifies the hardening response headers (CWE-1021,
// CWE-200) are set on every response.
func TestSecurityHeaders(t *testing.T) {
	s, _ := newTestServer(t)
	e := route.NewEngine(config.NewOptions(nil))
	e.Use(s.securityHeaders())
	e.GET("/healthz", s.handleHealthz)

	resp := ut.PerformRequest(e, "GET", "/healthz", nil)
	h := &resp.Result().Header
	for key, want := range map[string]string{
		"X-Content-Type-Options":  "nosniff",
		"X-Frame-Options":         "DENY",
		"Content-Security-Policy": "frame-ancestors 'none'",
		"Referrer-Policy":         "no-referrer",
	} {
		if got := string(h.Peek(key)); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
}

// Compile-time assertions that the test helpers wire the expected types.
var (
	_ *service.Manager    = (*service.Manager)(nil)
	_ *repository.LiveHub = (*repository.LiveHub)(nil)
	_ domain.SessionStore = (*service.Store)(nil)
	_ *observ.Metrics     = (*observ.Metrics)(nil)
)

func TestHandleFleetInfoEmpty(t *testing.T) {
	s, bearer := newTestServer(t)
	e := newTestEngine(s)

	resp := ut.PerformRequest(e, "GET", "/api/v1/fleet?org=all", nil, ut.Header{Key: "Authorization", Value: bearer})
	if resp.Result().StatusCode() != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.Result().StatusCode())
	}

	body := resp.Result().Body()
	if string(body) != "[]" {
		t.Fatalf("expected '[]', got %s", string(body))
	}
}

func TestHandleFleetInfoJSONShape(t *testing.T) {
	s, bearer := newTestServer(t)
	e := newTestEngine(s)

	// Seed a replica via the engines endpoint.
	body := `{"image":"registry.dagger.io/engine:v0.21.4","trace_id":"test-fleet"}`
	respEng := ut.PerformRequest(e, "POST", "/v1/engines", &ut.Body{
		Body: strings.NewReader(body),
		Len:  len(body),
	}, ut.Header{Key: "Content-Type", Value: "application/json"}, ut.Header{Key: "Authorization", Value: bearer})
	if respEng.Result().StatusCode() != http.StatusCreated {
		t.Fatalf("expected 201 from engines endpoint, got %d", respEng.Result().StatusCode())
	}

	resp := ut.PerformRequest(e, "GET", "/api/v1/fleet?org=all", nil, ut.Header{Key: "Authorization", Value: bearer})
	if resp.Result().StatusCode() != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.Result().StatusCode())
	}

	var decoded []map[string]any
	if err := json.Unmarshal(resp.Result().Body(), &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(decoded) != 1 {
		t.Fatalf("expected 1 fleet entry, got %d", len(decoded))
	}

	info := decoded[0]
	for _, key := range []string{"version", "stsName", "replicas", "readyReplicas", "ordinals"} {
		if _, ok := info[key]; !ok {
			t.Errorf("missing camelCase key %q in response", key)
		}
	}
	for _, key := range []string{"Version", "STSName", "Replicas", "ReadyReplicas", "Ordinals"} {
		if _, ok := info[key]; ok {
			t.Errorf("PascalCase key %q must not appear in response", key)
		}
	}

	ordinals, ok := info["ordinals"].([]any)
	if !ok || len(ordinals) == 0 {
		t.Fatal("expected non-empty ordinals array")
	}
	replica := ordinals[0].(map[string]any)
	for _, key := range []string{"name", "ordinal", "podIP", "ready", "startedAt", "pinnedSessions"} {
		if _, ok := replica[key]; !ok {
			t.Errorf("missing replica camelCase key %q", key)
		}
	}
}

// faultyProvider wraps StubProvider and fails AllVersions to simulate k8s errors.
type faultyProvider struct {
	*repository.StubProvider
}

func (p *faultyProvider) AllVersions() ([]string, error) {
	return nil, fmt.Errorf("simulated k8s failure")
}

// AllScopes also fails: it depends on the same k8s listing as AllVersions.
func (p *faultyProvider) AllScopes() ([]domain.FleetScope, error) {
	return nil, fmt.Errorf("simulated k8s failure")
}

// provisionTestProvider scripts engine provisioning for handler tests.
type provisionTestProvider struct {
	*repository.StubProvider
	replicas []domain.Replica
	waitFn   func(ctx context.Context, version, podName string) error
	ip       string
	waitPod  string
	scaleUps int
}

func (p *provisionTestProvider) GetReplicas(version string) ([]domain.Replica, error) {
	return append([]domain.Replica(nil), p.replicas...), nil
}

func (p *provisionTestProvider) ScaleUp(version string, target int) error {
	p.scaleUps++
	return nil
}

func (p *provisionTestProvider) WaitForReady(ctx context.Context, version, podName string) error {
	p.waitPod = podName
	if p.waitFn != nil {
		return p.waitFn(ctx, version, podName)
	}
	return nil
}

func (p *provisionTestProvider) GetReadyReplicaIP(version, podName string) (string, error) {
	if p.ip != "" {
		return p.ip, nil
	}
	return "10.0.0.50", nil
}

var _ domain.FleetProvider = (*provisionTestProvider)(nil)

// installProvisionProvider wires provider into the env's fleet manager.
func installProvisionProvider(env *testEnv, provider domain.FleetProvider) {
	m := service.NewManager(provider, env.sessions, service.ManagerConfig{
		MaxReplicasPerVersion: 3,
		MaxSessionsPerReplica: 8,
	}, env.server.logger, env.server.metrics)
	env.server.fleetManager = m
}

func postEngine(t *testing.T, e *route.Engine, bearer, traceID string) *ut.ResponseRecorder {
	t.Helper()
	body := fmt.Sprintf(`{"image":"registry.dagger.io/engine:v0.21.4","trace_id":"%s"}`, traceID)
	return ut.PerformRequest(e, "POST", "/v1/engines", &ut.Body{
		Body: strings.NewReader(body),
		Len:  len(body),
	}, ut.Header{Key: "Content-Type", Value: "application/json"}, ut.Header{Key: "Authorization", Value: bearer})
}

func TestHandleEnginesSlowProvisionSucceeds(t *testing.T) {
	env := newTestEnv(t)
	env.server.cfg.ForwardRetry.PerAttemptTimeout = 100 * time.Millisecond
	provider := &provisionTestProvider{
		StubProvider: repository.NewStubProvider(),
		waitFn: func(ctx context.Context, _, _ string) error {
			select {
			case <-time.After(3 * time.Second):
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	}
	installProvisionProvider(env, provider)
	e := newTestEngine(env.server)
	bearer := env.loginAsAdmin(t)

	resp := postEngine(t, e, bearer, "test-slow")
	if got := resp.Result().StatusCode(); got != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body %s)", got, resp.Result().Body())
	}
	if provider.waitPod == "" {
		t.Fatal("WaitForReady was not called")
	}
	found := false
	for _, lease := range env.sessions.List() {
		if lease.TraceID == "test-slow" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("provisioned lease was not registered in the session store")
	}
}

func TestHandleEnginesProvisionContextDetachedFromClient(t *testing.T) {
	env := newTestEnv(t)
	waitCtxCh := make(chan context.Context, 1)
	release := make(chan struct{})
	provider := &provisionTestProvider{
		StubProvider: repository.NewStubProvider(),
		waitFn: func(ctx context.Context, _, _ string) error {
			waitCtxCh <- ctx
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-release:
				return nil
			}
		},
	}
	installProvisionProvider(env, provider)
	bearer := env.loginAsAdmin(t)
	body := `{"image":"registry.dagger.io/engine:v0.21.4","trace_id":"test-detach"}`
	c := ut.CreateUtRequestContext("POST", "/v1/engines", &ut.Body{
		Body: strings.NewReader(body),
		Len:  len(body),
	}, ut.Header{Key: "Content-Type", Value: "application/json"}, ut.Header{Key: "Authorization", Value: bearer})

	reqCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		env.server.handleEngines(reqCtx, c)
	}()

	var waitCtx context.Context
	select {
	case waitCtx = <-waitCtxCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for WaitForReady")
	}
	cancel()
	if waitCtx.Err() != nil {
		t.Fatalf("WaitForReady context was canceled with the client request: %v", waitCtx.Err())
	}
	if reqCtx.Err() == nil {
		t.Fatal("request context should be canceled")
	}
	close(release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("handleEngines did not finish after releasing WaitForReady")
	}
	if got := c.Response.StatusCode(); got != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body %s)", got, c.Response.Body())
	}
}

func TestHandleEnginesProvisionTimeout(t *testing.T) {
	env := newTestEnv(t)
	env.server.cfg.EngineWaitReadyTimeout = 200 * time.Millisecond
	provider := &provisionTestProvider{
		StubProvider: repository.NewStubProvider(),
		waitFn: func(ctx context.Context, _, _ string) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(200 * time.Millisecond):
				return fmt.Errorf("%w: pod did not become ready", domain.ErrEngineProvisionTimeout)
			}
		},
	}
	installProvisionProvider(env, provider)
	e := newTestEngine(env.server)
	bearer := env.loginAsAdmin(t)

	resp := postEngine(t, e, bearer, "test-timeout")
	if got := resp.Result().StatusCode(); got != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want 504 (body %s)", got, resp.Result().Body())
	}
	if got := string(resp.Result().Header.Peek("Retry-After")); got != "1" {
		t.Fatalf("Retry-After = %q, want 1", got)
	}
	var body ErrorResponse
	if err := json.Unmarshal(resp.Result().Body(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Message != "engine provisioning timed out; retry to attach to the starting engine" {
		t.Fatalf("message = %q", body.Message)
	}
	if got := testutil.ToFloat64(env.server.metrics.EngineAcquireTotal.WithLabelValues(env.orgID, "v0.21.4", "timeout")); got != 1 {
		t.Fatalf("EngineAcquireTotal{timeout} = %v, want 1", got)
	}
}

func TestHandleEnginesImagePullFailure(t *testing.T) {
	env := newTestEnv(t)
	provider := &provisionTestProvider{
		StubProvider: repository.NewStubProvider(),
		waitFn: func(ctx context.Context, _, _ string) error {
			return fmt.Errorf("wait for ready: %w", &domain.EngineImagePullError{
				Reason: "ImagePullBackOff",
				Detail: `Back-off pulling image "10.0.0.5:5000/internal/engine:v0.21.4": registry auth failed`,
			})
		},
	}
	installProvisionProvider(env, provider)
	e := newTestEngine(env.server)
	bearer := env.loginAsAdmin(t)

	resp := postEngine(t, e, bearer, "test-pull")
	if got := resp.Result().StatusCode(); got != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (body %s)", got, resp.Result().Body())
	}
	var body ErrorResponse
	if err := json.Unmarshal(resp.Result().Body(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !strings.Contains(body.Message, "engine image pull failed") || !strings.Contains(body.Message, "ImagePullBackOff") {
		t.Fatalf("message = %q, want image-pull reason", body.Message)
	}
	// The raw k8s waiting message can embed internal registry addresses and
	// auth errors: it must stay server-side (CWE-209).
	for _, leak := range []string{"10.0.0.5", "internal/engine", "registry auth failed"} {
		if strings.Contains(body.Message, leak) {
			t.Fatalf("message = %q leaks %q", body.Message, leak)
		}
	}
	if got := testutil.ToFloat64(env.server.metrics.EngineAcquireTotal.WithLabelValues(env.orgID, "v0.21.4", "image_pull")); got != 1 {
		t.Fatalf("EngineAcquireTotal{image_pull} = %v, want 1", got)
	}
}

func TestHandleEnginesCapacityStill429(t *testing.T) {
	tests := []struct {
		name     string
		setup    func(*testEnv) *provisionTestProvider
		wantCode int
	}{
		{
			name: "engine capacity sentinel",
			setup: func(env *testEnv) *provisionTestProvider {
				provider := &provisionTestProvider{
					StubProvider: repository.NewStubProvider(),
					replicas:     []domain.Replica{{Name: "dagger-engine-v0-21-4-0", Ordinal: 0, Ready: true}},
				}
				// MaxSessionsPerReplica=0 leaves the ready replica unselectable
				// so currentCount(1) >= MaxReplicasPerVersion(1) is hit.
				m := service.NewManager(provider, env.sessions, service.ManagerConfig{
					MaxReplicasPerVersion: 1,
					MaxSessionsPerReplica: 1,
				}, env.server.logger, env.server.metrics)
				// Force capacity by treating the replica as full.
				env.sessions.Register(env.orgID, "fp-full", "v0.21.4", "dagger-engine-v0-21-4-0", "inst-full", "trace-full", "")
				env.server.fleetManager = m
				return provider
			},
			wantCode: http.StatusTooManyRequests,
		},
		{
			name: "org quota sentinel",
			setup: func(env *testEnv) *provisionTestProvider {
				provider := &provisionTestProvider{StubProvider: repository.NewStubProvider()}
				m := service.NewManager(provider, env.sessions, service.ManagerConfig{
					MaxReplicasPerVersion: 3,
					MaxSessionsPerReplica: 8,
				}, env.server.logger, env.server.metrics).WithEngineQuota(func(context.Context, string) (int64, error) {
					return 0, fmt.Errorf("%w: synthetic org engine limit", domain.ErrOrgQuotaExceeded)
				})
				env.server.fleetManager = m
				return provider
			},
			wantCode: http.StatusTooManyRequests,
		},
		{
			name: "unexpected failure is 500",
			setup: func(env *testEnv) *provisionTestProvider {
				provider := &provisionTestProvider{
					StubProvider: repository.NewStubProvider(),
					waitFn: func(context.Context, string, string) error {
						return errors.New("synthetic provisioning failure")
					},
				}
				installProvisionProvider(env, provider)
				return provider
			},
			wantCode: http.StatusInternalServerError,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t)
			tc.setup(env)
			e := newTestEngine(env.server)
			bearer := env.loginAsAdmin(t)

			resp := postEngine(t, e, bearer, "test-capacity")
			if got := resp.Result().StatusCode(); got != tc.wantCode {
				t.Fatalf("status = %d, want %d (body %s)", got, tc.wantCode, resp.Result().Body())
			}
			var body ErrorResponse
			if err := json.Unmarshal(resp.Result().Body(), &body); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if tc.wantCode == http.StatusTooManyRequests && body.Message != "no engine capacity" {
				t.Fatalf("message = %q, want no engine capacity", body.Message)
			}
			if tc.wantCode == http.StatusInternalServerError && body.Message != "engine provisioning failed" {
				t.Fatalf("message = %q, want engine provisioning failed", body.Message)
			}
			outcome := "capacity"
			if tc.wantCode == http.StatusInternalServerError {
				outcome = "error"
			}
			if got := testutil.ToFloat64(env.server.metrics.EngineAcquireTotal.WithLabelValues(env.orgID, "v0.21.4", outcome)); got != 1 {
				t.Fatalf("EngineAcquireTotal{%s} = %v, want 1", outcome, got)
			}
		})
	}
}

func TestHandleFleetInfoError(t *testing.T) {
	env := newTestEnv(t)

	buf := &bytes.Buffer{}
	logger := logrus.New()
	logger.SetOutput(buf)
	logger.SetFormatter(&logrus.JSONFormatter{})
	env.server.logger = logger

	env.server.fleetManager = service.NewManager(&faultyProvider{StubProvider: repository.NewStubProvider()}, env.sessions, service.ManagerConfig{
		MaxReplicasPerVersion: 3,
		MaxSessionsPerReplica: 8,
		ReplicaIdleTTL:        5 * time.Minute,
	}, logger, observ.NewMetrics(nil))

	e := newTestEngine(env.server)
	bearer := env.loginAsAdmin(t)

	resp := ut.PerformRequest(e, "GET", "/api/v1/fleet?org=all", nil, ut.Header{Key: "Authorization", Value: bearer})
	if resp.Result().StatusCode() != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d", resp.Result().StatusCode())
	}

	logOutput := buf.String()
	if !strings.Contains(logOutput, "fleet info unavailable") {
		t.Errorf("expected log message 'fleet info unavailable', got: %s", logOutput)
	}
}

// TestHandleNoRoute verifies SEC-014 (CWE-204): unmatched API paths return
// 404 JSON rather than the SPA shell, while SPA routes keep serving HTML for
// client-side routing.
func TestHandleNoRoute(t *testing.T) {
	s, _ := newTestServer(t)
	e := newTestEngine(s)

	tests := []struct {
		name       string
		path       string
		wantStatus int
		wantJSON   bool
	}{
		{name: "unmatched api path is 404 JSON", path: "/api/v1/nonexistent", wantStatus: http.StatusNotFound, wantJSON: true},
		{name: "unmatched v1 path is 404 JSON", path: "/v1/nonexistent", wantStatus: http.StatusNotFound, wantJSON: true},
		{name: "SPA route serves the shell", path: "/dashboard", wantStatus: http.StatusOK, wantJSON: false},
		{name: "root serves the shell", path: "/", wantStatus: http.StatusOK, wantJSON: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := ut.PerformRequest(e, "GET", tt.path, nil)
			if got := resp.Result().StatusCode(); got != tt.wantStatus {
				t.Fatalf("status = %d, want %d", got, tt.wantStatus)
			}
			contentType := string(resp.Result().Header.Peek("Content-Type"))
			if tt.wantJSON {
				if !strings.Contains(contentType, "application/json") {
					t.Fatalf("Content-Type = %q, want application/json", contentType)
				}
				var body ErrorResponse
				if err := json.Unmarshal(resp.Result().Body(), &body); err != nil {
					t.Fatalf("decode: %v", err)
				}
				if body.Message != "not found" {
					t.Fatalf("message = %q, want %q", body.Message, "not found")
				}
				return
			}
			if !strings.Contains(contentType, "text/html") {
				t.Fatalf("Content-Type = %q, want text/html", contentType)
			}
			if !strings.Contains(string(resp.Result().Body()), "<html") {
				t.Fatalf("body does not look like the SPA shell: %.80q", string(resp.Result().Body()))
			}
		})
	}
}

// TestEnrichFleetOrgsDisplayName proves cross-org fleet entries carry the org
// slug and display name (the UI shows the display name, not org-<hex>).
func TestEnrichFleetOrgsDisplayName(t *testing.T) {
	env := newTestEnv(t)
	org, err := env.server.orgs.Get(context.Background(), env.orgID)
	if err != nil {
		t.Fatal(err)
	}
	infos := env.server.enrichFleetOrgs(context.Background(), []domain.FleetInfo{
		{Version: "v0.21.4", Org: env.orgID},
		{Version: "v0.21.4", Org: "org-missing"},
	})
	if infos[0].OrgSlug != org.Name || infos[0].OrgDisplayName != org.DisplayName || org.DisplayName == "" {
		t.Fatalf("resolved fleet info = %+v, want slug %q display %q", infos[0], org.Name, org.DisplayName)
	}
	if infos[1].OrgSlug != "" || infos[1].OrgDisplayName != "" {
		t.Fatalf("unknown org must stay unresolved: %+v", infos[1])
	}
}
