package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/common/config"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/cloudwego/hertz/pkg/route"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// stubLogRepo is a configurable domain.LogRepository for handler tests. It is
// safe for concurrent use: the trace-view semaphore tests exercise the search
// handler from many goroutines at once, and the recording fields would
// otherwise be a data race (the race detector caught exactly that).
type stubLogRepo struct {
	mu      sync.Mutex
	page    domain.LogSearchPage
	err     error
	lastReq domain.LogSearchRequest
	calls   int

	// /logs (/QueryTraceLogs) behaviour.
	logsEntries []domain.LogEntry
	logsErr     error
	logsStart   time.Time
	logsEnd     time.Time
	logsLimit   int
	logsCalls   int
}

func (s *stubLogRepo) QueryTraceLogs(_ string, start, end time.Time, limit int) ([]domain.LogEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logsCalls++
	s.logsStart, s.logsEnd, s.logsLimit = start, end, limit
	return s.logsEntries, s.logsErr
}

//nolint:gocritic // signature is fixed by domain.LogRepository.
func (s *stubLogRepo) SearchTraceLogs(_ context.Context, _ string, req domain.LogSearchRequest) (domain.LogSearchPage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	s.lastReq = req
	return s.page, s.err
}

func (s *stubLogRepo) DeleteTraceLogs(context.Context, string) error { return nil }

// newSearchEngine registers the trace-search route on a bare engine.
func newSearchEngine(s *Server) *route.Engine {
	e := route.NewEngine(config.NewOptions(nil))
	e.GET("/api/v1/traces/:traceID/search", s.handleTracesSearch)
	return e
}

// stubTraceMetaRepo overrides only Get, the one method the log handlers call.
type stubTraceMetaRepo struct {
	domain.TraceMetaRepository
	meta *domain.TraceMeta
	err  error
}

func (s *stubTraceMetaRepo) Get(context.Context, string) (*domain.TraceMeta, error) {
	return s.meta, s.err
}

// searchTraceStart is the start of the search fixture trace: a fixed offset in
// the past (never a calendar date) so the resolved log window always stays
// inside logWindowLookback, which a hardcoded date drifts out of as the suite
// ages. Truncated to the second to keep window comparisons exact.
var searchTraceStart = time.Now().Add(-time.Hour).Truncate(time.Second)

// wideWindowEndNs is a fixed unix-nanos bound far beyond logWindowLookback from
// the epoch: ?start=1&end=<this> names a window of years that
// resolveSearchWindow must narrow to its most recent logWindowLookback
// (CWE-400). A fixed value keeps the expected start exact.
const wideWindowEndNs = int64(1_800_000_000_000_000_000)

// searchTraceTree is a terminal 5-second trace: its own log window is
// [searchTraceStart, searchTraceStart+5s].
func searchTraceTree() *domain.TraceInfo {
	child := &domain.SpanNode{
		SpanID:     "child",
		Name:       "child",
		Status:     "success",
		StartTime:  searchTraceStart.Add(2 * time.Second),
		Duration:   time.Second,
		DurationMS: 1000,
		Children:   []*domain.SpanNode{},
	}
	root := &domain.SpanNode{
		SpanID:     "root",
		Name:       "root",
		Status:     "success",
		StartTime:  searchTraceStart,
		Duration:   5 * time.Second,
		DurationMS: 5000,
		Children:   []*domain.SpanNode{child},
	}
	return &domain.TraceInfo{
		TraceID:    "trace-1",
		RootSpan:   root,
		Status:     "success",
		StartTime:  searchTraceStart,
		Duration:   5 * time.Second,
		DurationMS: 5000,
	}
}

func TestHandleTracesSearch(t *testing.T) {
	env := newTestEnv(t)
	bearer := env.loginAsAdmin(t)

	tests := []struct {
		name              string
		query             string
		trace             *domain.TraceInfo
		traceErr          error
		meta              *domain.TraceMeta
		repoPage          domain.LogSearchPage
		repoErr           error
		wantCode          int
		wantCalls         int
		wantSpanID        []string
		wantLimit         int
		wantNext          int64
		wantIncludeCounts bool
		wantVerbose       bool
		wantCounts        map[string]int64
		wantScan          domain.LogSearchScan
		// wanted log window; nil wantStart means the trace's own start and nil
		// wantEnd the trace's own end (start + 5s). wantEndNow asserts end ≈ now.
		wantStart  *time.Time
		wantEnd    *time.Time
		wantEndNow bool
		wantNoCall bool
	}{
		{
			name:  "whole trace passthrough",
			query: "?q=error",
			trace: searchTraceTree(),
			repoPage: domain.LogSearchPage{
				Entries: []domain.LogEntry{{Line: "an error"}},
				Next:    42,
				Counts:  map[string]int64{"child": 1},
				Scan:    domain.LogSearchScan{Scanned: 1200, Reason: domain.LogSearchReasonScanBudget},
			},
			wantCode:          http.StatusOK,
			wantCalls:         1,
			wantSpanID:        []string{"root", "child"},
			wantLimit:         defaultTraceSearchLimit,
			wantNext:          42,
			wantIncludeCounts: true,
			wantCounts:        map[string]int64{"child": 1},
			wantScan:          domain.LogSearchScan{Scanned: 1200, Reason: domain.LogSearchReasonScanBudget},
		},
		{
			name:              "cursor page omits counts",
			query:             "?q=error&cursor=123",
			trace:             searchTraceTree(),
			repoPage:          domain.LogSearchPage{Entries: []domain.LogEntry{{Line: "an error"}}},
			wantCode:          http.StatusOK,
			wantCalls:         1,
			wantSpanID:        []string{"root", "child"},
			wantLimit:         defaultTraceSearchLimit,
			wantIncludeCounts: false,
		},
		{
			name:              "scoped span resolves descendants",
			query:             "?span_id=root",
			trace:             searchTraceTree(),
			repoPage:          domain.LogSearchPage{Scan: domain.LogSearchScan{Scanned: 3, Complete: true}},
			wantCode:          http.StatusOK,
			wantCalls:         1,
			wantSpanID:        []string{"root", "child"}, // root focus = all non-internal spans
			wantIncludeCounts: true,
			wantScan:          domain.LogSearchScan{Scanned: 3, Complete: true},
		},
		{
			name:              "scoped child span",
			query:             "?span_id=child",
			trace:             searchTraceTree(),
			repoPage:          domain.LogSearchPage{},
			wantCode:          http.StatusOK,
			wantCalls:         1,
			wantSpanID:        []string{"child"},
			wantIncludeCounts: true,
		},
		{
			name:              "verbose=1 includes verbose records",
			query:             "?verbose=1",
			trace:             searchTraceTree(),
			repoPage:          domain.LogSearchPage{},
			wantCode:          http.StatusOK,
			wantCalls:         1,
			wantSpanID:        []string{"root", "child"},
			wantIncludeCounts: true,
			wantVerbose:       true,
		},
		{
			name:              "verbose=true includes verbose records",
			query:             "?verbose=true",
			trace:             searchTraceTree(),
			repoPage:          domain.LogSearchPage{},
			wantCode:          http.StatusOK,
			wantCalls:         1,
			wantSpanID:        []string{"root", "child"},
			wantIncludeCounts: true,
			wantVerbose:       true,
		},
		{
			name:              "verbose absent hides verbose records",
			query:             "?q=x",
			trace:             searchTraceTree(),
			repoPage:          domain.LogSearchPage{},
			wantCode:          http.StatusOK,
			wantCalls:         1,
			wantSpanID:        []string{"root", "child"},
			wantIncludeCounts: true,
		},
		{
			name:              "verbose garbage hides verbose records",
			query:             "?verbose=maybe",
			trace:             searchTraceTree(),
			repoPage:          domain.LogSearchPage{},
			wantCode:          http.StatusOK,
			wantCalls:         1,
			wantSpanID:        []string{"root", "child"},
			wantIncludeCounts: true,
		},
		{
			name:      "unknown span",
			query:     "?span_id=nope",
			trace:     searchTraceTree(),
			wantCode:  http.StatusNotFound,
			wantCalls: 0,
		},
		{
			name:      "trace not found",
			query:     "?span_id=child",
			traceErr:  domain.ErrNotFound,
			wantCode:  http.StatusNotFound,
			wantCalls: 0,
		},
		{
			// No unfiltered fallback: without the tree the panel cannot attribute
			// logs, and returning them is the leak being fixed.
			name:      "trace not found without span_id",
			query:     "",
			traceErr:  domain.ErrNotFound,
			wantCode:  http.StatusNotFound,
			wantCalls: 0,
		},
		{
			// An upstream failure is not a missing trace: the panel must surface
			// an honest error, never a blanket "no steps" 404.
			name:      "trace backend timeout maps to 504",
			query:     "?span_id=child",
			traceErr:  fmt.Errorf("%w: tempo slow", domain.ErrTraceQueryTimeout),
			wantCode:  http.StatusGatewayTimeout,
			wantCalls: 0,
		},
		{
			name:      "trace backend unavailable maps to 502",
			query:     "?span_id=child",
			traceErr:  fmt.Errorf("%w: tempo 500", domain.ErrTraceUpstreamUnavailable),
			wantCode:  http.StatusBadGateway,
			wantCalls: 0,
		},
		{
			name:      "invalid mode",
			query:     "?mode=fuzzy",
			trace:     searchTraceTree(),
			wantCode:  http.StatusBadRequest,
			wantCalls: 0,
		},
		{
			name:      "invalid cursor",
			query:     "?cursor=abc",
			trace:     searchTraceTree(),
			wantCode:  http.StatusBadRequest,
			wantCalls: 0,
		},
		{
			name:      "negative cursor",
			query:     "?cursor=-1",
			trace:     searchTraceTree(),
			wantCode:  http.StatusBadRequest,
			wantCalls: 0,
		},
		{
			name:              "invalid regex",
			query:             "?mode=regex&q=%28%5B",
			trace:             searchTraceTree(),
			repoErr:           fmt.Errorf("%w: bad", domain.ErrInvalidRegex),
			wantCode:          http.StatusBadRequest,
			wantCalls:         1,
			wantSpanID:        []string{"root", "child"},
			wantIncludeCounts: true,
		},
		{
			name:              "backend error",
			query:             "?q=x",
			trace:             searchTraceTree(),
			repoErr:           errors.New("loki down"),
			wantCode:          http.StatusBadGateway,
			wantCalls:         1,
			wantSpanID:        []string{"root", "child"},
			wantIncludeCounts: true,
		},
		{
			name:              "limit clamp",
			query:             "?limit=99999",
			trace:             searchTraceTree(),
			repoPage:          domain.LogSearchPage{},
			wantCode:          http.StatusOK,
			wantCalls:         1,
			wantSpanID:        []string{"root", "child"},
			wantLimit:         maxTraceSearchLimit,
			wantIncludeCounts: true,
		},
		{
			name:              "limit default on garbage",
			query:             "?limit=abc",
			trace:             searchTraceTree(),
			repoPage:          domain.LogSearchPage{},
			wantCode:          http.StatusOK,
			wantCalls:         1,
			wantSpanID:        []string{"root", "child"},
			wantLimit:         defaultTraceSearchLimit,
			wantIncludeCounts: true,
		},
		{
			// ADR-068: the default window is the trace's own, not [now-24h, now].
			name:              "default window is the trace window",
			query:             "?q=error",
			trace:             searchTraceTree(),
			repoPage:          domain.LogSearchPage{},
			wantCode:          http.StatusOK,
			wantCalls:         1,
			wantSpanID:        []string{"root", "child"},
			wantLimit:         defaultTraceSearchLimit,
			wantIncludeCounts: true,
		},
		{
			name:  "meta duration widens the trace window",
			query: "",
			trace: func() *domain.TraceInfo {
				tr := searchTraceTree()
				tr.Duration = 0
				tr.DurationMS = 0
				tr.RootSpan.Duration = 0
				tr.RootSpan.DurationMS = 0
				tr.RootSpan.Children = []*domain.SpanNode{}
				return tr
			}(),
			meta:              &domain.TraceMeta{Status: "success", DurationMS: 30000},
			repoPage:          domain.LogSearchPage{},
			wantCode:          http.StatusOK,
			wantCalls:         1,
			wantSpanID:        []string{"root"},
			wantIncludeCounts: true,
			wantEnd:           timePtr(searchTraceStart.Add(30 * time.Second)),
		},
		{
			name:  "running trace window ends at now",
			query: "",
			trace: func() *domain.TraceInfo {
				tr := searchTraceTree()
				tr.Status = "running"
				tr.Duration = 0
				tr.DurationMS = 0
				return tr
			}(),
			repoPage:          domain.LogSearchPage{},
			wantCode:          http.StatusOK,
			wantCalls:         1,
			wantSpanID:        []string{"root", "child"},
			wantIncludeCounts: true,
			wantEndNow:        true,
		},
		{
			name:              "explicit start and end override the trace window",
			query:             "?start=111&end=222",
			trace:             searchTraceTree(),
			repoPage:          domain.LogSearchPage{},
			wantCode:          http.StatusOK,
			wantCalls:         1,
			wantSpanID:        []string{"root", "child"},
			wantIncludeCounts: true,
			wantStart:         timePtr(time.Unix(0, 111)),
			wantEnd:           timePtr(time.Unix(0, 222)),
		},
		{
			// CWE-400: a window of years is narrowed to its most recent
			// logWindowLookback before it reaches the repository, which slices
			// the span into upstream calls.
			name:              "explicit window wider than the lookback is narrowed",
			query:             fmt.Sprintf("?start=1&end=%d", wideWindowEndNs),
			trace:             searchTraceTree(),
			repoPage:          domain.LogSearchPage{},
			wantCode:          http.StatusOK,
			wantCalls:         1,
			wantSpanID:        []string{"root", "child"},
			wantIncludeCounts: true,
			wantStart:         timePtr(time.Unix(0, wideWindowEndNs-int64(logWindowLookback))),
			wantEnd:           timePtr(time.Unix(0, wideWindowEndNs)),
		},
		{
			name:              "garbage start keeps the default",
			query:             "?start=abc",
			trace:             searchTraceTree(),
			repoPage:          domain.LogSearchPage{},
			wantCode:          http.StatusOK,
			wantCalls:         1,
			wantSpanID:        []string{"root", "child"},
			wantIncludeCounts: true,
		},
		{
			name:              "query timeout maps to 504",
			query:             "?q=x",
			trace:             searchTraceTree(),
			repoErr:           fmt.Errorf("%w: loki slow", domain.ErrLogQueryTimeout),
			wantCode:          http.StatusGatewayTimeout,
			wantCalls:         1,
			wantSpanID:        []string{"root", "child"},
			wantIncludeCounts: true,
		},
		{
			name:              "upstream unavailable maps to 502",
			query:             "?q=x",
			trace:             searchTraceTree(),
			repoErr:           fmt.Errorf("%w: loki 500", domain.ErrLogUpstreamUnavailable),
			wantCode:          http.StatusBadGateway,
			wantCalls:         1,
			wantSpanID:        []string{"root", "child"},
			wantIncludeCounts: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo := &stubLogRepo{page: tc.repoPage, err: tc.repoErr}
			env.server.logs = repo
			env.server.traces = &stubTraceRepo{trace: tc.trace, err: tc.traceErr}
			env.server.traceMeta = &stubTraceMetaRepo{meta: tc.meta}
			e := newSearchEngine(env.server)

			resp := ut.PerformRequest(e, "GET", "/api/v1/traces/trace-1/search"+tc.query, nil,
				ut.Header{Key: "Authorization", Value: bearer})
			if got := resp.Result().StatusCode(); got != tc.wantCode {
				t.Fatalf("status = %d, want %d (body=%s)", got, tc.wantCode, resp.Result().Body())
			}
			if repo.calls != tc.wantCalls {
				t.Fatalf("repo calls = %d, want %d", repo.calls, tc.wantCalls)
			}
			if tc.wantCalls == 0 {
				return
			}
			if tc.wantLimit != 0 && repo.lastReq.Limit != tc.wantLimit {
				t.Fatalf("limit = %d, want %d", repo.lastReq.Limit, tc.wantLimit)
			}
			if repo.lastReq.IncludeCounts != tc.wantIncludeCounts {
				t.Fatalf("includeCounts = %v, want %v", repo.lastReq.IncludeCounts, tc.wantIncludeCounts)
			}
			if repo.lastReq.IncludeVerbose != tc.wantVerbose {
				t.Fatalf("includeVerbose = %v, want %v", repo.lastReq.IncludeVerbose, tc.wantVerbose)
			}
			if len(repo.lastReq.SpanIDs) != len(tc.wantSpanID) {
				t.Fatalf("spanIDs = %v, want %v", repo.lastReq.SpanIDs, tc.wantSpanID)
			}
			for i := range repo.lastReq.SpanIDs {
				if repo.lastReq.SpanIDs[i] != tc.wantSpanID[i] {
					t.Fatalf("spanIDs = %v, want %v", repo.lastReq.SpanIDs, tc.wantSpanID)
				}
			}
			// ADR-068: the window is the trace's own unless an explicit
			// ?start=/?end= param overrides it, per side.
			wantStart := searchTraceStart
			if tc.wantStart != nil {
				wantStart = *tc.wantStart
			}
			if !repo.lastReq.Start.Equal(wantStart) {
				t.Fatalf("window start = %s, want %s", repo.lastReq.Start, wantStart)
			}
			switch {
			case tc.wantEndNow:
				if drift := time.Since(repo.lastReq.End); drift > 5*time.Second || drift < -5*time.Second {
					t.Fatalf("window end = %s, want ~now (drift %s)", repo.lastReq.End, drift)
				}
			default:
				wantEnd := searchTraceStart.Add(5 * time.Second)
				if tc.wantEnd != nil {
					wantEnd = *tc.wantEnd
				}
				if !repo.lastReq.End.Equal(wantEnd) {
					t.Fatalf("window end = %s, want %s", repo.lastReq.End, wantEnd)
				}
			}
			if tc.wantCode != http.StatusOK {
				return
			}
			var page domain.LogSearchPage
			if err := json.Unmarshal(resp.Result().Body(), &page); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if page.Next != tc.wantNext {
				t.Fatalf("next = %d, want %d", page.Next, tc.wantNext)
			}
			if len(page.Counts) != len(tc.wantCounts) {
				t.Fatalf("counts = %v, want %v", page.Counts, tc.wantCounts)
			}
			for spanID, want := range tc.wantCounts {
				if page.Counts[spanID] != want {
					t.Fatalf("counts[%q] = %d, want %d", spanID, page.Counts[spanID], want)
				}
			}
			// The scan verdict always rides the response, complete or not.
			if page.Scan != tc.wantScan {
				t.Fatalf("scan = %+v, want %+v", page.Scan, tc.wantScan)
			}
			if !strings.Contains(string(resp.Result().Body()), `"scan"`) {
				t.Fatalf("body = %s, want a scan object", resp.Result().Body())
			}
		})
	}
}

// TestHandleTracesSearchScanJSON pins the wire shape of the scan verdict: the
// counts-honesty contract the UI reads is serialized under "scan", and the
// reason is omitted when the scan covered the whole window.
func TestHandleTracesSearchScanJSON(t *testing.T) {
	env := newTestEnv(t)
	bearer := env.loginAsAdmin(t)

	tests := []struct {
		name     string
		scan     domain.LogSearchScan
		wantBody string
	}{
		{
			name:     "incomplete scan carries its reason",
			scan:     domain.LogSearchScan{Scanned: 5000, Reason: domain.LogSearchReasonScanBudget},
			wantBody: `"scan":{"scanned":5000,"complete":false,"reason":"scan_budget"}`,
		},
		{
			name:     "complete scan omits the reason",
			scan:     domain.LogSearchScan{Scanned: 12, Complete: true},
			wantBody: `"scan":{"scanned":12,"complete":true}`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env.server.logs = &stubLogRepo{page: domain.LogSearchPage{Entries: []domain.LogEntry{}, Scan: tc.scan}}
			env.server.traces = &stubTraceRepo{trace: searchTraceTree()}
			env.server.traceMeta = &stubTraceMetaRepo{}
			e := newSearchEngine(env.server)

			resp := ut.PerformRequest(e, "GET", "/api/v1/traces/trace-1/search?q=error", nil,
				ut.Header{Key: "Authorization", Value: bearer})
			if got := resp.Result().StatusCode(); got != http.StatusOK {
				t.Fatalf("status = %d, want 200 (body=%s)", got, resp.Result().Body())
			}
			if body := string(resp.Result().Body()); !strings.Contains(body, tc.wantBody) {
				t.Fatalf("body = %s, want it to contain %s", body, tc.wantBody)
			}
		})
	}
}

func TestHandleTracesSearchAuthGate(t *testing.T) {
	env := newTestEnv(t)
	env.server.logs = &stubLogRepo{}
	env.server.traces = &stubTraceRepo{trace: searchTraceTree()}
	e := newSearchEngine(env.server)

	resp := ut.PerformRequest(e, "GET", "/api/v1/traces/trace-1/search", nil)
	if got := resp.Result().StatusCode(); got != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", got)
	}
}

func TestClampSearchLimit(t *testing.T) {
	tests := []struct {
		raw  string
		want int
	}{
		{"", defaultTraceSearchLimit},
		{"abc", defaultTraceSearchLimit},
		{"0", defaultTraceSearchLimit},
		{"-5", defaultTraceSearchLimit},
		{"10", 10},
		{"2000", maxTraceSearchLimit},
		{"99999", maxTraceSearchLimit},
	}
	for _, tc := range tests {
		if got := clampSearchLimit(tc.raw); got != tc.want {
			t.Fatalf("clampSearchLimit(%q) = %d, want %d", tc.raw, got, tc.want)
		}
	}
}

func TestParseSearchCursor(t *testing.T) {
	if got, err := parseSearchCursor(""); err != nil || got != 0 {
		t.Fatalf("empty cursor = (%d, %v), want (0, nil)", got, err)
	}
	if got, err := parseSearchCursor("123"); err != nil || got != 123 {
		t.Fatalf("cursor = (%d, %v), want (123, nil)", got, err)
	}
	if _, err := parseSearchCursor("abc"); err == nil {
		t.Fatal("expected error for non-integer cursor")
	}
	if _, err := parseSearchCursor("-1"); err == nil {
		t.Fatal("expected error for negative cursor")
	}
}

// TestParseBoolParam pins the ?verbose= truthy vocabulary.
func TestParseBoolParam(t *testing.T) {
	tests := []struct {
		raw  string
		want bool
	}{
		{"", false},
		{"1", true},
		{"true", true},
		{"TRUE", true},
		{" true ", true},
		{"yes", true},
		{"on", true},
		{"Yes", true},
		{"0", false},
		{"false", false},
		{"maybe", false},
		{"no", false},
	}
	for _, tc := range tests {
		if got := parseBoolParam(tc.raw); got != tc.want {
			t.Fatalf("parseBoolParam(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
}

// timePtr returns a pointer to t (table-driven expectation helper).
func timePtr(t time.Time) *time.Time { return &t }
