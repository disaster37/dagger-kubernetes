package handler

import (
	"context"
	"errors"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/protocol/consts"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

const (
	// logWindowLookback is the legacy wall-clock fallback window, used only when
	// no trace start is known anywhere (see service.TraceLogWindow).
	logWindowLookback = 24 * time.Hour

	defaultTraceLogsLimit = 1000
	maxTraceLogsLimit     = 5000
)

// queryAndWriteTraceLogs queries Loki for a trace's logs and writes the JSON
// result. Shared by handleTracesLogs.
func (s *Server) queryAndWriteTraceLogs(ctx context.Context, traceID string, c *app.RequestContext) {
	// The window defaults to the trace's own window, so the query never depends
	// on wall-clock time; both lookups are best-effort.
	trace, err := s.traces.GetTrace(traceID)
	if err != nil {
		s.logger.WithError(err).WithField("trace_id", traceID).Debug("trace lookup failed for log window")
		trace = nil
	}
	meta, err := s.traceMeta.Get(ctx, traceID)
	if err != nil {
		s.logger.WithError(err).WithField("trace_id", traceID).Debug("trace_meta enrichment failed")
		meta = nil
	}
	start, end := resolveSearchWindow(c, trace, meta)

	entries, err := s.logs.QueryTraceLogs(traceID, start, end, clampLogsLimit(c.Query("limit")))
	if err != nil {
		s.writeLogError(c, traceID, err, "log fetch failed")
		return
	}

	writeJSON(c, map[string]interface{}{
		"trace_id": traceID,
		"entries":  entries,
	})
}

// clampLogsLimit parses a limit query param, defaulting to
// defaultTraceLogsLimit and capping at maxTraceLogsLimit.
func clampLogsLimit(raw string) int {
	return clampLimitParam(raw, defaultTraceLogsLimit, maxTraceLogsLimit)
}

// writeLogError maps a LogRepository error to an honest HTTP status: 400 for an
// invalid regex, 504 for a query deadline, 502 for every other upstream failure.
// An upstream Loki timeout/unavailability is NEVER a 404.
func (s *Server) writeLogError(c *app.RequestContext, traceID string, err error, fallback string) {
	logger := s.logger.WithError(err).WithField("trace_id", traceID)
	switch {
	case errors.Is(err, domain.ErrInvalidRegex):
		writeError(c, consts.StatusBadRequest, "invalid regex")
	case errors.Is(err, domain.ErrLogQueryTimeout):
		logger.Warn("log query timed out")
		writeError(c, consts.StatusGatewayTimeout, "log query timed out; narrow the window with start/end and retry")
	case errors.Is(err, domain.ErrLogUpstreamUnavailable):
		logger.Warn("log storage unavailable")
		writeError(c, consts.StatusBadGateway, "log storage unavailable; retry shortly")
	default:
		logger.Error(fallback)
		writeError(c, consts.StatusBadGateway, fallback)
	}
}
