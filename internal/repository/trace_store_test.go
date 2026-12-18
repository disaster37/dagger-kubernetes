package repository

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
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
