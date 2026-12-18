package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/common/config"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/cloudwego/hertz/pkg/route"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// newLogsEngine registers the trace-logs route on a bare engine.
func newLogsEngine(s *Server) *route.Engine {
	e := route.NewEngine(config.NewOptions(nil))
	e.GET("/api/v1/traces/:traceID/logs", s.handleTracesLogs)
	return e
}

// TestHandleTracesLogs pins the /logs contract (ADR-068): the window defaults to
// the trace's own window, ?start=/?end=/?limit= are honoured, and an upstream
// failure is an honest 502/504 — never a 404.
func TestHandleTracesLogs(t *testing.T) {
	env := newTestEnv(t)
	bearer := env.loginAsAdmin(t)

	tests := []struct {
		name         string
		query        string
		trace        *domain.TraceInfo
		traceErr     error
		meta         *domain.TraceMeta
		logsEntries  []domain.LogEntry
		logsErr      error
		wantCode     int
		wantCalls    int
		wantStart    *time.Time
		wantEnd      *time.Time
		wantEndNow   bool // window end ≈ now (running trace)
		wantFallback bool // window ≈ [now-24h, now]
		wantLimit    int
		wantEntries  int
		// wantTraceCalls asserts how many times the Tempo-backed trace lookup
		// ran; nil skips the assertion.
		wantTraceCalls *int
	}{
		{
			name:        "trace window by default",
			trace:       searchTraceTree(),
			logsEntries: []domain.LogEntry{{Line: "a line"}},
			wantCode:    http.StatusOK,
			wantCalls:   1,
			wantLimit:   defaultTraceLogsLimit,
			wantEntries: 1,
		},
		{
			name:      "meta duration widens the window",
			trace:     func() *domain.TraceInfo { tr := searchTraceTree(); tr.Duration = 0; tr.DurationMS = 0; return tr }(),
			meta:      &domain.TraceMeta{Status: "success", DurationMS: 60000},
			wantCode:  http.StatusOK,
			wantCalls: 1,
			wantEnd:   timePtr(searchTraceStart.Add(time.Minute)),
			wantLimit: defaultTraceLogsLimit,
			// No StartedAt on the meta row: the trace lookup still runs.
			wantTraceCalls: intPtr(1),
		},
		{
			// trace_meta already bounds the window (populated at ingest), so the
			// Tempo lookup is skipped entirely: a slow or down trace backend
			// never delays the log response.
			name:           "meta window skips the trace lookup",
			meta:           &domain.TraceMeta{Status: "running", StartedAt: searchTraceStart},
			traceErr:       fmt.Errorf("%w: tempo down", domain.ErrTraceUpstreamUnavailable),
			wantCode:       http.StatusOK,
			wantCalls:      1,
			wantEndNow:     true,
			wantLimit:      defaultTraceLogsLimit,
			wantTraceCalls: intPtr(0),
		},
		{
			name:      "explicit start and end override",
			query:     "?start=111&end=222",
			trace:     searchTraceTree(),
			wantCode:  http.StatusOK,
			wantCalls: 1,
			wantStart: timePtr(time.Unix(0, 111)),
			wantEnd:   timePtr(time.Unix(0, 222)),
			wantLimit: defaultTraceLogsLimit,
		},
		{
			name:      "limit is honoured",
			query:     "?limit=50",
			trace:     searchTraceTree(),
			wantCode:  http.StatusOK,
			wantCalls: 1,
			wantLimit: 50,
		},
		{
			name:      "limit is clamped",
			query:     "?limit=99999",
			trace:     searchTraceTree(),
			wantCode:  http.StatusOK,
			wantCalls: 1,
			wantLimit: maxTraceLogsLimit,
		},
		{
			name:      "garbage limit keeps the default",
			query:     "?limit=abc",
			trace:     searchTraceTree(),
			wantCode:  http.StatusOK,
			wantCalls: 1,
			wantLimit: defaultTraceLogsLimit,
		},
		{
			name:      "query timeout maps to 504",
			trace:     searchTraceTree(),
			logsErr:   fmt.Errorf("%w: loki slow", domain.ErrLogQueryTimeout),
			wantCode:  http.StatusGatewayTimeout,
			wantCalls: 1,
			wantLimit: defaultTraceLogsLimit,
		},
		{
			name:      "upstream unavailable maps to 502",
			trace:     searchTraceTree(),
			logsErr:   fmt.Errorf("%w: loki 500", domain.ErrLogUpstreamUnavailable),
			wantCode:  http.StatusBadGateway,
			wantCalls: 1,
			wantLimit: defaultTraceLogsLimit,
		},
		{
			// A timeout is not a missing trace: the old blanket 404 is gone.
			name:      "generic failure maps to 502",
			trace:     searchTraceTree(),
			logsErr:   fmt.Errorf("loki down"),
			wantCode:  http.StatusBadGateway,
			wantCalls: 1,
			wantLimit: defaultTraceLogsLimit,
		},
		{
			name:      "trace lookup fails, meta supplies the window",
			traceErr:  domain.ErrNotFound,
			meta:      &domain.TraceMeta{Status: "success", StartedAt: searchTraceStart, DurationMS: 8000},
			wantCode:  http.StatusOK,
			wantCalls: 1,
			wantEnd:   timePtr(searchTraceStart.Add(8 * time.Second)),
			wantLimit: defaultTraceLogsLimit,
		},
		{
			name:         "no trace and no meta falls back to 24h",
			traceErr:     domain.ErrNotFound,
			wantCode:     http.StatusOK,
			wantCalls:    1,
			wantFallback: true,
			wantLimit:    defaultTraceLogsLimit,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo := &stubLogRepo{logsEntries: tc.logsEntries, logsErr: tc.logsErr}
			traces := &stubTraceRepo{trace: tc.trace, err: tc.traceErr}
			env.server.logs = repo
			env.server.traces = traces
			env.server.traceMeta = &stubTraceMetaRepo{meta: tc.meta}
			e := newLogsEngine(env.server)

			resp := ut.PerformRequest(e, "GET", "/api/v1/traces/trace-1/logs"+tc.query, nil,
				ut.Header{Key: "Authorization", Value: bearer})
			if got := resp.Result().StatusCode(); got != tc.wantCode {
				t.Fatalf("status = %d, want %d (body=%s)", got, tc.wantCode, resp.Result().Body())
			}
			if tc.wantTraceCalls != nil && traces.calls != *tc.wantTraceCalls {
				t.Fatalf("trace lookup calls = %d, want %d", traces.calls, *tc.wantTraceCalls)
			}
			if repo.logsCalls != tc.wantCalls {
				t.Fatalf("repo calls = %d, want %d", repo.logsCalls, tc.wantCalls)
			}
			if repo.logsLimit != tc.wantLimit {
				t.Fatalf("limit = %d, want %d", repo.logsLimit, tc.wantLimit)
			}
			switch {
			case tc.wantFallback:
				if drift := time.Since(repo.logsEnd); drift > 5*time.Second || drift < -5*time.Second {
					t.Fatalf("window end = %s, want ~now (drift %s)", repo.logsEnd, drift)
				}
				if span := repo.logsEnd.Sub(repo.logsStart); span != logWindowLookback {
					t.Fatalf("window span = %s, want %s", span, logWindowLookback)
				}
			case tc.wantEndNow:
				if drift := time.Since(repo.logsEnd); drift > 5*time.Second || drift < -5*time.Second {
					t.Fatalf("window end = %s, want ~now (drift %s)", repo.logsEnd, drift)
				}
				if !repo.logsStart.Equal(searchTraceStart) {
					t.Fatalf("window start = %s, want %s", repo.logsStart, searchTraceStart)
				}
			default:
				wantStart := searchTraceStart
				if tc.wantStart != nil {
					wantStart = *tc.wantStart
				}
				if !repo.logsStart.Equal(wantStart) {
					t.Fatalf("window start = %s, want %s", repo.logsStart, wantStart)
				}
				wantEnd := searchTraceStart.Add(5 * time.Second)
				if tc.wantEnd != nil {
					wantEnd = *tc.wantEnd
				}
				if !repo.logsEnd.Equal(wantEnd) {
					t.Fatalf("window end = %s, want %s", repo.logsEnd, wantEnd)
				}
			}
			if tc.wantCode != http.StatusOK {
				return
			}
			var body struct {
				TraceID string            `json:"trace_id"`
				Entries []domain.LogEntry `json:"entries"`
			}
			if err := json.Unmarshal(resp.Result().Body(), &body); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if body.TraceID != "trace-1" {
				t.Fatalf("trace_id = %q, want trace-1", body.TraceID)
			}
			if len(body.Entries) != tc.wantEntries {
				t.Fatalf("entries = %d, want %d", len(body.Entries), tc.wantEntries)
			}
		})
	}
}

// TestHandleTracesLogsAuthGate proves /logs keeps its auth gate.
func TestHandleTracesLogsAuthGate(t *testing.T) {
	env := newTestEnv(t)
	env.server.logs = &stubLogRepo{}
	env.server.traces = &stubTraceRepo{trace: searchTraceTree()}
	e := newLogsEngine(env.server)

	resp := ut.PerformRequest(e, "GET", "/api/v1/traces/trace-1/logs", nil)
	if got := resp.Result().StatusCode(); got != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", got)
	}
}

// TestClampLogsLimit pins the /logs limit vocabulary.
func TestClampLogsLimit(t *testing.T) {
	tests := []struct {
		raw  string
		want int
	}{
		{"", defaultTraceLogsLimit},
		{"abc", defaultTraceLogsLimit},
		{"0", defaultTraceLogsLimit},
		{"-5", defaultTraceLogsLimit},
		{"10", 10},
		{"5000", maxTraceLogsLimit},
		{"99999", maxTraceLogsLimit},
	}
	for _, tc := range tests {
		if got := clampLogsLimit(tc.raw); got != tc.want {
			t.Fatalf("clampLogsLimit(%q) = %d, want %d", tc.raw, got, tc.want)
		}
	}
}

// TestParseWindowNanos pins the per-side window override parser: a positive
// integer is an override, anything else keeps the default.
func TestParseWindowNanos(t *testing.T) {
	tests := []struct {
		raw    string
		want   int64
		wantOK bool
	}{
		{"", 0, false},
		{"abc", 0, false},
		{"0", 0, false},
		{"-1", 0, false},
		{"111", 111, true},
	}
	for _, tc := range tests {
		got, ok := parseWindowNanos(tc.raw)
		if ok != tc.wantOK || got != tc.want {
			t.Fatalf("parseWindowNanos(%q) = (%d, %v), want (%d, %v)", tc.raw, got, ok, tc.want, tc.wantOK)
		}
	}
}

func intPtr(n int) *int { return &n }
