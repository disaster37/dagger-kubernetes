package handler

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/protocol/consts"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/repository"
	"github.com/disaster/dagger-kubernetes/internal/service"
)

// handleTracesList returns a scoped list of trace metadata. Admins see all
// (with an optional ?group_id= filter, including "unassigned"); users see
// traces in their groups plus their own unassigned traces.
//
// Issue #91 D8: additional filter params origin (repeatable), run_kind
// (repeatable), mine (true/false). Server-side defaults prevent leaking other
// users' traces by craftable URLs: origin defaults to ["user","dagger-kubernetes"]
// (remote-ci hidden unless explicitly requested).
func (s *Server) handleTracesList(ctx context.Context, c *app.RequestContext) {
	id, ok := s.resolveIdentity(ctx, c)
	if !ok {
		return
	}

	f := domain.TraceFilter{
		Limit:    clampLimit(c.Query("limit")),
		CIRepo:   strings.TrimSpace(c.Query("ci_repo")),
		Username: strings.TrimSpace(c.Query("user")),
	}
	// Issue #91 D8: parse origin/run_kind/mine query params.
	for _, o := range c.QueryArgs().PeekAll("origin") {
		if v := strings.TrimSpace(string(o)); v != "" {
			f.Origins = append(f.Origins, v)
		}
	}
	for _, rk := range c.QueryArgs().PeekAll("run_kind") {
		if v := strings.TrimSpace(string(rk)); v != "" {
			f.RunKinds = append(f.RunKinds, v)
		}
	}
	if m := strings.TrimSpace(c.Query("mine")); m == "true" || m == "false" {
		v := m == "true"
		f.Mine = &v
	}
	allOrgs := id.IsAdmin() && c.Query("org") == "all"
	if !allOrgs {
		org, _, ok := s.requireOrgMember(ctx, c)
		if !ok {
			return
		}
		f.OrgID = org.ID
	}
	if id.IsAdmin() {
		// Admin may narrow with ?group_id= (repeatable); the "unassigned"
		// keyword selects only traces without a group. Without a filter
		// admins see everything in scope.
		f.IncludeUnassigned = true
		for _, gid := range c.QueryArgs().PeekAll("group_id") {
			if string(gid) == "unassigned" {
				f.UnassignedOnly = true
				continue
			}
			f.GroupIDs = append(f.GroupIDs, string(gid))
		}
	} else {
		f.GroupIDs = id.GroupIDs
		f.UserID = id.UserID
	}
	// Issue #91 D8: server-side defaults. Non-admin users are already scoped
	// to their own traces via f.UserID. The origin default hides remote-ci
	// unless explicitly requested.
	if len(f.Origins) == 0 {
		f.Origins = []string{service.TraceOriginUser, service.TraceOriginDaggerKubernetes}
	}

	res, err := s.traceMeta.List(ctx, &f)
	if err != nil {
		s.writeServiceError(c, err)
		return
	}
	c.JSON(consts.StatusOK, res)
}

// handleTracesDetail returns a single trace's span tree (Tempo), enriched with
// the persisted trace_meta row. Gated by authorizeTrace (owner/member/admin;
// unknown meta -> admin-only).
func (s *Server) handleTracesDetail(ctx context.Context, c *app.RequestContext) {
	traceID, ok := s.authorizeTraceRequest(ctx, c)
	if !ok {
		return
	}
	// Hold a trace-view permit for the WHOLE request path: GetTrace (fetch or
	// template clone) + enrichment + DeriveExec/DeriveTests + the JSON
	// serialization of the tree. The repository's weighted limiter is released
	// as soon as GetTrace returns, so without this permit the tree clone and
	// its response buffer would be bounded only by HTTP concurrency.
	if !s.acquireTraceView(ctx, c) {
		return
	}
	defer s.releaseTraceView()

	trace, err := s.traces.GetTrace(ctx, traceID)
	if err != nil {
		s.writeTraceError(c, traceID, err)
		return
	}

	// The Tempo reconstruction derives Version/CIProvider/CIRepo from the root
	// span's span-level attributes, which the Dagger CLI leaves empty (those are
	// resource-level attributes dropped during reconstruction). The SQLite
	// trace_meta row populated at provision/ingest time is authoritative, so
	// merge it in best-effort and only fill fields Tempo left empty.
	if meta, err := s.traceMeta.Get(ctx, traceID); err == nil {
		if trace.Version == "" {
			trace.Version = meta.Version
		}
		if trace.CIProvider == "" {
			trace.CIProvider = meta.CIProvider
		}
		if trace.CIRepo == "" {
			trace.CIRepo = meta.CIRepo
			if trace.CIRepo == "" {
				trace.CIRepo = meta.ProjectName
			}
		}
		// The Tempo reconstruction may still report "running" while the root
		// span's finish record has not been indexed yet. Only promote to a
		// final status when trace_meta captured one at ingest; a stale
		// "running" (or empty) meta value must never downgrade a final status.
		if (trace.Status == "running" || trace.Status == "") && (meta.Status == "success" || meta.Status == "failed") {
			trace.Status = meta.Status
		}
		// Duration truth: for a terminal trace, trace_meta.DurationMS (captured
		// from the OTLP root finish record at ingest) is authoritative when
		// Tempo's span-derived duration is smaller. The legacy case
		// trace.DurationMS == 0 still adopts the meta value for any status.
		adoptMetaDuration(trace, meta)

		// User attribution: UserID from trace_meta, Username joined best-effort
		// from the users table (empty for legacy/anonymous or deleted users).
		trace.UserID = meta.UserID
		if meta.UserID != "" {
			if u, err := s.users.Get(ctx, meta.UserID); err == nil {
				trace.Username = u.Username
			} else {
				s.logger.WithError(err).WithField("user_id", meta.UserID).Debug("trace user lookup failed")
			}
		}
	} else {
		s.logger.WithError(err).WithField("trace_id", traceID).Debug("trace_meta enrichment failed")
	}

	// Best-effort self-hosted pipeline view URL: a misconfigured base does not
	// break trace detail; the url field is simply omitted.
	if u, ok := s.pipelineViewURL(traceID); ok {
		trace.URL = u
	}

	// Enforce the terminal-status invariant: a finished trace reports no
	// "running" span. The root span is promoted to the trace status (never a
	// stale "running") and every descendant that never received a Dagger CLI
	// finish record is closed the same way, with its duration backfilled from the
	// trace window.
	service.FinalizeSpanStatuses(trace)

	// Derive the per-span exec view-model (command/args/env/exit/kind) from the
	// flattened span attributes + events. Additive: non-exec spans stay nil.
	service.DeriveExec(trace.RootSpan)

	// Derive the flattened per-test view from the same span tree (Cloud Checks
	// test visibility). Additive: traces without test spans yield no tests.
	trace.Tests = service.DeriveTests(trace.RootSpan)

	writeJSON(c, trace)
}

// adoptMetaDuration applies the trace_meta duration to trace when it is
// authoritative: always for the legacy zero-duration case, and for a terminal
// trace (after the meta status merge) when Tempo's span-derived duration is
// smaller — Tempo's trace-by-ID response can lack the root finish record. The
// root span's duration is backfilled too: a SpanNode carries start + duration,
// so setting it IS the root end. It must run BEFORE
// service.FinalizeSpanStatuses, so the finalizer's trace window is the
// corrected one (ADR-067).
func adoptMetaDuration(trace *domain.TraceInfo, meta *domain.TraceMeta) {
	terminal := trace.Status == "success" || trace.Status == "failed"
	if meta.DurationMS <= trace.DurationMS || (trace.DurationMS != 0 && !terminal) {
		return
	}
	trace.DurationMS = meta.DurationMS
	trace.Duration = time.Duration(meta.DurationMS) * time.Millisecond
	if trace.RootSpan != nil && trace.RootSpan.Duration == 0 && trace.RootSpan.DurationMS == 0 {
		trace.RootSpan.Duration = trace.Duration
		trace.RootSpan.DurationMS = meta.DurationMS
	}
}

// writeTraceError maps a TraceRepository error to an honest HTTP status: 404
// only when the trace backend itself reports the trace missing. An upstream
// failure or timeout is NEVER a 404 — the pipeline view must not render
// "no steps" for a storage outage.
func (s *Server) writeTraceError(c *app.RequestContext, traceID string, err error) {
	logger := s.logger.WithError(err).WithField("trace_id", traceID)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		writeError(c, consts.StatusNotFound, "trace not found")
	case errors.Is(err, domain.ErrValidation):
		writeError(c, consts.StatusBadRequest, "invalid trace ID")
	case errors.Is(err, domain.ErrTraceQueryTimeout):
		logger.Warn("trace query timed out")
		writeError(c, consts.StatusGatewayTimeout, "trace query timed out; retry shortly")
	case errors.Is(err, domain.ErrTraceUpstreamUnavailable):
		logger.Warn("trace storage unavailable")
		writeError(c, consts.StatusBadGateway, "trace storage unavailable; retry shortly")
	case errors.Is(err, domain.ErrTraceTooLarge):
		logger.Warn("trace exceeds the reconstruction budget")
		writeError(c, consts.StatusRequestEntityTooLarge, "trace is too large to render in the pipeline view; use the OTLP archive")
	default:
		logger.Error("trace lookup failed")
		writeError(c, consts.StatusBadGateway, "trace lookup failed")
	}
}

// traceViewQueueTimeout caps how long a trace-view request may wait for a
// permit before failing honestly with 503. It sits above one worst-case
// fetch+decode turnaround (tempoQueryTimeout + reconstruction of a 64 MiB
// payload) so a permit is virtually always freed in time; a timeout means the
// view capacity is genuinely saturated by other large-trace viewers. A var
// (not const) only so tests can shorten the wait.
var traceViewQueueTimeout = 15 * time.Second

// acquireTraceView takes one of the server's trace-view permits (see
// defaultMaxTraceViews). The permit must be acquired BEFORE GetTrace so the
// singleflight owner always holds one: a flight can never be waiting for a
// permit held by one of its own waiters, and a waiter queuing here holds no
// trace data at all. On saturation the caller gets an honest 503 once
// traceViewQueueTimeout elapses; a cancelled request (client gone) returns
// false without writing a pointless response.
func (s *Server) acquireTraceView(ctx context.Context, c *app.RequestContext) bool {
	timer := time.NewTimer(traceViewQueueTimeout)
	defer timer.Stop()
	select {
	case s.traceViewSem <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	case <-timer.C:
		s.logger.Warn("trace view capacity saturated")
		writeError(c, consts.StatusServiceUnavailable, "trace view capacity is saturated; retry shortly")
		return false
	}
}

// releaseTraceView returns a trace-view permit taken by acquireTraceView.
func (s *Server) releaseTraceView() {
	<-s.traceViewSem
}

// handleTracesLogs returns a trace's logs (Loki). Gated by authorizeTrace.
func (s *Server) handleTracesLogs(ctx context.Context, c *app.RequestContext) {
	traceID, ok := s.authorizeTraceRequest(ctx, c)
	if !ok {
		return
	}
	s.queryAndWriteTraceLogs(ctx, traceID, c)
}

// handleTracesLive streams live span updates for a trace over Server-Sent
// Events using Hertz's native SSE writer. Gated by authorizeTrace. EventSource
// clients cannot set headers, so this is the only route that also accepts the
// ?token= query param (D14).
func (s *Server) handleTracesLive(ctx context.Context, c *app.RequestContext) {
	if !s.requireAuthWithQueryFallback(ctx, c) {
		return
	}
	traceID, ok := traceIDParam(c)
	if !ok {
		return
	}
	if !s.authorizeTrace(ctx, c, traceID) {
		return
	}

	c.SetStatusCode(consts.StatusOK)
	c.Response.Header.Set("Content-Type", "text/event-stream")
	c.Response.Header.Set("Cache-Control", "no-cache")
	c.Response.Header.Set("Connection", "keep-alive")

	client := repository.NewLiveClient(c, traceID)

	s.liveHub.Subscribe(traceID, client)

	select {
	case <-ctx.Done():
	case <-client.Done():
	}
	s.liveHub.Unsubscribe(traceID, client)
}

// handleTracesListLive streams a lightweight "re-fetch the list" event to
// pipelines-overview subscribers. EventSource clients cannot set headers, so it
// uses the same ?token= query fallback as the per-trace /live route. There is
// no trace-level authorization: the stream only signals "the list changed" and
// carries no data — the subsequent GET /api/v1/traces is identity-scoped.
func (s *Server) handleTracesListLive(ctx context.Context, c *app.RequestContext) {
	if !s.requireAuthWithQueryFallback(ctx, c) {
		return
	}

	c.SetStatusCode(consts.StatusOK)
	c.Response.Header.Set("Content-Type", "text/event-stream")
	c.Response.Header.Set("Cache-Control", "no-cache")
	c.Response.Header.Set("Connection", "keep-alive")

	client := repository.NewLiveClient(c, domain.PipelinesTopic)
	s.liveHub.Subscribe(domain.PipelinesTopic, client)

	select {
	case <-ctx.Done():
	case <-client.Done():
	}
	s.liveHub.Unsubscribe(domain.PipelinesTopic, client)
}

// authorizeTraceRequest resolves the identity, extracts the :traceID path
// parameter, and enforces trace visibility. On any failure it writes the
// response and returns false.
func (s *Server) authorizeTraceRequest(ctx context.Context, c *app.RequestContext) (string, bool) {
	if !s.requireAuth(ctx, c) {
		return "", false
	}
	traceID, ok := traceIDParam(c)
	if !ok {
		return "", false
	}
	if !s.authorizeTrace(ctx, c, traceID) {
		return "", false
	}
	return traceID, true
}

// traceIDParam extracts the :traceID path parameter; when it is missing it
// writes a 400 response and returns false.
func traceIDParam(c *app.RequestContext) (string, bool) {
	traceID := strings.TrimSuffix(c.Param("traceID"), "/")
	if traceID == "" {
		writeError(c, consts.StatusBadRequest, "missing trace ID")
		return "", false
	}
	return traceID, true
}
