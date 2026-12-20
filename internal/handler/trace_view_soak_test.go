package handler

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/cloudwego/hertz/pkg/route"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/repository"
)

// soakHeapCeilingMiB is the conservative ceiling the soak asserts: with 3
// permits, the formula is
//
//	3 x (tree clone ~57 MiB + JSON response buffer ~60 MiB)
//	  + 1 fetch+decode flight (bounded by the repository's 64 MiB weight
//	    budget: body + tree + transient decode garbage)
//	  + template cache (~137 MiB actual)
//	  + test-harness noise (fixture bytes retained by the stub Tempo server)
//
// The real measured peak must stay well below the ceiling; the assertion
// catches a regression that un-bounds the path (e.g. a permit leak or a
// second unbounded clone), not GC-timing noise.
const soakHeapCeilingMiB = 900

// soakSpanRecord returns one witness-shaped OTLP span record (~1.1 KB) with
// unique span ID i, carrying the attributes DeriveExec reads so the soak
// exercises the real derivation path, not a stub.
func soakSpanRecord(traceID string, i int) string {
	return fmt.Sprintf(`{"traceId":"%s","spanId":"%016x","name":"exec go build ./internal/pkg%d",`+
		`"startTimeUnixNano":"1700000000000000000","endTimeUnixNano":"1700000001000000000",`+
		`"status":{"code":"STATUS_CODE_OK"},"attributes":[`+
		`{"key":"dagger.io/exec.cwd","value":{"stringValue":"/src/github.com/disaster/dagger-kubernetes/internal/pkg%d"}},`+
		`{"key":"dagger.io/exec.env","value":{"stringValue":"GOFLAGS=-mod=mod CGO_ENABLED=0 GOCACHE=/root/.cache/go-build"}},`+
		`{"key":"wcprof.op.kind","value":{"stringValue":"exec"}},`+
		`{"key":"dagger.io/cache.parts","value":{"arrayValue":{"values":[{"stringValue":"{\"part\":\"fs\"}"},{"stringValue":"{\"part\":\"metadata\"}"}]}}},`+
		`{"key":"dagger.io/exec.exitCode","value":{"intValue":"0"}},`+
		`{"key":"dagger.io/exec.args","value":{"arrayValue":{"values":[{"stringValue":"go"},{"stringValue":"build"},{"stringValue":"./..."}]}}},`+
		`{"key":"dagger.io/cache.deps","value":{"stringValue":"sha256:5f2c1e9a8b7d6c5f4e3d2c1b0a9f8e7d6c5b4a39281706f5e4d3c2b1a09f8e7d6c5b4a39281706f5e4d3c2b1a09f8e7d6c5b4a39281706f5e4d3c2b1a09f8e7d6c5b4a39"}},`+
		`{"key":"dagger.io/cache.structural_inputs","value":{"arrayValue":{"values":[{"stringValue":"sha256:5f2c1e9a8b7d6c5f4e3d2c1b0a9f8e7d6c5b4a39281706f5e4d3c2b1a09f8e7d"},{"stringValue":"sha256:a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f90"}]}}}],`+
		`"events":[{"name":"Container exited","timeUnixNano":"1700000001000000000",`+
		`"attributes":[{"key":"exit.code","value":{"intValue":"0"}}]}]}`,
		traceID, i, i, i)
}

// soakTracePayload builds a Tempo by-ID payload of roughly sizeMiB megabytes
// as one wide tree (every span parented to span 0), the same shape as the
// repository benchmark fixture.
func soakTracePayload(traceID string, sizeMiB int) []byte {
	record := soakSpanRecord(traceID, 0)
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
		rec := soakSpanRecord(traceID, i)
		if idx := strings.Index(rec, `"name":`); idx > 0 {
			rec = rec[:idx] + fmt.Sprintf(`"parentSpanId":"%016x",`, 0) + rec[idx:]
		}
		b.WriteString(rec)
	}
	b.WriteString(`]}]}]}`)
	return []byte(b.String())
}

// readRSSMiB reads the process's current RSS from /proc (Linux only; returns
// 0 elsewhere so the soak can still run on other platforms).
func readRSSMiB() float64 {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "VmRSS:") {
			kb, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimSuffix(strings.Fields(line)[1], "kB")), 64)
			if err != nil {
				return 0
			}
			return kb / 1024
		}
	}
	return 0
}

// memMonitor samples heap and RSS while the soak runs and reports the peaks.
type memMonitor struct {
	peakHeapMiB  atomic.Int64
	peakRSSMiBKb atomic.Int64
}

func startMemMonitor(stop <-chan struct{}) *memMonitor {
	m := &memMonitor{}
	go func() {
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		var ms runtime.MemStats
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				runtime.ReadMemStats(&ms)
				cur := int64(ms.HeapAlloc >> 20)
				for {
					old := m.peakHeapMiB.Load()
					if cur <= old || m.peakHeapMiB.CompareAndSwap(old, cur) {
						break
					}
				}
				if rssKB := int64(readRSSMiB() * 1024); rssKB > m.peakRSSMiBKb.Load() {
					m.peakRSSMiBKb.Store(rssKB)
				}
			}
		}
	}()
	return m
}

// TestTraceDetailSearchSoakBoundedMemory is the full-request-path soak: the
// REAL handler + REAL SpanTreeReconstructor + a stub Tempo serving a ~56 MiB
// witness-shaped trace, under a burst of 10 concurrent detail + 10 concurrent
// search requests (plus 10 concurrent detail requests for an oversized trace
// that must be refused honestly with 413). It proves the view semaphore is
// the effective bound on the whole path: permits never exceed the cap, and
// the measured heap peak stays inside the documented conservative ceiling.
//
// Skipped under -race (see race_enabled_test.go); the permit bound itself is
// proven under race by TestTraceViewSemaphore*.
func TestTraceDetailSearchSoakBoundedMemory(t *testing.T) {
	if raceBuildEnabled {
		t.Skip("memory soak is distorted under -race; bound proven by TestTraceViewSemaphore*")
	}
	if testing.Short() {
		t.Skip("memory soak: slow (~1-2 min); run explicitly")
	}

	bigID := soakHexID(0)
	oversizeID := soakHexID(1)
	big := soakTracePayload(bigID, 56)           // the witness-scale trace
	oversize := soakTracePayload(oversizeID, 66) // > the 64 MiB cap: must 413

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Declare the body size the way Tempo does, so the oversized trace is
		// refused by the Content-Length check without reading 64 MiB per
		// hammering request (the chunked fallback is covered by the
		// repository's own cap tests).
		payload := big
		if strings.HasSuffix(r.URL.Path, oversizeID) {
			payload = oversize
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	t.Cleanup(srv.Close)

	env := newTestEnv(t)
	// The production permit count: the bound under test.
	env.server.traceViewSem = make(chan struct{}, defaultMaxTraceViews)
	r := repository.NewSpanTreeReconstructor(srv.URL)
	r.SetTraceMeta(&stubTraceMetaRepo{meta: &domain.TraceMeta{TraceID: bigID, Status: "success"}})
	env.server.traces = r
	env.server.logs = &stubLogRepo{page: domain.LogSearchPage{}}
	detail := newAuthEngine(env.server)
	search := newSearchEngine(env.server)
	bearer := env.loginAsAdmin(t)

	// Mirror the production memory configuration: the chart default sets
	// GOMEMLIMIT=900Mi on the supervisor container, and the soak is a claim
	// about the deployed system, so the soft limit is what keeps transient
	// garbage (refused bodies, churned clones and JSON buffers) under the
	// pod's hard limit. Restored on cleanup so the rest of the test binary is
	// unaffected.
	prevLimit := debug.SetMemoryLimit(soakHeapCeilingMiB << 20)
	t.Cleanup(func() { debug.SetMemoryLimit(prevLimit) })

	// Baseline: force a GC so the peak measures the soak, not leftovers.
	runtime.GC()
	runtime.GC()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)

	stop := make(chan struct{})
	peakSem := semPeakSampler(env.server.traceViewSem, stop)
	mon := startMemMonitor(stop)

	const detailCallers, searchCallers, oversizeCallers = 10, 10, 10
	codes := make([]int32, detailCallers+searchCallers+oversizeCallers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	fire := func(e *route.Engine, n, base int, path string) {
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(slot int) {
				defer wg.Done()
				<-start
				resp := ut.PerformRequest(e, http.MethodGet, path, nil,
					ut.Header{Key: "Authorization", Value: bearer})
				atomic.StoreInt32(&codes[base+slot], int32(resp.Result().StatusCode()))
			}(i)
		}
	}
	// The burst is simultaneous: detail and search compete for the same
	// permits on the same big trace, and the oversized trace hammers the cap.
	fire(detail, detailCallers, 0, "/api/v1/traces/"+bigID)
	fire(search, searchCallers, detailCallers, "/api/v1/traces/"+bigID+"/search")
	fire(detail, oversizeCallers, detailCallers+searchCallers, "/api/v1/traces/"+oversizeID)
	close(start)
	wg.Wait()
	close(stop)

	for i := 0; i < detailCallers+searchCallers; i++ {
		if codes[i] != http.StatusOK {
			t.Fatalf("request %d: status %d, want 200", i, codes[i])
		}
	}
	for i := detailCallers + searchCallers; i < len(codes); i++ {
		if codes[i] != http.StatusRequestEntityTooLarge {
			t.Fatalf("oversized request %d: status %d, want 413", i, codes[i])
		}
	}
	if got := peakSem.Load(); got > defaultMaxTraceViews {
		t.Fatalf("peak permits held = %d, want <= %d (the bound was exceeded)", got, defaultMaxTraceViews)
	}
	if got := len(env.server.traceViewSem); got != 0 {
		t.Fatalf("permits leaked: %d still held after the soak", got)
	}

	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	peakHeap := mon.peakHeapMiB.Load()
	allocPerReq := float64(after.TotalAlloc-base.TotalAlloc) / float64(len(codes)) / (1 << 20)
	t.Logf("soak: peak heap %d MiB (ceiling %d MiB), peak RSS %.0f MiB, total alloc %.0f MiB, alloc/request %.1f MiB",
		peakHeap, soakHeapCeilingMiB, float64(mon.peakRSSMiBKb.Load())/1024,
		float64(after.TotalAlloc-base.TotalAlloc)/(1<<20), allocPerReq)
	if peakHeap > soakHeapCeilingMiB {
		t.Fatalf("peak heap %d MiB exceeds the conservative ceiling %d MiB: the view path is no longer bounded",
			peakHeap, soakHeapCeilingMiB)
	}
}
