package domain

import (
	"context"
	"errors"
	"time"
)

type SpanNode struct {
	SpanID       string            `json:"span_id"`
	ParentSpanID string            `json:"parent_span_id"`
	TraceID      string            `json:"trace_id"`
	Name         string            `json:"name"`
	Status       string            `json:"status"`
	StartTime    time.Time         `json:"start_time"`
	Duration     time.Duration     `json:"duration_ns"`
	DurationMS   int64             `json:"duration_ms"`
	Attributes   map[string]string `json:"attributes"`
	Children     []*SpanNode       `json:"children"`
	Logs         []SpanLog         `json:"logs,omitempty"`
	Events       []SpanEvent       `json:"events,omitempty"`
	Exec         *ExecInfo         `json:"exec,omitempty"`
	Test         *TestResult       `json:"test,omitempty"`
}

// TestResult is one test observed in a trace (per-test CI visibility,
// changelog 1.0). It is derived at read time from the test spans' OTel
// attributes, never persisted.
type TestResult struct {
	Name       string `json:"name"`
	Suite      string `json:"suite,omitempty"`
	File       string `json:"file,omitempty"`
	Status     string `json:"status"` // passed | failed | skipped | running
	DurationMS int64  `json:"duration_ms,omitempty"`
	SpanID     string `json:"span_id,omitempty"`
}

type SpanLog struct {
	Timestamp time.Time `json:"timestamp"`
	Message   string    `json:"message"`
}

// SpanEvent is one OTLP span event (name + flattened string/int attributes).
// Dagger carries the exec exit code on a "Container exited" event.
type SpanEvent struct {
	Name       string            `json:"name"`
	TimeUnixNs int64             `json:"time_unix_nano,omitempty"`
	Attributes map[string]string `json:"attributes,omitempty"`
}

// ExecEnvVar is one environment variable visible on an exec span. Secret
// values are never carried by telemetry; a secret entry has IsSecret=true and
// an empty Value (rendered as "<secret>").
type ExecEnvVar struct {
	Name     string `json:"name"`
	Value    string `json:"value,omitempty"`
	IsSecret bool   `json:"is_secret,omitempty"`
}

// ExecInfo is the derived "what ran" view-model for a span. It is nil on
// spans that are not exec-like (no command attributes).
type ExecInfo struct {
	Command  string       `json:"command"`        // argv[0] or best-effort program
	Args     []string     `json:"args,omitempty"` // full argv (program + args)
	Cwd      string       `json:"cwd,omitempty"`
	User     string       `json:"user,omitempty"`
	Env      []ExecEnvVar `json:"env,omitempty"`
	ExitCode *int         `json:"exit_code,omitempty"` // nil = still running / unknown
	Kind     string       `json:"kind,omitempty"`      // exec | service_start | io | call | other
}

type TraceInfo struct {
	TraceID    string        `json:"trace_id"`
	RootSpan   *SpanNode     `json:"root_span"`
	Status     string        `json:"status"`
	StartTime  time.Time     `json:"start_time"`
	Duration   time.Duration `json:"duration_ns"`
	DurationMS int64         `json:"duration_ms"`
	Version    string        `json:"version"`
	CIProvider string        `json:"ci_provider,omitempty"`
	CIRepo     string        `json:"ci_repo,omitempty"`
	UserID     string        `json:"user_id,omitempty"`  // owner from trace_meta
	Username   string        `json:"username,omitempty"` // joined from users table
	URL        string        `json:"url,omitempty"`      // self-hosted pipeline view URL
	// Tests is the flattened per-test view derived from the span tree.
	Tests []TestResult `json:"tests,omitempty"`
}

type LogEntry struct {
	Timestamp time.Time `json:"timestamp"`
	Line      string    `json:"line"`
	SpanID    string    `json:"span_id,omitempty"`
	// Verbose is true when the Loki record carries
	// attributes["dagger.io/logs.verbose"] == "true" (Dagger -v output); such
	// records are hidden from search results unless IncludeVerbose is set.
	Verbose bool `json:"verbose,omitempty"`
}

type MetricResult struct {
	Metric map[string]string `json:"metric"`
	Values [][]interface{}   `json:"values"`
	Value  []interface{}     `json:"value"`
}

// MetricPoint is one sample of a time series (unix seconds + value).
type MetricPoint struct {
	T int64   `json:"t"`
	V float64 `json:"v"`
}

// MetricSeries is one named, unit-tagged time series for the pipeline view.
type MetricSeries struct {
	Name   string        `json:"name"`
	Label  string        `json:"label"`
	Unit   string        `json:"unit"`
	Points []MetricPoint `json:"points"`
}

// TraceMetrics is the trace-scoped engine resource metrics payload served by
// GET /api/v1/traces/:traceID/metrics.
type TraceMetrics struct {
	TraceID     string         `json:"trace_id"`
	StartTime   time.Time      `json:"start_time"`
	EndTime     time.Time      `json:"end_time"`
	StepSeconds int64          `json:"step_seconds"`
	Series      []MetricSeries `json:"series"`
}

// FleetStorage is the per-version aggregate engine storage usage.
type FleetStorage struct {
	UsedBytes     int64   `json:"used_bytes"`
	CapacityBytes int64   `json:"capacity_bytes"`
	Percent       float64 `json:"percent"` // 0..100; -1 when capacity is unknown
}

// FleetMetrics is the per-version aggregate engine resource metrics payload
// served by GET /api/v1/fleet/:version/metrics.
type FleetMetrics struct {
	Version     string         `json:"version"`
	StartTime   time.Time      `json:"start_time"`
	EndTime     time.Time      `json:"end_time"`
	StepSeconds int64          `json:"step_seconds"`
	Series      []MetricSeries `json:"series"`
	Storage     *FleetStorage  `json:"storage,omitempty"` // nil = no storage data
}

// MetricsQueryer runs one PromQL range query against the metrics backend and
// returns the aggregate (summed across matched series) points.
type MetricsQueryer interface {
	QueryRange(ctx context.Context, query string, start, end time.Time, step time.Duration) ([]MetricPoint, error)
}

// TraceMetricsRecorderStore is the backend the trace-metrics recorder samples and
// writes through: instant PromQL queries against the engine's cAdvisor metrics, and
// persisted samples tagged with trace_id so the pipeline endpoint can read them back
// and history purge can delete them.
type TraceMetricsRecorderStore interface {
	// QueryInstant runs an instant PromQL query at ts and returns the summed first
	// finite sample value (ok=false when no finite value exists).
	QueryInstant(ctx context.Context, query string, ts time.Time) (float64, bool, error)
	// WriteSamples imports points for metricName under labels into the metrics
	// backend. The caller is responsible for validating/sanitizing metricName and
	// label values.
	WriteSamples(ctx context.Context, metricName string, labels map[string]string, points []MetricPoint) error
}

type TraceRepository interface {
	GetTrace(ctx context.Context, traceID string) (*TraceInfo, error)
}

// ErrInvalidRegex is wrapped by LogRepository.SearchTraceLogs when the query
// mode is "regex" and the pattern does not compile.
var ErrInvalidRegex = errors.New("invalid regex")

// ErrLogUpstreamUnavailable is wrapped by LogRepository implementations when the
// log backend (Loki) cannot be reached or answers with a non-200 status.
var ErrLogUpstreamUnavailable = errors.New("log storage unavailable")

// ErrLogQueryTimeout is wrapped when the log backend did not answer within the
// query deadline (the per-request context deadline or the HTTP client timeout).
var ErrLogQueryTimeout = errors.New("log query timed out")

// ErrTraceUpstreamUnavailable is wrapped by TraceRepository implementations
// when the trace backend (Tempo) cannot be reached or answers with a non-2xx
// status other than 404. A missing trace wraps domain.ErrNotFound instead.
var ErrTraceUpstreamUnavailable = errors.New("trace storage unavailable")

// ErrTraceQueryTimeout is wrapped when the trace backend did not answer within
// the query deadline (the per-request context deadline or the HTTP client
// timeout).
var ErrTraceQueryTimeout = errors.New("trace query timed out")

// LogSearchMode enumerates supported log text match modes.
type LogSearchMode string

const (
	LogSearchContains LogSearchMode = "contains"
	LogSearchRegex    LogSearchMode = "regex"
)

// LogSearchRequest is a subtree-scoped, text-filtered, paginated log query.
type LogSearchRequest struct {
	SpanIDs []string      // nil = no span filter; non-nil (even empty) = only these spans' logs
	Query   string        // text to match; empty = no text filter
	Mode    LogSearchMode // LogSearchContains | LogSearchRegex
	// Start/End are an inclusive window. The handler defaults it to the trace's
	// own window (service.TraceLogWindow); the repository scans it in slices of
	// at most logQuerySliceWindow.
	Start         time.Time
	End           time.Time
	Limit         int   // max matching entries to return this page
	Cursor        int64 // unix nanos; return entries strictly after this timestamp
	IncludeCounts bool  // compute per-span matching counts (first page only)
	// IncludeVerbose keeps dagger.io/logs.verbose=true records; default false
	// hides them (opt-in via ?verbose=1 on GET /api/v1/traces/:id/search).
	IncludeVerbose bool
}

// LogSearchScan reports how much of the requested window the repository
// actually examined. Counts are exact only when Complete is true.
type LogSearchScan struct {
	Scanned  int    `json:"scanned"`
	Complete bool   `json:"complete"`
	Reason   string `json:"reason,omitempty"`
}

// LogSearchScan.Reason values: why a scan stopped before covering its window.
// An empty Reason with Complete=false means the repository could not classify
// the stop; Complete=true never carries a Reason.
const (
	LogSearchReasonPageFull   = "page_full"
	LogSearchReasonScanBudget = "scan_budget"
	LogSearchReasonTimeout    = "timeout"
	LogSearchReasonUpstream   = "upstream"
)

// LogSearchPage is one page of subtree-scoped search results. Entries and Next
// are exact. Counts is exact only when IncludeCounts was set AND Scan.Complete
// is true; otherwise it is a lower bound over the part of the window the scan
// actually reached (a caller that needs exact counts must page to exhaustion).
// The SpanIDs nil-vs-empty scoping contract is unchanged.
type LogSearchPage struct {
	Entries []LogEntry       `json:"entries"`
	Next    int64            `json:"next,omitempty"`   // cursor for the next page; 0 = no more
	Counts  map[string]int64 `json:"counts,omitempty"` // span_id -> matching log count (first page only)
	Scan    LogSearchScan    `json:"scan"`
}

type LogRepository interface {
	QueryTraceLogs(traceID string, start, end time.Time, limit int) ([]LogEntry, error)
	// SearchTraceLogs returns one page of trace logs filtered by the request
	// (span set + text match), ascending by timestamp, after Cursor.
	SearchTraceLogs(ctx context.Context, traceID string, req LogSearchRequest) (LogSearchPage, error)
	// DeleteTraceLogs requests deletion of all log streams for traceID from
	// Loki (POST /loki/api/v1/delete). Best-effort: returns nil on 204;
	// returns a wrapped error on non-2xx. Requires Loki compactor + deletion
	// enabled on the backend.
	DeleteTraceLogs(ctx context.Context, traceID string) error
}
