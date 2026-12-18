package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/common/config"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/cloudwego/hertz/pkg/route"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/service"
)

// newAuthEngine builds a route engine with the admin + auth routes registered
// (mirroring configure(), including the adminOnly gate on admin routes).
func newAuthEngine(s *Server) *route.Engine {
	e := route.NewEngine(config.NewOptions(nil))
	e.Use(s.corsMiddleware())
	e.POST("/api/v1/auth/login", s.handleLogin)
	e.POST("/api/v1/auth/refresh", s.handleRefresh)
	e.POST("/api/v1/auth/logout", s.handleLogout)
	e.GET("/api/v1/auth/providers", s.handleProviders)
	e.GET("/api/v1/auth/me", s.handleMe)
	e.PUT("/api/v1/auth/password", s.handleChangePassword)
	e.GET("/api/v1/auth/oauth/github/login", s.handleOAuthLogin)
	e.GET("/api/v1/auth/oauth/github/callback", s.handleOAuthCallback)
	e.GET("/api/v1/auth/oauth/oidc/login", s.handleOAuthOIDCLogin)
	e.GET("/api/v1/auth/oauth/oidc/callback", s.handleOAuthOIDCCallback)
	e.GET("/api/v1/users", s.adminOnly(s.handleUsersList))
	e.POST("/api/v1/users", s.adminOnly(s.handleUserCreate))
	e.GET("/api/v1/users/:id", s.adminOnly(s.handleUserGet))
	e.PUT("/api/v1/users/:id", s.adminOnly(s.handleUserUpdate))
	e.DELETE("/api/v1/users/:id", s.adminOnly(s.handleUserDelete))
	e.POST("/api/v1/users/:id/state", s.adminOnly(s.handleUserState))
	e.PUT("/api/v1/users/:id/password", s.adminOnly(s.handleUserResetPassword))
	e.PUT("/api/v1/users/:id/groups", s.adminOnly(s.handleUserGroups))
	e.GET("/api/v1/users/:id/token", s.adminOnly(s.handleUserTokenMeta))
	e.DELETE("/api/v1/users/:id/token", s.adminOnly(s.handleUserTokenRevoke))
	// Org-scoped group/project CRUD, mirroring production. The legacy unscoped
	// /api/v1/groups and /api/v1/projects routes are gone (see
	// TestUnscopedGroupProjectRoutesNotFound); tests select the bootstrap org
	// through the :org path segment.
	e.GET("/api/v1/orgs/:org/groups", s.handleGroupsList)
	e.POST("/api/v1/orgs/:org/groups", s.handleGroupCreate)
	e.GET("/api/v1/orgs/:org/groups/:id", s.handleGroupGet)
	e.PUT("/api/v1/orgs/:org/groups/:id", s.handleGroupUpdate)
	e.DELETE("/api/v1/orgs/:org/groups/:id", s.handleGroupDelete)
	e.GET("/api/v1/orgs/:org/groups/:id/members", s.handleGroupMembers)
	e.PUT("/api/v1/orgs/:org/groups/:id/members", s.handleGroupSetMembers)
	e.GET("/api/v1/orgs/:org/projects", s.handleProjectsList)
	e.POST("/api/v1/orgs/:org/projects", s.handleProjectCreate)
	e.PUT("/api/v1/orgs/:org/projects/:id", s.handleProjectUpdate)
	e.DELETE("/api/v1/orgs/:org/projects/:id", s.handleProjectDelete)
	e.GET("/api/v1/tokens/me", s.handleMyTokenMeta)
	e.POST("/api/v1/tokens/me", s.handleMyTokenCreate)
	e.PUT("/api/v1/tokens/me/regenerate", s.handleMyTokenRegenerate)
	e.DELETE("/api/v1/tokens/me", s.handleMyTokenRevoke)
	e.GET("/api/v1/connect/env", s.handleConnectEnv)
	e.GET("/api/v1/github/connection", s.handleGitHubConnectionGet)
	e.DELETE("/api/v1/github/connection", s.handleGitHubConnectionDelete)
	e.POST("/api/v1/github/oauth/complete", s.handleGitHubOAuthComplete)
	e.POST("/api/v1/github/pat", s.handleGitHubPAT)
	e.POST("/api/v1/github/device/code", s.handleGitHubDeviceCode)
	e.POST("/api/v1/github/device/poll", s.handleGitHubDevicePoll)
	e.GET("/api/v1/github/owners", s.handleGitHubOwners)
	e.GET("/api/v1/github/defaults", s.handleGitHubDefaults)
	e.GET("/api/v1/orgs/:org/github/webhook", s.handleGitHubOrgWebhookGet)
	e.POST("/api/v1/orgs/:org/github/webhook", s.handleGitHubOrgWebhookGenerate)
	e.POST("/v1/webhooks/:provider/:sourceID", s.handleForgeWebhook)
	e.POST("/v1/webhooks/github/org/:org", s.handleOrgWebhook)
	e.POST("/api/v1/orgs/:org/github/oauth/start", s.handleGitHubOrgOAuthStart)
	e.GET("/api/v1/orgs/:org/github/accounts", s.handleGitHubOrgAccountsList)
	e.POST("/api/v1/orgs/:org/github/accounts", s.handleGitHubOrgAccountCreate)
	e.DELETE("/api/v1/orgs/:org/github/accounts/:accountID", s.handleGitHubOrgAccountDelete)
	e.GET("/api/v1/orgs/:org/github/repositories", s.handleGitHubOrgRepositories)
	e.POST("/api/v1/orgs/:org/github/sources", s.handleGitHubOrgSources)
	e.PUT("/api/v1/orgs/:org/github/repos/:owner/:repo/settings", s.handleGitHubOrgRepoSettingsPut)
	e.DELETE("/api/v1/orgs/:org/github/repos/:owner/:repo/claim", s.handleGitHubOrgRepoClaimDelete)
	e.GET("/api/v1/traces", s.handleTracesList)
	e.GET("/api/v1/traces/:traceID", s.handleTracesDetail)
	e.GET("/api/v1/traces/:traceID/url", s.handleTracesURL)
	e.GET("/api/v1/traces/:traceID/logs", s.handleTracesLogs)
	e.POST("/v1/engines", s.handleEngines)
	return e
}

func TestMiddlewareRequireAdminRejectsUser(t *testing.T) {
	env := newTestEnv(t)
	e := newAuthEngine(env.server)

	bearer, _ := env.createUserAndToken(t)
	resp := ut.PerformRequest(e, "GET", "/api/v1/users", nil, ut.Header{Key: "Authorization", Value: bearer})
	if resp.Result().StatusCode() != http.StatusForbidden {
		t.Fatalf("user hitting admin route: %d, want 403", resp.Result().StatusCode())
	}
}

func TestMiddlewareRequireAdminRejectsAnonymous(t *testing.T) {
	env := newTestEnv(t)
	e := newAuthEngine(env.server)

	resp := ut.PerformRequest(e, "GET", "/api/v1/users", nil)
	if resp.Result().StatusCode() != http.StatusUnauthorized {
		t.Fatalf("anonymous hitting admin route: %d, want 401", resp.Result().StatusCode())
	}
}

func TestMiddlewareRequireAdminAllowsAdmin(t *testing.T) {
	env := newTestEnv(t)
	e := newAuthEngine(env.server)

	bearer := env.loginAsAdmin(t)
	resp := ut.PerformRequest(e, "GET", "/api/v1/users", nil, ut.Header{Key: "Authorization", Value: bearer})
	if resp.Result().StatusCode() != http.StatusOK {
		t.Fatalf("admin hitting admin route: %d, want 200", resp.Result().StatusCode())
	}
}

func TestAuthorizeTraceOwnerSeesOwn(t *testing.T) {
	env := newTestEnv(t)
	e := newAuthEngine(env.server)
	ctx := context.Background()

	bearer, u := env.createUserAndToken(t)
	// Seed a trace owned by alice (unassigned).
	if err := env.server.traceMeta.UpsertProvision(ctx, "", "trace-own", u.ID, ""); err != nil {
		t.Fatalf("upsert provision: %v", err)
	}

	// Alice can list it (own unassigned fallback).
	resp := ut.PerformRequest(e, "GET", "/api/v1/traces", nil, ut.Header{Key: "Authorization", Value: bearer})
	if resp.Result().StatusCode() != http.StatusOK {
		t.Fatalf("list: %d", resp.Result().StatusCode())
	}
	var rows []map[string]any
	if err := json.Unmarshal(resp.Result().Body(), &rows); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(rows) != 1 || rows[0]["trace_id"] != "trace-own" {
		t.Fatalf("rows = %v", rows)
	}
}

func TestAuthorizeTraceNonMember404(t *testing.T) {
	env := newTestEnv(t)
	e := newAuthEngine(env.server)
	ctx := context.Background()

	// Create a group + admin-owned trace in that group.
	g, _ := env.groups.Create(ctx, env.orgID, service.GroupInput{Name: "G1", AgentAvailable: true})
	admin, _ := env.users.GetByUsername(ctx, "admin")
	env.groups.SetMembers(ctx, "", g.ID, []string{admin.ID})
	env.server.traceMeta.UpsertProvision(ctx, "", "trace-group", admin.ID, "")
	env.server.traceMeta.UpsertIngest(ctx, &domain.TraceMeta{TraceID: "trace-group", GroupID: g.ID, UserID: admin.ID})

	// Non-member user gets 404 on detail.
	bearer, _ := env.createUserAndToken(t)
	resp := ut.PerformRequest(e, "GET", "/api/v1/traces/trace-group", nil, ut.Header{Key: "Authorization", Value: bearer})
	if resp.Result().StatusCode() != http.StatusNotFound {
		t.Fatalf("non-member: %d, want 404", resp.Result().StatusCode())
	}
}

func TestAuthorizeTraceAdminSeesAll(t *testing.T) {
	env := newTestEnv(t)
	e := newAuthEngine(env.server)
	ctx := context.Background()

	env.server.traceMeta.UpsertProvision(ctx, "", "trace-x", "admin", "")
	// Admin passes the authorizeTrace gate for traces only the backend knows
	// about; the backend's own not-found answer is what returns 404 (an
	// upstream failure would be an honest 502, never a blanket 404).
	env.server.traces = &stubTraceRepo{err: domain.ErrNotFound}
	bearer := env.loginAsAdmin(t)
	resp := ut.PerformRequest(e, "GET", "/api/v1/traces/unknown-trace", nil, ut.Header{Key: "Authorization", Value: bearer})
	if resp.Result().StatusCode() != http.StatusNotFound {
		t.Fatalf("admin unknown trace: %d, want 404 (from the trace backend)", resp.Result().StatusCode())
	}
}

func TestAuthorizeTraceNonMemberUnknownTrace404(t *testing.T) {
	env := newTestEnv(t)
	e := newAuthEngine(env.server)

	bearer, _ := env.createUserAndToken(t)
	resp := ut.PerformRequest(e, "GET", "/api/v1/traces/unknown-trace", nil, ut.Header{Key: "Authorization", Value: bearer})
	if resp.Result().StatusCode() != http.StatusNotFound {
		t.Fatalf("non-member unknown trace: %d, want 404 (fail-closed)", resp.Result().StatusCode())
	}
}

func TestTracesListAdminUnassignedFilter(t *testing.T) {
	env := newTestEnv(t)
	e := newAuthEngine(env.server)
	ctx := context.Background()

	// Seed one grouped trace and one unassigned trace.
	g, _ := env.groups.Create(ctx, env.orgID, service.GroupInput{Name: "G1", AgentAvailable: true})
	admin, _ := env.users.GetByUsername(ctx, "admin")
	env.server.traceMeta.UpsertIngest(ctx, &domain.TraceMeta{TraceID: "in-group", GroupID: g.ID, UserID: admin.ID})
	env.server.traceMeta.UpsertIngest(ctx, &domain.TraceMeta{TraceID: "loose", UserID: admin.ID})

	bearer := env.loginAsAdmin(t)

	// ?group_id=unassigned returns only unassigned traces.
	resp := ut.PerformRequest(e, "GET", "/api/v1/traces?group_id=unassigned", nil, ut.Header{Key: "Authorization", Value: bearer})
	if resp.Result().StatusCode() != http.StatusOK {
		t.Fatalf("unassigned filter: %d", resp.Result().StatusCode())
	}
	var rows []map[string]any
	if err := json.Unmarshal(resp.Result().Body(), &rows); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(rows) != 1 || rows[0]["trace_id"] != "loose" {
		t.Fatalf("unassigned filter rows = %v, want only loose", rows)
	}

	// Without the filter the admin sees both.
	resp = ut.PerformRequest(e, "GET", "/api/v1/traces", nil, ut.Header{Key: "Authorization", Value: bearer})
	json.Unmarshal(resp.Result().Body(), &rows)
	if len(rows) != 2 {
		t.Fatalf("admin all rows = %d, want 2", len(rows))
	}
}

func TestWriteServiceErrorMapping(t *testing.T) {
	env := newTestEnv(t)
	cases := []struct {
		name   string
		err    error
		status int
	}{
		{"not found", domain.ErrNotFound, http.StatusNotFound},
		{"token exists", domain.ErrTokenExists, http.StatusConflict},
		{"invalid cred", domain.ErrInvalidCredential, http.StatusUnauthorized},
		{"forbidden", domain.ErrForbidden, http.StatusForbidden},
		{"no groups", domain.ErrNoGroups, http.StatusForbidden},
		{"agent unavailable", domain.ErrAgentUnavailable, http.StatusForbidden},
		{"quota exhausted", domain.ErrQuotaExhausted, http.StatusTooManyRequests},
		{"unauthenticated", domain.ErrUnauthenticated, http.StatusUnauthorized},
		{"conflict", domain.ErrConflict, http.StatusConflict},
		{"not leader", domain.ErrNotLeader, http.StatusServiceUnavailable},
		{"raft timeout", domain.ErrRaftTimeout, http.StatusGatewayTimeout},
		{"other", errors.New("boom"), http.StatusInternalServerError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := route.NewEngine(config.NewOptions(nil))
			e.GET("/err", func(_ context.Context, c *app.RequestContext) {
				env.server.writeServiceError(c, tc.err)
			})
			resp := ut.PerformRequest(e, "GET", "/err", nil)
			if resp.Result().StatusCode() != tc.status {
				t.Fatalf("%s: %d, want %d", tc.name, resp.Result().StatusCode(), tc.status)
			}
		})
	}
}
