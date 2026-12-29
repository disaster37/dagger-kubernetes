package handler

import (
	"github.com/cloudwego/hertz/pkg/app"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// routeKey identifies one registered route by method and Hertz route template
// (RequestContext.FullPath), e.g. {"POST", "/api/v1/checks/runs/:id/load"}.
type routeKey struct {
	Method string
	Path   string
}

// engineTokenRoutes is the dge_ allowlist: trusted engine pods only, never
// distributed anywhere else (no Connect reveal, no OIDC exchange, no dispatch,
// no telemetry provisioning, no admin runbook). It grants the org-namespace
// remote cache and OTLP ingest and nothing else.
var engineTokenRoutes = map[routeKey]struct{}{
	{Method: "GET", Path: "/v1/engine"}:   {},
	{Method: "POST", Path: "/v1/traces"}:  {},
	{Method: "POST", Path: "/v1/logs"}:    {},
	{Method: "POST", Path: "/v1/metrics"}: {},
}

// trustedRunRoutes is the allowlist of a per-run credential minted for a
// trusted (non-fork) run: engine provisioning, the org-namespace cache, OTLP
// ingest, own-run callbacks and artifacts, the reviewed CLI download routes and
// the read-only GraphQL gate.
var trustedRunRoutes = map[routeKey]struct{}{
	{Method: "POST", Path: "/v1/engines"}: {},
	{Method: "POST", Path: "/v1/traces"}:  {},
	{Method: "POST", Path: "/v1/logs"}:    {},
	{Method: "POST", Path: "/v1/metrics"}: {},
	{Method: "GET", Path: "/v1/engine"}:   {},

	{Method: "POST", Path: "/api/v1/checks/runs/:id/load"}:     {},
	{Method: "POST", Path: "/api/v1/checks/runs/:id/complete"}: {},

	{Method: "POST", Path: "/api/v1/workflows/runs/:runID/jobs/:job/complete"}: {},

	{Method: "POST", Path: "/api/v1/artifacts"}:         {},
	{Method: "GET", Path: "/api/v1/artifacts/download"}: {},

	{Method: "GET", Path: "/api/v1/cli/versions/latest"}:   {},
	{Method: "GET", Path: "/api/v1/cli/:version"}:          {},
	{Method: "GET", Path: "/api/v1/cli/ci-wrapper/latest"}: {},

	{Method: "POST", Path: "/query"}: {},
	{Method: "GET", Path: "/query"}:  {},
}

// forkRunRoutes is the fork variant of the per-run allowlist: own-run callbacks,
// own-run artifacts, the reviewed CLI downloads, the read-only GraphQL gate and
// engine provisioning onto the credential-free fork fleet. Fork cache
// (GET /v1/engine) and EVERY OTLP route (/v1/traces, /v1/logs, /v1/metrics) are
// deliberately absent: caller-supplied trace IDs and repository attributes
// cannot be bound to the fork's own run, so fork ingest is denied in
// resolveIdentity before handleOTel runs and never reaches the collector, the
// live streams, trace attribution or check attribution.
var forkRunRoutes = map[routeKey]struct{}{
	{Method: "POST", Path: "/v1/engines"}: {},

	{Method: "POST", Path: "/api/v1/checks/runs/:id/load"}:     {},
	{Method: "POST", Path: "/api/v1/checks/runs/:id/complete"}: {},

	{Method: "POST", Path: "/api/v1/workflows/runs/:runID/jobs/:job/complete"}: {},

	{Method: "POST", Path: "/api/v1/artifacts"}:         {},
	{Method: "GET", Path: "/api/v1/artifacts/download"}: {},

	{Method: "GET", Path: "/api/v1/cli/versions/latest"}:   {},
	{Method: "GET", Path: "/api/v1/cli/:version"}:          {},
	{Method: "GET", Path: "/api/v1/cli/ci-wrapper/latest"}: {},

	{Method: "POST", Path: "/query"}: {},
	{Method: "GET", Path: "/query"}:  {},
}

// serviceAccountSelfRoutes is shared by every service account (and by a
// service-account JWT session, whose allowlist is exactly this set): token
// lifecycle so the account can rotate or revoke its own credential.
var serviceAccountSelfRoutes = map[routeKey]struct{}{
	{Method: "GET", Path: "/api/v1/auth/me"}:              {},
	{Method: "POST", Path: "/api/v1/auth/logout"}:         {},
	{Method: "GET", Path: "/api/v1/tokens/me"}:            {},
	{Method: "POST", Path: "/api/v1/tokens/me"}:           {},
	{Method: "PUT", Path: "/api/v1/tokens/me/regenerate"}: {},
	{Method: "DELETE", Path: "/api/v1/tokens/me"}:         {},
}

// serviceAccountCIRoutes extends the self routes for a ci-scope account: the
// reviewed CLI download routes and read-only GraphQL inside its assigned
// organization. No approvals, no mutations, no admin/org management.
var serviceAccountCIRoutes = map[routeKey]struct{}{
	{Method: "GET", Path: "/api/v1/cli/versions/latest"}:   {},
	{Method: "GET", Path: "/api/v1/cli/:version"}:          {},
	{Method: "GET", Path: "/api/v1/cli/ci-wrapper/latest"}: {},
	{Method: "POST", Path: "/query"}:                       {},
}

// serviceAccountTelemetryRoutes extends the self routes for a telemetry-scope
// account: OTLP ingest only, bound to the account's organization and repository
// allowlist. Cache, GraphQL, engine provisioning, artifacts, callbacks and
// approvals stay denied.
var serviceAccountTelemetryRoutes = map[routeKey]struct{}{
	{Method: "POST", Path: "/v1/traces"}:  {},
	{Method: "POST", Path: "/v1/logs"}:    {},
	{Method: "POST", Path: "/v1/metrics"}: {},
}

// runScopedParams maps an own-run route template to the path parameter that
// must equal the credential's RunID.
var runScopedParams = map[string]string{
	"/api/v1/checks/runs/:id/load":                     "id",
	"/api/v1/checks/runs/:id/complete":                 "id",
	"/api/v1/workflows/runs/:runID/jobs/:job/complete": "runID",
}

// machineRouteDenied reports whether a machine credential is outside its
// deny-default allowlist for this request. It is the single enforcement point:
// every rejection happens here, before the handler runs.
func machineRouteDenied(id *domain.Identity, method, fullPath string, c *app.RequestContext) bool {
	if id == nil || !id.IsMachineCredential() {
		return false
	}
	key := routeKey{Method: method, Path: fullPath}
	switch id.Method {
	case domain.AuthEngineToken:
		_, ok := engineTokenRoutes[key]
		return !ok
	case domain.AuthRunCredential:
		allow := forkRunRoutes
		if !id.IsForkRun {
			allow = trustedRunRoutes
		}
		if _, ok := allow[key]; !ok {
			return true
		}
		if param, scoped := runScopedParams[fullPath]; scoped {
			return c.Param(param) != id.RunID
		}
		return false
	}
	// Service-account API tokens and service-account JWT sessions: deny by
	// default and allow only the scope's explicit set. A JWT session gets the
	// self routes only; every data route requires the account's dct_ token.
	if _, ok := serviceAccountSelfRoutes[key]; ok {
		return false
	}
	if id.Method == domain.AuthServiceAccountToken {
		switch id.ServiceScope {
		case string(domain.ServiceScopeCI):
			_, ok := serviceAccountCIRoutes[key]
			return !ok
		case string(domain.ServiceScopeTelemetry):
			_, ok := serviceAccountTelemetryRoutes[key]
			return !ok
		}
	}
	return true
}

// credForkScope reports whether the request's credential is a fork run
// credential. It is the only way to select the dedicated credential-free fork
// fleet (SEC-003); human, service-account, engine and trusted run credentials
// all resolve to the trusted fleet.
func credForkScope(c *app.RequestContext) bool {
	id := identityOf(c)
	return id != nil && id.IsForkRun
}
