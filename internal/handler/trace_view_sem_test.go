package handler

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/common/ut"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/repository"
)

// countingTraceRepo is a TraceRepository stub that tracks how many requests
// are inside GetTrace at once, so a test can prove the view semaphore bounds
// the whole detail/search path and not just the happy case.
type countingTraceRepo struct {
	trace    *domain.TraceInfo
	delay    time.Duration
	inflight atomic.Int32
	peak     atomic.Int32
}

func (r *countingTraceRepo) GetTrace(context.Context, string) (*domain.TraceInfo, error) {
	cur := r.inflight.Add(1)
	for {
		old := r.peak.Load()
		if cur <= old || r.peak.CompareAndSwap(old, cur) {
			break
		}
	}
	time.Sleep(r.delay)
	r.inflight.Add(-1)
	// The repository contract is one deep clone per caller (the production
	// SpanTreeReconstructor never shares its template): returning the shared
	// pointer would be a genuine data race once the handlers derive and
	// serialize concurrently — the race detector proved it in the first
	// version of this stub.
	return domain.CloneTraceInfo(r.trace), nil
}

// soakHexID returns a valid 32-hex-char trace ID for index i.
func soakHexID(i int) string {
	return fmt.Sprintf("abcdef0123456789abcdef01234567%02x", i)
}

// semPeakSampler samples len(sem) until stop is closed and returns the
// maximum observed occupancy. Channel len is safe to poll concurrently.
func semPeakSampler(sem chan struct{}, stop <-chan struct{}) *atomic.Int32 {
	var peak atomic.Int32
	go func() {
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				cur := int32(len(sem))
				for {
					old := peak.Load()
					if cur <= old || peak.CompareAndSwap(old, cur) {
						break
					}
				}
			}
		}
	}()
	return &peak
}

// TestTraceViewSemaphoreBoundsDetailPath proves the worst case the semaphore
// exists for: a burst of concurrent trace-detail requests can never have more
// than the permit count inside the full request path (GetTrace + DeriveExec +
// enrichment + JSON serialization), no matter how many callers pile up.
func TestTraceViewSemaphoreBoundsDetailPath(t *testing.T) {
	env := newTestEnv(t)
	// Two permits make the bound deterministic and independent of the
	// production default.
	env.server.traceViewSem = make(chan struct{}, 2)
	trace := &domain.TraceInfo{
		TraceID:  soakHexID(0),
		Status:   "success",
		RootSpan: &domain.SpanNode{SpanID: "root000000000001"},
	}
	repo := &countingTraceRepo{trace: trace, delay: 40 * time.Millisecond}
	env.server.traces = repo
	e := newAuthEngine(env.server)
	bearer := env.loginAsAdmin(t)

	const callers = 10
	stop := make(chan struct{})
	peakSem := semPeakSampler(env.server.traceViewSem, stop)

	start := make(chan struct{})
	var wg sync.WaitGroup
	codes := make([]int32, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			resp := ut.PerformRequest(e, http.MethodGet, "/api/v1/traces/"+soakHexID(0), nil,
				ut.Header{Key: "Authorization", Value: bearer})
			atomic.StoreInt32(&codes[i], int32(resp.Result().StatusCode()))
		}(i)
	}
	close(start)
	wg.Wait()
	close(stop)

	for i, code := range codes {
		if code != http.StatusOK {
			t.Fatalf("request %d: status %d, want 200", i, code)
		}
	}
	if got := repo.peak.Load(); got > 2 {
		t.Fatalf("peak concurrent GetTrace = %d, want <= 2 (permit bound)", got)
	}
	if got := peakSem.Load(); got > 2 {
		t.Fatalf("peak permits held = %d, want <= 2", got)
	}
	if repo.peak.Load() < 2 {
		t.Logf("note: peak=%d (concurrency did not actually overlap)", repo.peak.Load())
	}
}

// TestTraceViewSemaphoreBoundsSearchPath is the search-endpoint twin of the
// detail bound test: the permit covers GetTrace + DeriveExec + LevelSpanIDs
// and is released before the Loki round-trip, so the tree-retention window is
// bounded here too.
func TestTraceViewSemaphoreBoundsSearchPath(t *testing.T) {
	env := newTestEnv(t)
	env.server.traceViewSem = make(chan struct{}, 2)
	trace := &domain.TraceInfo{
		TraceID:  soakHexID(0),
		Status:   "success",
		RootSpan: &domain.SpanNode{SpanID: "root000000000001"},
	}
	repo := &countingTraceRepo{trace: trace, delay: 40 * time.Millisecond}
	env.server.traces = repo
	env.server.logs = &stubLogRepo{page: domain.LogSearchPage{}}
	e := newSearchEngine(env.server)
	bearer := env.loginAsAdmin(t)

	const callers = 10
	stop := make(chan struct{})
	peakSem := semPeakSampler(env.server.traceViewSem, stop)

	start := make(chan struct{})
	var wg sync.WaitGroup
	codes := make([]int32, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			resp := ut.PerformRequest(e, http.MethodGet, "/api/v1/traces/"+soakHexID(0)+"/search", nil,
				ut.Header{Key: "Authorization", Value: bearer})
			atomic.StoreInt32(&codes[i], int32(resp.Result().StatusCode()))
		}(i)
	}
	close(start)
	wg.Wait()
	close(stop)

	for i, code := range codes {
		if code != http.StatusOK {
			t.Fatalf("request %d: status %d, want 200", i, code)
		}
	}
	if got := repo.peak.Load(); got > 2 {
		t.Fatalf("peak concurrent GetTrace = %d, want <= 2 (permit bound)", got)
	}
	if got := peakSem.Load(); got > 2 {
		t.Fatalf("peak permits held = %d, want <= 2", got)
	}
	// The permit must be released before the (stubbed) Loki round-trip: after
	// all requests complete the semaphore is empty again.
	if got := len(env.server.traceViewSem); got != 0 {
		t.Fatalf("permits still held after completion = %d, want 0", got)
	}
}

// TestTraceViewSemaphoreSingleflightNoDeadlock proves the singleflight
// interaction the design depends on: with the permit acquired BEFORE GetTrace,
// the singleflight owner always holds a permit and the merged waiters each
// hold their own — 10 concurrent requests for the SAME slow trace complete
// with exactly one backend fetch and no deadlock, while the permit bound
// still holds.
func TestTraceViewSemaphoreSingleflightNoDeadlock(t *testing.T) {
	env := newTestEnv(t)
	env.server.traceViewSem = make(chan struct{}, 2)

	traceID := soakHexID(0)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		time.Sleep(150 * time.Millisecond) // slow Tempo: waiters pile on the flight
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(singleSpanPayload(traceID)))
	}))
	t.Cleanup(srv.Close)

	r := repository.NewSpanTreeReconstructor(srv.URL)
	// Terminal status: the first flight caches the template, so the queued
	// requests exercise the cache-hit clone path after the singleflight merge.
	r.SetTraceMeta(&stubTraceMetaRepo{meta: &domain.TraceMeta{TraceID: traceID, Status: "success"}})
	env.server.traces = r
	e := newAuthEngine(env.server)
	bearer := env.loginAsAdmin(t)

	const callers = 10
	stop := make(chan struct{})
	peakSem := semPeakSampler(env.server.traceViewSem, stop)

	start := make(chan struct{})
	var wg sync.WaitGroup
	codes := make([]int32, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			resp := ut.PerformRequest(e, http.MethodGet, "/api/v1/traces/"+traceID, nil,
				ut.Header{Key: "Authorization", Value: bearer})
			atomic.StoreInt32(&codes[i], int32(resp.Result().StatusCode()))
		}(i)
	}
	close(start)
	wg.Wait()
	close(stop)

	for i, code := range codes {
		if code != http.StatusOK {
			t.Fatalf("request %d: status %d, want 200 (no deadlock)", i, code)
		}
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("tempo hits = %d, want 1 (singleflight must merge the burst)", got)
	}
	if got := peakSem.Load(); got > 2 {
		t.Fatalf("peak permits held = %d, want <= 2", got)
	}
}

// TestTraceViewSemaphoreSaturationHonest503 proves a saturated view capacity
// fails honestly with 503 after the queue timeout instead of queuing forever
// or dropping the permit bookkeeping.
func TestTraceViewSemaphoreSaturationHonest503(t *testing.T) {
	env := newTestEnv(t)
	env.server.traceViewSem = make(chan struct{}, 1)
	trace := &domain.TraceInfo{
		TraceID:  soakHexID(0),
		Status:   "success",
		RootSpan: &domain.SpanNode{SpanID: "root000000000001"},
	}
	env.server.traces = &countingTraceRepo{trace: trace}
	e := newAuthEngine(env.server)
	bearer := env.loginAsAdmin(t)

	// Occupy the only permit, shorten the queue wait, and issue a request.
	env.server.traceViewSem <- struct{}{}
	oldTimeout := traceViewQueueTimeout
	traceViewQueueTimeout = 50 * time.Millisecond
	t.Cleanup(func() { traceViewQueueTimeout = oldTimeout; <-env.server.traceViewSem })

	resp := ut.PerformRequest(e, http.MethodGet, "/api/v1/traces/"+soakHexID(0), nil,
		ut.Header{Key: "Authorization", Value: bearer})
	if resp.Result().StatusCode() != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 on saturated view capacity", resp.Result().StatusCode())
	}
	// The refused request must not have taken (or leaked) a permit.
	if got := len(env.server.traceViewSem); got != 1 {
		t.Fatalf("permits held = %d, want 1 (only the manual occupant)", got)
	}
}

// singleSpanPayload returns a minimal valid Tempo by-ID payload for traceID.
func singleSpanPayload(traceID string) string {
	return fmt.Sprintf(`{"batches":[{"scopeSpans":[{"spans":[{`+
		`"traceId":%q,"spanId":"root000000000001","name":"ci export --path out",`+
		`"startTimeUnixNano":"1700000000000000000","endTimeUnixNano":"1700000001000000000",`+
		`"status":{"code":"STATUS_CODE_OK"}}]}]}]}`, traceID)
}
