package handler

import (
	"context"
	"crypto/subtle"
	"fmt"
	"os"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/common/adaptor"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// metricsAuthRealm is the WWW-Authenticate realm returned with a 401.
const metricsAuthRealm = "metrics"

// handleTraceMetrics serves engine resource metrics for a trace (auth-gated by
// the same visibility rules as the trace detail endpoint). The supervisor
// builds the scoped PromQL server-side; the UI never writes PromQL. A missing
// trace_meta yields an empty-but-valid payload (HTTP 200), never a 404.
func (s *Server) handleTraceMetrics(ctx context.Context, c *app.RequestContext) {
	traceID, ok := s.authorizeTraceRequest(ctx, c)
	if !ok {
		return
	}
	if s.engineMetrics == nil {
		writeError(c, consts.StatusNotImplemented, "metrics unavailable")
		return
	}

	var meta *domain.TraceMeta
	if s.traceMeta != nil {
		if m, err := s.traceMeta.Get(ctx, traceID); err == nil {
			meta = m
		}
	}

	tm, err := s.engineMetrics.TraceMetrics(ctx, meta)
	if err != nil {
		s.logger.WithError(err).WithField("trace_id", traceID).Warn("trace metrics unavailable")
		tm = &domain.TraceMetrics{TraceID: traceID, Series: []domain.MetricSeries{}}
	}
	if tm.TraceID == "" {
		tm.TraceID = traceID
	}
	writeJSON(c, tm)
}

// handleMetrics serves the Prometheus scrape endpoint (SEC-005). In-cluster
// scrapers on the internal listener are already authenticated by their mTLS
// client certificate, so they bypass the token. Every public scrape must carry
// the bearer token from server.metrics_auth_token_file, which is re-read on
// each request so a rotation needs no restart. When auth is required but no
// token file is configured the endpoint answers 503 instead of exposing the
// full metric surface.
func (s *Server) handleMetrics(ctx context.Context, c *app.RequestContext) {
	if !s.cfg.MetricsRequireAuth || s.onInternalListener(c) {
		s.serveMetrics(c)
		return
	}
	token := readMetricsToken(s.cfg.MetricsAuthTokenFile)
	if token == "" {
		// Fail closed: a missing token file must never silently disable auth.
		s.logger.WithField("file", s.cfg.MetricsAuthTokenFile).
			Warn("metrics auth token unavailable; refusing to expose /metrics")
		writeError(c, consts.StatusServiceUnavailable, "metrics authentication is not configured")
		return
	}
	if !metricsBearerMatches(token, string(c.Request.Header.Peek("Authorization"))) {
		c.Response.Header.Set("WWW-Authenticate", `Bearer realm="`+metricsAuthRealm+`"`)
		writeError(c, consts.StatusUnauthorized, "unauthorized")
		return
	}
	s.serveMetrics(c)
}

// serveMetrics runs the Prometheus handler.
func (s *Server) serveMetrics(c *app.RequestContext) {
	adaptor.HertzHandler(promhttp.Handler())(context.Background(), c)
}

// readMetricsToken returns the trimmed token stored in path, or "" when the
// file is unset, unreadable or empty. Errors are intentionally not surfaced to
// the caller: the caller answers 503, and the failure is logged there.
func readMetricsToken(path string) string {
	if path == "" {
		return ""
	}
	raw, err := os.ReadFile(path) // #nosec G304 -- the path is operator configuration (server.metrics_auth_token_file), never request input
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// ValidateMetricsAuthStartup enforces the SEC-005 startup contract (plan §8):
// when /metrics requires a bearer token, a missing, unreadable or empty token
// file is a configuration error that aborts startup instead of booting into a
// state where the scrape endpoint is known broken. The explicit dev/test
// opt-out is server.metrics_require_auth=false; the per-request path keeps
// answering 503 (with a warning log) when the file disappears at runtime.
func ValidateMetricsAuthStartup(requireAuth bool, tokenFile string) error {
	if !requireAuth {
		return nil
	}
	if tokenFile == "" {
		return fmt.Errorf("server.metrics_require_auth is true but server.metrics_auth_token_file is not configured; set the token file or disable metrics auth explicitly (dev/test only)")
	}
	if readMetricsToken(tokenFile) == "" {
		return fmt.Errorf("server.metrics_auth_token_file %q is missing, unreadable or empty while server.metrics_require_auth is true; mount the metrics token Secret or disable metrics auth explicitly (dev/test only)", tokenFile)
	}
	return nil
}

// metricsBearerMatches reports whether the Authorization header carries the
// expected bearer token, compared in constant time.
func metricsBearerMatches(token, header string) bool {
	const prefix = "Bearer "
	if len(header) <= len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return false
	}
	got := strings.TrimSpace(header[len(prefix):])
	return subtle.ConstantTimeCompare([]byte(got), []byte(token)) == 1
}
