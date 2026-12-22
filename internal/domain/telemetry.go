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

// MountInfo is one cache mount declared by a Container.withMountedCache call.
// Path is the mount point inside the container and Sharing the engine's sharing
// mode. Name is empty for every trace the 1.0-beta engine emits: the dagql call
// carries the cache as an object reference with no literal name and no span
// attribute carries it, so the cache *name* cannot be derived without a new
// upstream marker (see ADR-074).
type MountInfo struct {
	Path    string `json:"path"`
	Sharing string `json:"sharing,omitempty"`
	Name    string `json:"name,omitempty"`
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
	Kind     string       `json:"kind,omitempty"`      // exec | entrypoint | service_start | io | call | other
	// Entrypoint is the argv declared by a withEntrypoint call (the container
	// entrypoint as the pipeline set it). Empty when the span declares none.
	// Bounded by the same cap as Args.
	Entrypoint []string `json:"entrypoint,omitempty"`
	// Mounts is the cache mounts declared on this span (withMountedCache): the
	// mount point and sharing mode. Empty when the span declares none.
	Mounts []MountInfo `json:"mounts,omitempty"`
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
	// Internal is true for an engine-internal record that carries no readable
	// log line: a dagger call/progress payload (attributes["dagger.io/content.type"])
	// or an empty/whitespace-only body. It is hidden from search results unless
	// IncludeVerbose is set, so proto payloads and progress ticks never flood
	// the pipeline log panel.
	Internal bool `json:"internal,omitempty"`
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

// ErrTraceTooLarge is wrapped by TraceRepository implementations when a Tempo
// trace exceeds the reconstruction budget (response bytes, span count or
// per-span attribute count). The read path refuses it with an honest HTTP
// status instead of exhausting the supervisor's heap.
var ErrTraceTooLarge = errors.New("trace too large to render")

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
	// IncludeVerbose keeps dagger.io/logs.verbose=true records and
	// engine-internal records (LogEntry.Internal); default false hides both
	// (opt-in via ?verbose=1 on GET /api/v1/traces/:id/search).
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

// CloneTraceInfo returns a deep copy of a reconstructed trace. The read path
// keeps one immutable template per finished trace in the repository cache and
// hands every caller its own copy, so a caller that mutates the tree (the trace
// detail handler derives Exec/Test view-models and finalizes span statuses)
// can never corrupt the shared template or another caller's response.
func CloneTraceInfo(in *TraceInfo) *TraceInfo {
	if in == nil {
		return nil
	}
	out := *in
	out.RootSpan = CloneSpanNode(in.RootSpan)
	if in.Tests != nil {
		out.Tests = make([]TestResult, len(in.Tests))
		copy(out.Tests, in.Tests)
	}
	return &out
}

// CloneSpanNode returns a deep copy of a span subtree: the Attributes map, the
// Children/Logs/Events slices and the derived Exec/Test pointers are copied, so
// mutating the copy never touches the original.
func CloneSpanNode(in *SpanNode) *SpanNode {
	if in == nil {
		return nil
	}
	out := *in
	if in.Attributes != nil {
		out.Attributes = make(map[string]string, len(in.Attributes))
		for k, v := range in.Attributes {
			out.Attributes[k] = v
		}
	}
	if in.Children != nil {
		out.Children = make([]*SpanNode, len(in.Children))
		for i, c := range in.Children {
			out.Children[i] = CloneSpanNode(c)
		}
	}
	if in.Logs != nil {
		out.Logs = make([]SpanLog, len(in.Logs))
		copy(out.Logs, in.Logs)
	}
	if in.Events != nil {
		out.Events = make([]SpanEvent, len(in.Events))
		for i, e := range in.Events {
			cloned := e
			if e.Attributes != nil {
				cloned.Attributes = make(map[string]string, len(e.Attributes))
				for k, v := range e.Attributes {
					cloned.Attributes[k] = v
				}
			}
			out.Events[i] = cloned
		}
	}
	out.Exec = cloneExecInfo(in.Exec)
	out.Test = cloneTestResult(in.Test)
	return &out
}

// cloneExecInfo deep-copies the derived exec view-model (Args/Entrypoint/Env/
// Mounts slices and the ExitCode pointer).
func cloneExecInfo(in *ExecInfo) *ExecInfo {
	if in == nil {
		return nil
	}
	out := *in
	if in.Args != nil {
		out.Args = make([]string, len(in.Args))
		copy(out.Args, in.Args)
	}
	if in.Entrypoint != nil {
		out.Entrypoint = make([]string, len(in.Entrypoint))
		copy(out.Entrypoint, in.Entrypoint)
	}
	if in.Env != nil {
		out.Env = make([]ExecEnvVar, len(in.Env))
		copy(out.Env, in.Env)
	}
	if in.Mounts != nil {
		out.Mounts = make([]MountInfo, len(in.Mounts))
		copy(out.Mounts, in.Mounts)
	}
	if in.ExitCode != nil {
		code := *in.ExitCode
		out.ExitCode = &code
	}
	return &out
}

// cloneTestResult deep-copies the derived per-test view-model.
func cloneTestResult(in *TestResult) *TestResult {
	if in == nil {
		return nil
	}
	out := *in
	return &out
}
