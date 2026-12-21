package repository

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

const testTraceID = "abcdef0123456789abcdef0123456789"

// TestSpanTreeReconstructorStatusMapping pins the upstream error vocabulary:
// only Tempo's own 404 is a missing trace; every other non-2xx is an
// unavailable backend, and a decode failure stays a generic error.
func TestSpanTreeReconstructorStatusMapping(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		body       string
		wantErr    error
		wantErrStr string
	}{
		{name: "tempo 404 is not found", status: http.StatusNotFound, wantErr: domain.ErrNotFound},
		{name: "tempo 500 is upstream unavailable", status: http.StatusInternalServerError, body: "response larger than the max", wantErr: domain.ErrTraceUpstreamUnavailable},
		{name: "tempo 503 is upstream unavailable", status: http.StatusServiceUnavailable, wantErr: domain.ErrTraceUpstreamUnavailable},
		{name: "tempo 200 with valid body reconstructs", status: http.StatusOK, body: `{"batches":[]}`},
		{name: "tempo 200 with garbage body is a decode error", status: http.StatusOK, body: `not json`, wantErrStr: "decode tempo response"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			r := NewSpanTreeReconstructor(srv.URL)
			trace, err := r.GetTrace(context.Background(), testTraceID)
			switch {
			case tc.wantErr != nil:
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want errors.Is(_, %v)", err, tc.wantErr)
				}
				if trace != nil {
					t.Fatalf("trace = %v, want nil on error", trace)
				}
			case tc.wantErrStr != "":
				if err == nil || !strings.Contains(err.Error(), tc.wantErrStr) {
					t.Fatalf("err = %v, want containing %q", err, tc.wantErrStr)
				}
			default:
				if err != nil {
					t.Fatalf("unexpected err: %v", err)
				}
				if trace == nil || trace.TraceID != testTraceID {
					t.Fatalf("trace = %+v, want TraceID %s", trace, testTraceID)
				}
			}
		})
	}
}

// TestSpanTreeReconstructorTimeout pins the timeout mapping: a backend that
// does not answer within the caller's deadline wraps ErrTraceQueryTimeout.
func TestSpanTreeReconstructorTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(500 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"batches":[]}`))
	}))
	defer srv.Close()

	r := NewSpanTreeReconstructor(srv.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	// fetchTrace is exercised directly: GetTrace detaches the caller's
	// deadline from the shared flight (bounded by the client timeout instead).
	_, err := r.fetchTrace(ctx, testTraceID)
	if !errors.Is(err, domain.ErrTraceQueryTimeout) {
		t.Fatalf("err = %v, want errors.Is(_, ErrTraceQueryTimeout)", err)
	}
}

// TestSpanTreeReconstructorUnreachable pins the network-failure mapping: a
// dial error wraps ErrTraceUpstreamUnavailable, not a not-found.
func TestSpanTreeReconstructorUnreachable(t *testing.T) {
	// A listener that is closed immediately refuses connections.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close()

	r := NewSpanTreeReconstructor(url)
	_, err := r.GetTrace(context.Background(), testTraceID)
	if !errors.Is(err, domain.ErrTraceUpstreamUnavailable) {
		t.Fatalf("err = %v, want errors.Is(_, ErrTraceUpstreamUnavailable)", err)
	}
}

// TestSpanTreeReconstructorInvalidID proves a malformed trace ID never reaches
// the backend.
func TestSpanTreeReconstructorInvalidID(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	r := NewSpanTreeReconstructor(srv.URL)
	_, err := r.GetTrace(context.Background(), "not-a-trace-id")
	if !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("err = %v, want errors.Is(_, ErrValidation)", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("backend hits = %d, want 0", hits.Load())
	}
}

// TestSpanTreeReconstructorSingleflight proves concurrent callers for the same
// trace share ONE backend query: the UI polls detail + search together and a
// large trace response is expensive for Tempo to assemble.
func TestSpanTreeReconstructorSingleflight(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		time.Sleep(200 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"batches":[]}`))
	}))
	defer srv.Close()

	r := NewSpanTreeReconstructor(srv.URL)

	const callers = 5
	start := make(chan struct{})
	errs := make([]error, callers)
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, errs[i] = r.GetTrace(context.Background(), testTraceID)
		}(i)
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d: unexpected err: %v", i, err)
		}
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("backend hits = %d, want 1 (concurrent callers must share one flight)", got)
	}
}

// TestSpanTreeReconstructorDistinctTraces proves the flight is keyed per trace
// ID: different traces never share a query.
func TestSpanTreeReconstructorDistinctTraces(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"batches":[]}`))
	}))
	defer srv.Close()

	r := NewSpanTreeReconstructor(srv.URL)
	other := "abcdef0123456789abcdef0123456780"
	if _, err := r.GetTrace(context.Background(), testTraceID); err != nil {
		t.Fatalf("first: %v", err)
	}
	if _, err := r.GetTrace(context.Background(), other); err != nil {
		t.Fatalf("second: %v", err)
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("backend hits = %d, want 2 (one per distinct trace)", got)
	}
}

// stubTraceMeta is a TraceMetaRepository that only answers Get, which is the one
// method the read-path cache consults.
type stubTraceMeta struct {
	domain.TraceMetaRepository
	status string
	err    error
	gets   atomic.Int32
}

func (s *stubTraceMeta) Get(context.Context, string) (*domain.TraceMeta, error) {
	s.gets.Add(1)
	if s.err != nil {
		return nil, s.err
	}
	return &domain.TraceMeta{TraceID: testTraceID, Status: s.status}, nil
}

// traceFixtureJSON renders a minimal Tempo payload with one root span and one
// child, so cache and clone tests have a mutable tree to work with.
func traceFixtureJSON() string {
	return `{"batches":[{"scopeSpans":[{"spans":[
		{"traceId":"` + testTraceID + `","spanId":"root000000000001","name":"ci export --path out",
		 "startTimeUnixNano":"1700000000000000000","endTimeUnixNano":"1700000002000000000",
		 "status":{"code":"STATUS_CODE_OK"},
		 "attributes":[{"key":"dagger.io/engine.version","value":{"stringValue":"v1.0.0-beta.30"}},
		               {"key":"process.command_args","value":{"arrayValue":{"values":[{"stringValue":"true"}]}}}]},
		{"traceId":"` + testTraceID + `","spanId":"child00000000001","parentSpanId":"root000000000001",
		 "name":"exec go build","startTimeUnixNano":"1700000000100000000","endTimeUnixNano":"1700000001900000000",
		 "status":{"code":"STATUS_CODE_ERROR"},
		 "attributes":[{"key":"dagger.io/exec.env","value":{"stringValue":"GOFLAGS=-mod=mod"}},
		               {"key":"dagger.io/exec.cwd","value":{"stringValue":"/src"}}],
		 "events":[{"name":"Container exited","timeUnixNano":"1700000001900000000",
		            "attributes":[{"key":"exit.code","value":{"intValue":"1"}}]}]}
	]}]}]}`
}

// newFixtureServer serves the fixture payload and counts hits.
func newFixtureServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(traceFixtureJSON()))
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// TestSpanTreeReconstructorCachesTerminalTrace proves a finished trace is
// fetched and reconstructed ONCE, then served from the immutable template.
func TestSpanTreeReconstructorCachesTerminalTrace(t *testing.T) {
	for _, status := range []string{"success", "failed", "canceled"} {
		t.Run(status, func(t *testing.T) {
			srv, hits := newFixtureServer(t)
			r := NewSpanTreeReconstructor(srv.URL)
			r.SetTraceMeta(&stubTraceMeta{status: status})

			for i := 0; i < 5; i++ {
				info, err := r.GetTrace(context.Background(), testTraceID)
				if err != nil {
					t.Fatalf("call %d: %v", i, err)
				}
				if info.RootSpan == nil || info.RootSpan.SpanID != "root000000000001" {
					t.Fatalf("call %d: unexpected root %+v", i, info.RootSpan)
				}
			}
			if got := hits.Load(); got != 1 {
				t.Fatalf("backend hits = %d, want 1 (terminal trace must be cached)", got)
			}
		})
	}
}

// TestSpanTreeReconstructorNeverCachesNonTerminal pins the terminal-status
// contract: "" and "running" (and an absent or failing meta repository) are NOT
// terminal, so every call refetches.
func TestSpanTreeReconstructorNeverCachesNonTerminal(t *testing.T) {
	cases := []struct {
		name    string
		meta    domain.TraceMetaRepository
		wantGet int32
	}{
		{name: "empty status", meta: &stubTraceMeta{status: ""}},
		{name: "running", meta: &stubTraceMeta{status: "running"}},
		{name: "unknown status", meta: &stubTraceMeta{status: "queued"}},
		{name: "meta error", meta: &stubTraceMeta{err: errors.New("raft unavailable")}},
		{name: "nil meta", meta: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, hits := newFixtureServer(t)
			r := NewSpanTreeReconstructor(srv.URL)
			if tc.meta != nil {
				r.SetTraceMeta(tc.meta)
			}
			for i := 0; i < 3; i++ {
				if _, err := r.GetTrace(context.Background(), testTraceID); err != nil {
					t.Fatalf("call %d: %v", i, err)
				}
			}
			if got := hits.Load(); got != 3 {
				t.Fatalf("backend hits = %d, want 3 (non-terminal traces are never cached)", got)
			}
		})
	}
}

// TestSpanTreeReconstructorCallerMutationsAreIsolated proves the cache serves
// immutable templates: the trace detail handler mutates its result (DeriveExec
// and FinalizeSpanStatuses write the tree), and that must stay invisible to
// every other caller.
func TestSpanTreeReconstructorCallerMutationsAreIsolated(t *testing.T) {
	srv, _ := newFixtureServer(t)
	r := NewSpanTreeReconstructor(srv.URL)
	r.SetTraceMeta(&stubTraceMeta{status: "success"})

	first, err := r.GetTrace(context.Background(), testTraceID)
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	// Simulate the detail handler: mutate attributes, children, events and the
	// derived exec/test view-models of its own copy.
	first.Status = "mutated"
	first.RootSpan.Name = "mutated"
	first.RootSpan.Attributes["new.key"] = "leak"
	first.RootSpan.Attributes["process.command_args"] = "leak"
	first.RootSpan.Children[0].Attributes["dagger.io/exec.cwd"] = "leak"
	first.RootSpan.Children[0].Events[0].Attributes["exit.code"] = "99"
	exit := 42
	first.RootSpan.Children[0].Exec = &domain.ExecInfo{Command: "leak", ExitCode: &exit}
	first.RootSpan.Children[0].Children = append(first.RootSpan.Children[0].Children, &domain.SpanNode{SpanID: "leak"})
	first.Tests = append(first.Tests, domain.TestResult{Name: "leak"})

	second, err := r.GetTrace(context.Background(), testTraceID)
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	if second.Status != "success" {
		t.Fatalf("status = %q, want the cached template's success", second.Status)
	}
	if second.RootSpan.Name != "ci export --path out" {
		t.Fatalf("root name = %q, want the original", second.RootSpan.Name)
	}
	if _, ok := second.RootSpan.Attributes["new.key"]; ok {
		t.Fatal("attribute mutation leaked into the cached template")
	}
	if got := second.RootSpan.Attributes["process.command_args"]; got != `["true"]` {
		t.Fatalf("process.command_args = %q, want the original JSON array", got)
	}
	child := second.RootSpan.Children[0]
	if child.Attributes["dagger.io/exec.cwd"] != "/src" {
		t.Fatalf("child cwd = %q, mutated template", child.Attributes["dagger.io/exec.cwd"])
	}
	if child.Events[0].Attributes["exit.code"] != "1" {
		t.Fatalf("child exit.code = %q, mutated template", child.Events[0].Attributes["exit.code"])
	}
	if child.Exec != nil {
		t.Fatalf("child exec = %+v, want nil (mutation leaked)", child.Exec)
	}
	if len(child.Children) != 0 {
		t.Fatalf("child gained %d children from another caller", len(child.Children))
	}
	if len(second.Tests) != 0 {
		t.Fatalf("tests = %v, want none (mutation leaked)", second.Tests)
	}
}

// TestTraceTemplateCacheLRUBudget proves the cache is budgeted in BYTES and
// evicts least-recently-used entries, never exceeding its budget. The budget
// is derived from the estimator itself (not from hand-measured byte
// constants), so the test keeps testing the LRU+budget invariant as the
// estimator's internals evolve.
func TestTraceTemplateCacheLRUBudget(t *testing.T) {
	mk := func(id string, pad int) *domain.TraceInfo {
		return &domain.TraceInfo{TraceID: id, RootSpan: &domain.SpanNode{
			SpanID:     "s",
			Attributes: map[string]string{"pad." + id: strings.Repeat("x", pad)},
		}}
	}
	// The budget fits a and c exactly (pad sizes keep the estimates distinct),
	// so after the LRU touch pattern below b must be evicted while a and c
	// both stay cached.
	a, b, c := mk("a", 0), mk("b", 0), mk("c", 4096)
	budget := estimateTraceBytes(a) + estimateTraceBytes(c)
	cache := newTraceTemplateCache(budget)
	if estimateTraceBytes(b) >= budget {
		t.Fatalf("test bug: b (%d bytes) does not fit next to a+c in budget %d", estimateTraceBytes(b), budget)
	}

	cache.put("a", a)
	cache.put("b", b)
	if _, ok := cache.get("a"); !ok { // a becomes most recently used
		t.Fatal("a should be cached")
	}
	cache.put("c", c)
	if _, ok := cache.get("b"); ok {
		t.Fatal("b should have been evicted as least recently used")
	}
	if _, ok := cache.get("a"); !ok {
		t.Fatal("a should still be cached")
	}
	if _, ok := cache.get("c"); !ok {
		t.Fatal("c should be cached")
	}
	if cache.used > cache.budget {
		t.Fatalf("cache used %d bytes > budget %d", cache.used, cache.budget)
	}
	// The invariant after every operation: the cached entries' estimated
	// sizes never exceed the budget.
	if estimateTraceBytes(a)+estimateTraceBytes(c) > budget {
		t.Fatalf("cached entries exceed budget: %d > %d", estimateTraceBytes(a)+estimateTraceBytes(c), budget)
	}
	// A template larger than the whole budget is never stored.
	huge := mk("huge", 10*int(budget))
	if estimateTraceBytes(huge) <= budget {
		t.Fatalf("test bug: huge template (%d bytes) must exceed budget %d", estimateTraceBytes(huge), budget)
	}
	cache.put("huge", huge)
	if _, ok := cache.get("huge"); ok {
		t.Fatal("a template larger than the budget must not be cached")
	}
	if cache.used > cache.budget {
		t.Fatalf("cache used %d bytes > budget %d after refused put", cache.used, cache.budget)
	}
}

// TestExtractSpansEnforcesCaps proves the caps refuse oversized traces honestly
// instead of decoding them into the heap.
func TestExtractSpansEnforcesCaps(t *testing.T) {
	t.Run("too many spans", func(t *testing.T) {
		payload := &tempoTrace{}
		batch := tempoBatch{}
		scope := tempoScopeSpans{}
		for i := 0; i <= maxTraceSpans; i++ {
			scope.Spans = append(scope.Spans, tempoSpan{SpanID: strconv.Itoa(i)})
		}
		batch.ScopeSpans = append(batch.ScopeSpans, scope)
		payload.Batches = append(payload.Batches, batch)
		_, err := extractSpans(payload)
		if !errors.Is(err, domain.ErrTraceTooLarge) {
			t.Fatalf("err = %v, want ErrTraceTooLarge", err)
		}
	})
	t.Run("too many attributes", func(t *testing.T) {
		span := tempoSpan{SpanID: "s"}
		for i := 0; i <= maxSpanAttributes; i++ {
			span.Attributes = append(span.Attributes, tempoKeyValue{Key: fmt.Sprintf("k%d", i)})
		}
		payload := &tempoTrace{Batches: []tempoBatch{{ScopeSpans: []tempoScopeSpans{{Spans: []tempoSpan{span}}}}}}
		_, err := extractSpans(payload)
		if !errors.Is(err, domain.ErrTraceTooLarge) {
			t.Fatalf("err = %v, want ErrTraceTooLarge", err)
		}
	})
}

// TestSpanTreeReconstructorResponseCap proves an oversized Tempo response is
// refused before decoding.
func TestSpanTreeReconstructorResponseCap(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		chunk := strings.Repeat("x", 1<<20)
		for i := 0; i < (maxTraceResponseBytes/(1<<20))+1; i++ {
			if _, err := w.Write([]byte(chunk)); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	r := NewSpanTreeReconstructor(srv.URL)
	_, err := r.GetTrace(context.Background(), testTraceID)
	if !errors.Is(err, domain.ErrTraceTooLarge) {
		t.Fatalf("err = %v, want ErrTraceTooLarge", err)
	}
}

// TestWeightedLimiterBounds proves the limiter admits at most its budget and
// that a blocked acquire honours context cancellation.
func TestWeightedLimiterBounds(t *testing.T) {
	l := newWeightedLimiter(10)
	if err := l.acquire(context.Background(), 6); err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	// A second 6-unit claim cannot fit (12 > 10) until the first is released.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := l.acquire(ctx, 6); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
	l.release(6)
	if err := l.acquire(context.Background(), 10); err != nil {
		t.Fatalf("after release: %v", err)
	}
	l.release(10)
	if l.inUse != 0 {
		t.Fatalf("inUse = %d, want 0", l.inUse)
	}
}

// TestSpanTreeReconstructorFetchWeightBound proves the read-phase bound: the
// worst-case weight is reserved BEFORE the Tempo read, so N concurrent
// distinct-trace callers cannot each hold a large body while waiting for
// decode capacity. With a limiter budget of one worst-case reservation, the
// fetches serialize: peak concurrent in-flight handlers is 1, and every
// waiting caller holds NO body at all.
func TestSpanTreeReconstructorFetchWeightBound(t *testing.T) {
	var inFlight, peak atomic.Int32
	body := strings.Repeat("y", 4<<20) // 4 MiB of padding forces a weight above 1 unit
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		cur := inFlight.Add(1)
		for {
			old := peak.Load()
			if cur <= old || peak.CompareAndSwap(old, cur) {
				break
			}
		}
		time.Sleep(80 * time.Millisecond)
		inFlight.Add(-1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"batches":[],"pad":"` + body + `"}`))
	}))
	defer srv.Close()

	r := NewSpanTreeReconstructor(srv.URL)
	// A budget of one worst-case reservation makes the bound deterministic
	// regardless of the production constant's future value.
	r.limiter = newWeightedLimiter(maxTraceResponseBytes)

	var wg sync.WaitGroup
	ids := []string{
		"abcdef0123456789abcdef0123456781",
		"abcdef0123456789abcdef0123456782",
		"abcdef0123456789abcdef0123456783",
	}
	for _, id := range ids {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			if _, err := r.GetTrace(context.Background(), id); err != nil {
				t.Errorf("GetTrace: %v", err)
			}
		}(id)
	}
	wg.Wait()
	if got := peak.Load(); got > 1 {
		t.Fatalf("peak concurrent fetches = %d, want 1 (worst-case reservation must serialise)", got)
	}
}

// TestSpanTreeReconstructorCancelPropagates proves a caller is never stranded
// past the query bound: the shared singleflight deliberately runs on a detached
// context (a poll caller giving up must not cut the flight another caller
// still needs), so the ceiling is the HTTP client timeout — mapped honestly to
// ErrTraceQueryTimeout rather than hanging the UI request.
func TestSpanTreeReconstructorCancelPropagates(t *testing.T) {
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-block:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"batches":[]}`))
	}))
	defer srv.Close()
	defer close(block)

	r := NewSpanTreeReconstructor(srv.URL)
	r.httpClient.Timeout = 150 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := r.GetTrace(ctx, testTraceID)
	if err == nil {
		t.Fatal("want an error from a cancelled query")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("cancelled lookup took %v, want a return bounded by the query timeout", elapsed)
	}
	if !errors.Is(err, domain.ErrTraceQueryTimeout) && !errors.Is(err, domain.ErrTraceUpstreamUnavailable) {
		t.Fatalf("err = %v, want a mapped upstream/timeout error", err)
	}
}

// TestCloneTraceInfoDeep proves CloneTraceInfo copies every mutable part of the
// tree (attributes, children, logs, events, exec, test, tests).
func TestCloneTraceInfoDeep(t *testing.T) {
	exit := 3
	orig := &domain.TraceInfo{
		TraceID: "t",
		Status:  "failed",
		RootSpan: &domain.SpanNode{
			SpanID:     "root",
			Name:       "root",
			Attributes: map[string]string{"a": "1"},
			Children: []*domain.SpanNode{{
				SpanID:     "child",
				Attributes: map[string]string{"b": "2"},
				Logs:       []domain.SpanLog{{Message: "log"}},
				Events:     []domain.SpanEvent{{Name: "Container exited", Attributes: map[string]string{"exit.code": "1"}}},
				Exec:       &domain.ExecInfo{Command: "go", Args: []string{"go", "build"}, Env: []domain.ExecEnvVar{{Name: "A", Value: "B"}}, ExitCode: &exit},
				Test:       &domain.TestResult{Name: "TestX"},
			}},
		},
		Tests: []domain.TestResult{{Name: "TestY"}},
	}

	clone := domain.CloneTraceInfo(orig)
	clone.RootSpan.Attributes["a"] = "mut"
	clone.RootSpan.Children[0].Attributes["b"] = "mut"
	clone.RootSpan.Children[0].Logs[0].Message = "mut"
	clone.RootSpan.Children[0].Events[0].Attributes["exit.code"] = "9"
	clone.RootSpan.Children[0].Exec.Args[0] = "mut"
	clone.RootSpan.Children[0].Exec.Env[0].Value = "mut"
	*clone.RootSpan.Children[0].Exec.ExitCode = 9
	clone.RootSpan.Children[0].Test.Name = "mut"
	clone.Tests[0].Name = "mut"
	clone.RootSpan.Children = append(clone.RootSpan.Children, &domain.SpanNode{SpanID: "extra"})

	if orig.RootSpan.Attributes["a"] != "1" {
		t.Fatal("attribute clone is shallow")
	}
	if orig.RootSpan.Children[0].Attributes["b"] != "2" {
		t.Fatal("child attribute clone is shallow")
	}
	if orig.RootSpan.Children[0].Logs[0].Message != "log" {
		t.Fatal("log clone is shallow")
	}
	if orig.RootSpan.Children[0].Events[0].Attributes["exit.code"] != "1" {
		t.Fatal("event attribute clone is shallow")
	}
	if orig.RootSpan.Children[0].Exec.Args[0] != "go" || orig.RootSpan.Children[0].Exec.Env[0].Value != "B" {
		t.Fatal("exec clone is shallow")
	}
	if *orig.RootSpan.Children[0].Exec.ExitCode != 3 {
		t.Fatal("exit code clone shares the pointer")
	}
	if orig.RootSpan.Children[0].Test.Name != "TestX" || orig.Tests[0].Name != "TestY" {
		t.Fatal("test clone is shallow")
	}
	if len(orig.RootSpan.Children) != 1 {
		t.Fatal("children slice shares its backing array")
	}
}

// fixtureSpanRecord renders one span record of the fixture trace, in the shape
// and density of the witness trace's spans: unique span ID, ~1.45 KB of
// payload per record, eleven attributes and one event, so a 56 MiB payload
// lands near the witness's 36 744 span records and stays under maxTraceSpans
// (50 000). Unique span IDs matter: the witness emits a start and a finish
// record per operation, but a fixture whose records all share one span ID
// would merge into a single node and measure nothing about the real tree.
func fixtureSpanRecord(i int) string {
	return fmt.Sprintf(`{"traceId":"%s","spanId":"%016x","name":"exec go build ./internal/pkg%d",`+
		`"startTimeUnixNano":"1700000000000000000","endTimeUnixNano":"1700000001000000000",`+
		`"status":{"code":"STATUS_CODE_OK"},"attributes":[`+
		`{"key":"dagger.io/exec.cwd","value":{"stringValue":"/src/github.com/disaster/dagger-kubernetes/internal/repository"}},`+
		`{"key":"dagger.io/exec.env","value":{"stringValue":"GOFLAGS=-mod=mod CGO_ENABLED=0 GOCACHE=/root/.cache/go-build"}},`+
		`{"key":"wcprof.op.kind","value":{"stringValue":"exec"}},`+
		`{"key":"dagger.io/ui.passthrough","value":{"boolValue":true}},`+
		`{"key":"dagger.io/cache.parts","value":{"arrayValue":{"values":[{"stringValue":"{\"part\":\"fs\"}"},{"stringValue":"{\"part\":\"metadata\"}"}]}}},`+
		`{"key":"dagger.io/exec.exitCode","value":{"intValue":"0"}},`+
		`{"key":"dagger.io/ui.encapsulated","value":{"boolValue":true}},`+
		`{"key":"dagger.io/module.name","value":{"stringValue":"github.com/disaster/dagger-kubernetes/ci"}},`+
		`{"key":"dagger.io/cache.deps","value":{"stringValue":"sha256:5f2c1e9a8b7d6c5f4e3d2c1b0a9f8e7d6c5b4a39281706f5e4d3c2b1a09f8e7d6c5b4a39281706f5e4d3c2b1a09f8e7d6c5b4a39281706f5e4d3c2b1a09f8e7d6c5b4a39"}},`+
		`{"key":"dagger.io/exec.args","value":{"arrayValue":{"values":[{"stringValue":"go"},{"stringValue":"build"},{"stringValue":"./..."}]}}},`+
		`{"key":"dagger.io/exec.attempt","value":{"intValue":"1"}},`+
		`{"key":"dagger.io/cache.structural_inputs","value":{"arrayValue":{"values":[{"stringValue":"sha256:5f2c1e9a8b7d6c5f4e3d2c1b0a9f8e7d6c5b4a39281706f5e4d3c2b1a09f8e7d"},{"stringValue":"sha256:a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f90"}]}}}],`+
		`"events":[{"name":"Container exited","timeUnixNano":"1700000001000000000",`+
		`"attributes":[{"key":"exit.code","value":{"intValue":"0"}}]}]}`,
		testTraceID, i, i)
}

// loadTraceFixture returns a Tempo by-ID payload of sizeMiB megabytes, built by
// repeating the fixture span record (unique span ID per record, parented by
// span 0 so the reconstruction forms one real tree) until the requested size
// is reached without a hand-measured per-span constant.
func loadTraceFixture(tb testing.TB, sizeMiB int) string {
	tb.Helper()
	record := fixtureSpanRecord(0)
	spans := (sizeMiB << 20) / (len(record) + 1)
	var b strings.Builder
	b.Grow(sizeMiB << 20)
	b.WriteString(`{"batches":[{"scopeSpans":[{"spans":[`)
	for i := 0; i < spans; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		if i == 0 {
			b.WriteString(record)
			continue
		}
		rec := fixtureSpanRecord(i)
		// Parent every span to span 0 so the reconstruction links a real
		// (wide) tree instead of leaving every span parentless.
		if idx := strings.Index(rec, `"name":`); idx > 0 {
			rec = rec[:idx] + fmt.Sprintf(`"parentSpanId":"%016x",`, 0) + rec[idx:]
		}
		b.WriteString(rec)
	}
	b.WriteString(`]}]}]}`)
	return b.String()
}

// BenchmarkSpanTreeReconstructorReconstruct measures the peak heap of one
// typed decode+reconstruct, so the concurrency budget can be derived from
// measured numbers rather than guessed:
//
//	N_concurrent × peak_heap + templateCacheBudget ≤ 1 Gi
//
// Sizes: 56 MiB (the witness trace's Tempo response) and 64 MiB (the
// maxTraceResponseBytes cap, i.e. the worst decode production can ever accept).
// BenchmarkSpanTreeReconstructorRefusesOversized covers the 123 MiB figure:
// production REFUSES such a response with domain.ErrTraceTooLarge before
// decoding, so a >64 MiB trace never costs heap.
//
// Run with: go test ./internal/repository -run '^$' -bench Reconstruct -benchmem
func BenchmarkSpanTreeReconstructorReconstruct(b *testing.B) {
	sizes := []struct {
		name    string
		sizeMiB int
	}{
		{name: "56MiB-witness", sizeMiB: 56},
		{name: "64MiB-cap", sizeMiB: 64},
	}
	for _, tc := range sizes {
		b.Run(tc.name, func(b *testing.B) {
			body := loadTraceFixture(b, tc.sizeMiB)
			b.SetBytes(int64(len(body)))
			b.ReportAllocs()
			b.ResetTimer()
			var liveHeap, totalAlloc uint64
			for i := 0; i < b.N; i++ {
				var before, after runtime.MemStats
				runtime.GC()
				runtime.ReadMemStats(&before)
				info, err := decodeTrace(testTraceID, []byte(body))
				if err != nil {
					b.Fatalf("decodeTrace: %v", err)
				}
				runtime.ReadMemStats(&after)
				// liveHeap is what the reconstructed tree keeps alive (the number
				// that matters for N concurrent callers); totalAlloc is the
				// cumulative allocation volume the GC has to reclaim.
				if live := after.HeapAlloc - before.HeapAlloc; live > liveHeap {
					liveHeap = live
				}
				if alloc := after.TotalAlloc - before.TotalAlloc; alloc > totalAlloc {
					totalAlloc = alloc
				}
				runtime.KeepAlive(info)
			}
			b.ReportMetric(float64(liveHeap)/(1<<20), "live_heap_MiB")
			b.ReportMetric(float64(totalAlloc)/(1<<20), "total_alloc_MiB")
			b.ReportMetric(float64(len(body))/(1<<20), "payload_MiB")
		})
	}
}

// BenchmarkSpanTreeReconstructorRefusesOversized proves the 123 MiB case: the
// response is refused by the byte cap inside the read path, before any decode,
// so the heap cost stays at the streaming buffer (io.LimitReader stops at the
// cap) instead of the ~400 MiB a decoded 123 MiB trace would need.
func BenchmarkSpanTreeReconstructorRefusesOversized(b *testing.B) {
	body := loadTraceFixture(b, 123)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/protobuf")
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	r := NewSpanTreeReconstructor(srv.URL)
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	b.ResetTimer()
	var liveHeap uint64
	for i := 0; i < b.N; i++ {
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		_, err := r.GetTrace(context.Background(), testTraceID)
		runtime.ReadMemStats(&after)
		if !errors.Is(err, domain.ErrTraceTooLarge) {
			b.Fatalf("err = %v, want ErrTraceTooLarge", err)
		}
		if live := after.HeapAlloc - before.HeapAlloc; live > liveHeap {
			liveHeap = live
		}
	}
	b.ReportMetric(float64(liveHeap)/(1<<20), "live_heap_MiB")
	b.ReportMetric(float64(len(body))/(1<<20), "payload_MiB")
}

// BenchmarkSpanTreeReconstructorGetTraceCacheHit measures the served-from-template
// path (10 concurrent readers of one cached terminal trace), which must not
// re-decode the payload.
func BenchmarkSpanTreeReconstructorGetTraceCacheHit(b *testing.B) {
	body := loadTraceFixture(b, 56)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	r := NewSpanTreeReconstructor(srv.URL)
	r.SetTraceMeta(&stubTraceMeta{status: "success"})
	if _, err := r.GetTrace(context.Background(), testTraceID); err != nil {
		b.Fatalf("warm: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := r.GetTrace(context.Background(), testTraceID); err != nil {
				b.Fatalf("GetTrace: %v", err)
			}
		}
	})
}

// TestReconstructRealWitnessFixture replays the sanitized witness payload when it
// is present on disk (TELEMETRY_WITNESS_FIXTURE=<path>), so the typed decoder is
// proven against the real 56 MB Tempo response rather than a synthetic shape.
func TestReconstructRealWitnessFixture(t *testing.T) {
	path := os.Getenv("TELEMETRY_WITNESS_FIXTURE")
	if path == "" {
		t.Skip("set TELEMETRY_WITNESS_FIXTURE to the sanitized Tempo payload to replay it")
	}
	body, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	start := time.Now()
	info, err := decodeTrace(testTraceID, body)
	if err != nil {
		t.Fatalf("decodeTrace: %v", err)
	}
	t.Logf("reconstructed %d bytes in %v: root=%q status=%s duration=%dms",
		len(body), time.Since(start), info.RootSpan.Name, info.Status, info.DurationMS)
	if info.RootSpan == nil {
		t.Fatal("no root span reconstructed")
	}
}
