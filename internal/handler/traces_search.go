package handler

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
	"github.com/sirupsen/logrus"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/service"
)

const (
	defaultTraceSearchLimit = 500
	maxTraceSearchLimit     = 2000
	// traceSearchDeadline bounds the whole sliced /search scan. It stays above
	// the per-Loki-call timeout (repository.lokiHTTPTimeout = 20s) and far below
	// the UI's request timeout (60s), so the browser always sees the server's
	// own verdict instead of aborting the request.
	traceSearchDeadline = 25 * time.Second
)

// handleTracesSearch serves a subtree-scoped, text-filtered, paginated log
// search for a trace. Gated by authorizeTraceRequest (owner/member/admin).
func (s *Server) handleTracesSearch(ctx context.Context, c *app.RequestContext) {
	traceID, ok := s.authorizeTraceRequest(ctx, c)
	if !ok {
		return
	}
	// Same whole-path bound as handleTracesDetail: the search first
	// reconstructs (or clones) the tree to derive the span set, then queries
	// Loki. The permit is held only while the tree is actually referenced —
	// after resolveSearchWindow the tree is garbage and the (small) log page
	// is assembled without it, so the permit is released before the Loki
	// round-trip instead of pinning a slot for its whole 25 s deadline.
	if !s.acquireTraceView(ctx, c) {
		return
	}
	// releaseView gives the permit back exactly once, on the early returns
	// below as well as on the explicit release after the tree's last use.
	releaseOnce := false
	releaseView := func() {
		if !releaseOnce {
			releaseOnce = true
			s.releaseTraceView()
		}
	}
	defer releaseView()

	mode := domain.LogSearchMode(c.Query("mode"))
	if mode == "" {
		mode = domain.LogSearchContains
	}
	if mode != domain.LogSearchContains && mode != domain.LogSearchRegex {
		writeError(c, consts.StatusBadRequest, "invalid mode")
		return
	}

	cursor, err := parseSearchCursor(c.Query("cursor"))
	if err != nil {
		writeError(c, consts.StatusBadRequest, "invalid cursor")
		return
	}

	focus := strings.TrimSpace(c.Query("span_id"))
	// The span set is always resolved (empty focus = root focus = all
	// non-internal spans), so internal-span logs are filtered out at every
	// focus level. When the trace backend cannot reconstruct the tree the
	// search fails with an honest error (writeTraceError): without the tree
	// the panel cannot attribute logs, and returning unfiltered logs is the
	// leak being fixed.
	trace, err := s.traces.GetTrace(ctx, traceID)
	if err != nil {
		s.writeTraceError(c, traceID, err)
		return
	}
	// Derive the exec view-model BEFORE resolving the span set: LevelSpanIDs
	// keeps an internal span when it carries user signal, and that decision reads
	// the derived node.Exec (service.HasMeaningfulExec) — the same rule the UI's
	// spanTree.hasMeaningfulExec applies to its own tree. Without this the Go
	// search and the TS tree disagree about which spans own logs.
	service.DeriveExec(trace.RootSpan)
	spanIDs, found := service.LevelSpanIDs(trace.RootSpan, focus)
	if !found {
		writeError(c, consts.StatusNotFound, "span not found")
		return
	}

	// trace_meta carries the authoritative duration for a finished trace
	// (ADR-066/067), so fetch it best-effort for the log window.
	meta, err := s.traceMeta.Get(ctx, traceID)
	if err != nil {
		s.logger.WithError(err).WithField("trace_id", traceID).Debug("trace_meta enrichment failed")
		meta = nil
	}

	verbose := parseBoolParam(c.Query("verbose"))
	start, end := resolveSearchWindow(c, trace, meta)
	// The tree's last use is behind us: drop the reference and give the view
	// permit back before the Loki round-trip, so a slow log search does not
	// occupy large-trace capacity.
	trace = nil
	releaseView()
	searchCtx, cancel := context.WithTimeout(ctx, traceSearchDeadline)
	defer cancel()
	started := time.Now()
	page, err := s.logs.SearchTraceLogs(searchCtx, traceID, domain.LogSearchRequest{
		SpanIDs:        spanIDs,
		Query:          c.Query("q"),
		Mode:           mode,
		Start:          start,
		End:            end,
		Limit:          clampSearchLimit(c.Query("limit")),
		Cursor:         cursor,
		IncludeCounts:  cursor == 0,
		IncludeVerbose: verbose,
	})
	elapsed := time.Since(started)
	if err != nil {
		// writeLogError logs the failure with the mapped status.
		s.metrics.ObserveLogSearch(logSearchOutcomeError, elapsed, 0)
		s.writeLogError(c, traceID, err, "log search failed")
		return
	}

	// The scan verdict is the interesting part of a log search: a page can be
	// short (or empty) because the window's budget ran out, not because the
	// trace has no matching logs.
	s.logger.WithFields(logrus.Fields{
		"trace_id":    traceID,
		"focus":       focus,
		"entries":     len(page.Entries),
		"scanned":     page.Scan.Scanned,
		"complete":    page.Scan.Complete,
		"reason":      page.Scan.Reason,
		"verbose":     verbose,
		"duration_ms": elapsed.Milliseconds(),
	}).Info("log search completed")
	s.metrics.ObserveLogSearch(logSearchOutcome(page.Scan), elapsed, page.Scan.Scanned)

	writeJSON(c, page)
}

// Log-search metric outcome labels: the scan verdict reported by the
// repository, plus "error" when the search failed outright (writeLogError maps
// it to 400/502/504).
const (
	logSearchOutcomeComplete = "complete"
	logSearchOutcomeError    = "error"
)

// logSearchOutcome maps a scan verdict to its metric/log outcome label.
func logSearchOutcome(scan domain.LogSearchScan) string {
	switch {
	case scan.Complete:
		return logSearchOutcomeComplete
	case scan.Reason != "":
		return scan.Reason // page_full | scan_budget | timeout | upstream
	default:
		return logSearchOutcomeError // no verdict reported by the repository
	}
}

// clampSearchLimit parses a limit query param, defaulting to
// defaultTraceSearchLimit and capping at maxTraceSearchLimit.
func clampSearchLimit(raw string) int {
	return clampLimitParam(raw, defaultTraceSearchLimit, maxTraceSearchLimit)
}

// clampLimitParam parses a positive-integer query param, falling back to def for
// an absent, non-integer or non-positive value and capping at ceiling.
func clampLimitParam(raw string, def, ceiling int) int {
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return def
	}
	if n > ceiling {
		return ceiling
	}
	return n
}

// parseSearchCursor parses the forward pagination cursor (unix nanos). An empty
// value means "from the start" (0); a non-integer or negative value is an error.
func parseSearchCursor(raw string) (int64, error) {
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse cursor %q: %w", raw, err)
	}
	if n < 0 {
		return 0, fmt.Errorf("cursor must not be negative")
	}
	return n, nil
}

// parseBoolParam parses a truthy query param ("1"|"true"|"yes"|"on",
// case-insensitive); anything else (including absent) is false.
func parseBoolParam(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// resolveSearchWindow returns the inclusive [start, end] window for a log query:
// the trace's own window by default, overridden per side by explicit
// ?start=/?end= unix-nanos params; the legacy last-24h window when the trace
// start is unknown. An explicit window wider than logWindowLookback is narrowed
// to its most recent logWindowLookback (the repository slices the window into
// per-call Loki ranges, so the span is an upstream-load multiplier — CWE-400).
func resolveSearchWindow(c *app.RequestContext, trace *domain.TraceInfo, meta *domain.TraceMeta) (start, end time.Time) {
	now := time.Now()
	var ok bool
	start, end, ok = service.TraceLogWindow(trace, meta, now)
	if !ok {
		end = now
		start = end.Add(-logWindowLookback)
	}
	if ns, valid := parseWindowNanos(c.Query("start")); valid {
		start = time.Unix(0, ns)
	}
	if ns, valid := parseWindowNanos(c.Query("end")); valid {
		end = time.Unix(0, ns)
	}
	// The repository scans the window in 5-minute Loki slices, so the span
	// multiplies into Loki calls: an explicit multi-year window (e.g.
	// start=1, end=now) must be narrowed to its most recent logWindowLookback
	// rather than amplified into millions of upstream calls (CWE-400). The
	// repository clamps too; this keeps the window the handlers hand down
	// bounded at the same width as the legacy fallback.
	if end.After(start) && end.Sub(start) > logWindowLookback {
		start = end.Add(-logWindowLookback)
	}
	return start, end
}

// parseWindowNanos parses an optional unix-nanos window bound; ok=false when
// absent or not a positive integer (the default is kept).
func parseWindowNanos(raw string) (int64, bool) {
	ns, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || ns <= 0 {
		return 0, false
	}
	return ns, true
}
