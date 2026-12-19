package handler

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/common/ut"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

func TestHandlePlatformStatusAuthGating(t *testing.T) {
	env := newTestEnv(t)
	e := newTestEngine(env.server)

	resp := ut.PerformRequest(e, "GET", "/api/v1/status", nil)
	if resp.Result().StatusCode() != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", resp.Result().StatusCode())
	}

	auth := env.loginAsAdmin(t)
	resp = ut.PerformRequest(e, "GET", "/api/v1/status", nil, ut.Header{Key: "Authorization", Value: auth})
	if resp.Result().StatusCode() != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.Result().StatusCode())
	}
}

func TestHandlePlatformStatusShape(t *testing.T) {
	env := newTestEnv(t)
	env.server.status = &stubStatusProvider{status: &domain.PlatformStatus{
		State: domain.ServiceOK,
		Services: []domain.ServiceStatus{
			{Name: "supervisor", Category: "control", State: domain.ServiceOK, Configured: true},
		},
	}}
	e := newTestEngine(env.server)

	auth := env.loginAsAdmin(t)
	resp := ut.PerformRequest(e, "GET", "/api/v1/status", nil, ut.Header{Key: "Authorization", Value: auth})
	if resp.Result().StatusCode() != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.Result().StatusCode())
	}

	var status domain.PlatformStatus
	if err := json.Unmarshal(resp.Result().Body(), &status); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if status.State != domain.ServiceOK {
		t.Fatalf("state = %q", status.State)
	}
	if len(status.Services) != 1 || status.Services[0].Name != "supervisor" {
		t.Fatalf("services = %+v", status.Services)
	}
}

func TestHandleHealthzDegraded(t *testing.T) {
	env := newTestEnv(t)
	env.server.status = &stubStatusProvider{status: &domain.PlatformStatus{
		State:    domain.ServiceDown,
		Services: []domain.ServiceStatus{},
	}}
	e := newTestEngine(env.server)

	resp := ut.PerformRequest(e, "GET", "/healthz", nil)
	if resp.Result().StatusCode() != http.StatusOK {
		t.Fatalf("expected 200 (liveness never 5xx), got %d", resp.Result().StatusCode())
	}
	var body map[string]domain.ServiceState
	if err := json.Unmarshal(resp.Result().Body(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body["state"] != domain.ServiceDegraded {
		t.Fatalf("state = %q, want degraded", body["state"])
	}
}

func TestHandleReadyzCacheDownStillReady(t *testing.T) {
	env := newTestEnv(t)
	env.server.status = &stubStatusProvider{status: &domain.PlatformStatus{
		State: domain.ServiceDown,
		Services: []domain.ServiceStatus{
			{Name: "supervisor", Category: "control", State: domain.ServiceOK, Configured: true},
			{Name: "cache", Category: "cache", State: domain.ServiceDown, Configured: true},
		},
	}}
	e := newTestEngine(env.server)

	resp := ut.PerformRequest(e, "GET", "/readyz", nil)
	if resp.Result().StatusCode() != http.StatusOK {
		t.Fatalf("expected 200 (down cache must not gate readiness), got %d", resp.Result().StatusCode())
	}
	var body map[string]domain.ServiceState
	if err := json.Unmarshal(resp.Result().Body(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body["state"] != domain.ServiceOK {
		t.Fatalf("state = %q, want ok", body["state"])
	}
}

func TestHandleReadyzSupervisorDown(t *testing.T) {
	env := newTestEnv(t)
	env.server.status = &stubStatusProvider{status: &domain.PlatformStatus{
		State: domain.ServiceDown,
		Services: []domain.ServiceStatus{
			{Name: "supervisor", Category: "control", State: domain.ServiceDown, Configured: true},
		},
	}}
	e := newTestEngine(env.server)

	resp := ut.PerformRequest(e, "GET", "/readyz", nil)
	if resp.Result().StatusCode() != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d", resp.Result().StatusCode())
	}
	var body map[string]any
	if err := json.Unmarshal(resp.Result().Body(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body["state"] != "down" {
		t.Fatalf("state = %v, want down", body["state"])
	}
}

func TestHandleReadyzRaftCleanStateBypassesCache(t *testing.T) {
	env := newTestEnv(t)
	info := &fakeCleanLeaderInfo{}
	env.server.leaderInfo = info
	env.server.status = &stubStatusProvider{status: &domain.PlatformStatus{
		State: domain.ServiceOK,
		Services: []domain.ServiceStatus{
			{Name: "supervisor", Category: "control", State: domain.ServiceOK, Configured: true},
		},
	}}
	e := newTestEngine(env.server)

	resp := ut.PerformRequest(e, "GET", "/readyz", nil)
	if resp.Result().StatusCode() != http.StatusServiceUnavailable {
		t.Fatalf("unclean Raft status = %d, want 503 despite cached OK", resp.Result().StatusCode())
	}
	info.clean.Store(true)
	resp = ut.PerformRequest(e, "GET", "/readyz", nil)
	if resp.Result().StatusCode() != http.StatusOK {
		t.Fatalf("clean Raft status = %d, want 200", resp.Result().StatusCode())
	}
}

func TestReadinessState(t *testing.T) {
	tests := []struct {
		name     string
		services []domain.ServiceStatus
		want     domain.ServiceState
	}{
		{
			name: "supervisor ok with down cache",
			services: []domain.ServiceStatus{
				{Name: "supervisor", State: domain.ServiceOK, Configured: true},
				{Name: "cache", State: domain.ServiceDown, Configured: true},
			},
			want: domain.ServiceOK,
		},
		{
			name: "supervisor ok with down telemetry",
			services: []domain.ServiceStatus{
				{Name: "supervisor", State: domain.ServiceOK, Configured: true},
				{Name: "victoria", State: domain.ServiceDown, Configured: true},
			},
			want: domain.ServiceOK,
		},
		{
			name:     "supervisor down",
			services: []domain.ServiceStatus{{Name: "supervisor", State: domain.ServiceDown, Configured: true}},
			want:     domain.ServiceDown,
		},
		{
			name:     "no supervisor row",
			services: []domain.ServiceStatus{{Name: "cache", State: domain.ServiceDown, Configured: true}},
			want:     domain.ServiceOK,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := readinessState(&domain.PlatformStatus{Services: tc.services}); got != tc.want {
				t.Errorf("readinessState() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestHealthzState(t *testing.T) {
	tests := []struct {
		in   domain.ServiceState
		want domain.ServiceState
	}{
		{domain.ServiceOK, domain.ServiceOK},
		{domain.ServiceDegraded, domain.ServiceDegraded},
		{domain.ServiceDown, domain.ServiceDegraded},
		{domain.ServiceUnknown, domain.ServiceOK},
	}
	for _, tc := range tests {
		if got := healthzState(tc.in); got != tc.want {
			t.Errorf("healthzState(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestHandleLivezAlwaysOK(t *testing.T) {
	tests := []struct {
		name   string
		status *stubStatusProvider
	}{
		{
			name: "no status provider",
		},
		{
			name: "supervisor down",
			status: &stubStatusProvider{status: &domain.PlatformStatus{
				State: domain.ServiceDown,
				Services: []domain.ServiceStatus{
					{Name: "supervisor", Category: "control", State: domain.ServiceDown, Configured: true},
				},
			}},
		},
		{
			name: "every backend down",
			status: &stubStatusProvider{status: &domain.PlatformStatus{
				State: domain.ServiceDown,
				Services: []domain.ServiceStatus{
					{Name: "cache", Category: "cache", State: domain.ServiceDown, Configured: true},
					{Name: "collector", Category: "telemetry", State: domain.ServiceDown, Configured: true},
				},
			}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t)
			if tc.status != nil {
				env.server.status = tc.status
			}
			e := newTestEngine(env.server)

			// Liveness must never depend on membership, keyring, or drain
			// state: a draining or removed pod is restarted only if the
			// process itself is wedged.
			resp := ut.PerformRequest(e, "GET", "/livez", nil)
			if resp.Result().StatusCode() != http.StatusOK {
				t.Fatalf("expected 200 (liveness is never membership-gated), got %d", resp.Result().StatusCode())
			}
			var body map[string]string
			if err := json.Unmarshal(resp.Result().Body(), &body); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if body["status"] != "ok" {
				t.Fatalf("status = %q, want ok", body["status"])
			}
		})
	}
}

func TestHandleLivezProgressWatchdog(t *testing.T) {
	fresh := time.Now()
	stale := time.Now().Add(-10 * time.Minute)

	tests := []struct {
		name      string
		progress  func() time.Time
		threshold time.Duration
		wantCode  int
		wantBody  string
	}{
		{
			name:      "fresh progress is live",
			progress:  func() time.Time { return fresh },
			threshold: 5 * time.Minute,
			wantCode:  http.StatusOK,
			wantBody:  "ok",
		},
		{
			name:      "stale progress beyond the threshold is wedged",
			progress:  func() time.Time { return stale },
			threshold: 5 * time.Minute,
			wantCode:  http.StatusServiceUnavailable,
			wantBody:  "wedged",
		},
		{
			name:      "zero threshold disables the staleness check",
			progress:  func() time.Time { return stale },
			threshold: 0,
			wantCode:  http.StatusOK,
			wantBody:  "ok",
		},
		{
			name:      "nil provider is live",
			threshold: 5 * time.Minute,
			wantCode:  http.StatusOK,
			wantBody:  "ok",
		},
		{
			name:      "no successful probe yet is wedged",
			progress:  func() time.Time { return time.Time{} },
			threshold: 5 * time.Minute,
			wantCode:  http.StatusServiceUnavailable,
			wantBody:  "wedged",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t)
			env.server.cfg.ProgressOK = tc.progress
			env.server.cfg.LivezWatchdogThreshold = tc.threshold
			e := newTestEngine(env.server)

			resp := ut.PerformRequest(e, "GET", "/livez", nil)
			if resp.Result().StatusCode() != tc.wantCode {
				t.Fatalf("status = %d, want %d", resp.Result().StatusCode(), tc.wantCode)
			}
			var body map[string]string
			if err := json.Unmarshal(resp.Result().Body(), &body); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if body["status"] != tc.wantBody {
				t.Fatalf("status = %q, want %q", body["status"], tc.wantBody)
			}
		})
	}
}
