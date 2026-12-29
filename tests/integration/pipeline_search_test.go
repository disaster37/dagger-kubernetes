package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/handler"
	"github.com/disaster/dagger-kubernetes/internal/observ"
	"github.com/disaster/dagger-kubernetes/internal/repository"
	"github.com/disaster/dagger-kubernetes/internal/service"
)

const searchTraceID = "abcdef0123456789abcdef0123456789"

// searchTraceBase is the wall-clock base shared by the fake Tempo tree and the
// fake Loki records. Both fixtures MUST agree: the log window defaults to the
// trace's own window (ADR-068), so records outside the trace window would not be
// returned.
var searchTraceBase = time.Now().Add(-time.Hour).UnixNano()

// fakeTempo serves a nested root -> child -> grandchild span tree for
// searchTraceID. Span IDs are base64 (Tempo form) so they match the Loki
// span_id labels the fake Loki returns.
func fakeTempo(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != fmt.Sprintf("/api/traces/%s", searchTraceID) {
			http.NotFound(w, r)
			return
		}
		// Span times are derived from searchTraceBase so the trace's own log
		// window (start .. start+8s) contains the fake Loki records.
		span := func(id, parent, name string, offset, dur int64, code string) string {
			return fmt.Sprintf(
				`{"spanId":%q,"parentSpanId":%q,"traceId":%q,"name":%q,"startTimeUnixNano":"%d","endTimeUnixNano":"%d","status":{"code":%q}}`,
				id, parent, searchTraceID, name, searchTraceBase+offset, searchTraceBase+offset+dur, code)
		}
		spans := strings.Join([]string{
			span("cm9vdA==", "", "build", 0, 8*int64(time.Second), "STATUS_CODE_OK"),
			span("Y2hpbGQ=", "cm9vdA==", "compile", int64(time.Second), 3*int64(time.Second), "STATUS_CODE_OK"),
			span("Z3JhbmQ=", "Y2hpbGQ=", "run", 2*int64(time.Second), int64(time.Second), "STATUS_CODE_ERROR"),
		}, ",")
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"batches":[{"scopeSpans":[{"spans":[%s]}]}]}`, spans)
	}))
}

// fakeLokiRecord is one record the fake Loki stores, in unix nanoseconds.
type fakeLokiRecord struct {
	ts     int64
	spanID string
	line   string
}

// fakeLoki serves span-correlated log lines for searchTraceID, honouring the
// start/end/limit query params so pagination can be exercised. The stream is
// dominated by records the search hides — internal-span noise, then dagger -v
// records carrying the same keyword — and the matching lines come last, so the
// test proves a page is filled from beyond the old fixed 5000-entry scan cap.
func fakeLoki(t *testing.T) *httptest.Server {
	t.Helper()
	ts := searchTraceBase + int64(time.Millisecond)
	record := func(spanID, line string) fakeLokiRecord {
		ts += int64(time.Microsecond)
		return fakeLokiRecord{ts: ts, spanID: spanID, line: line}
	}

	records := make([]fakeLokiRecord, 0, 7503)
	for i := 0; i < 6000; i++ {
		records = append(records, record("internal", fmt.Sprintf("internal noise %d", i)))
	}
	for i := 0; i < 1500; i++ {
		records = append(records, record("Y2hpbGQ=", fmt.Sprintf(
			`{"body":"verbose error %d","attributes":{"dagger.io/logs.verbose":"true"}}`, i)))
	}
	records = append(records,
		record("cm9vdA==", "root line"),
		record("Y2hpbGQ=", "compile error: boom"),
		record("Z3JhbmQ=", "run error: crash"),
	)

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/loki/api/v1/query_range" {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		start := parseInt64Default(q.Get("start"), 0)
		end := parseInt64Default(q.Get("end"), 0)
		limit := parseInt64Default(q.Get("limit"), 1000)

		type stream struct {
			spanID string
			values []string
		}
		var streams []stream
		index := map[string]int{}
		written := int64(0)
		for _, rec := range records {
			if rec.ts < start || rec.ts > end {
				continue
			}
			if written >= limit {
				break
			}
			idx, ok := index[rec.spanID]
			if !ok {
				idx = len(streams)
				index[rec.spanID] = idx
				streams = append(streams, stream{spanID: rec.spanID})
			}
			streams[idx].values = append(streams[idx].values, fmt.Sprintf(`["%d",%q]`, rec.ts, rec.line))
			written++
		}

		var result []string
		for _, st := range streams {
			result = append(result, fmt.Sprintf(
				`{"stream":{"trace_id":%q,"span_id":%q},"values":[%s]}`,
				searchTraceID, st.spanID, strings.Join(st.values, ",")))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"data":{"result":[%s]}}`, strings.Join(result, ","))
	}))
}

func parseInt64Default(s string, def int64) int64 {
	if s == "" {
		return def
	}
	var n int64
	if _, err := fmt.Sscanf(s, "%d", &n); err != nil {
		return def
	}
	return n
}

// startPipelineSearchServer boots a supervisor wired to the fake Tempo + Loki
// backends and returns the control URL + admin token.
func startPipelineSearchServer(t *testing.T) (controlURL, adminToken string) {
	t.Helper()
	tempo := fakeTempo(t)
	t.Cleanup(tempo.Close)
	loki := fakeLoki(t)
	t.Cleanup(loki.Close)

	controlLn, dataLn := freeListener(t), freeListener(t)
	controlAddr, dataAddr := listenerAddr(controlLn), listenerAddr(dataLn)
	logger := observ.NewTestLogger()
	store := newIntegrationStore(t)

	userRepo := repository.NewUserRepo(store)
	groupRepo := repository.NewGroupRepo(store)
	tokenRepo := repository.NewTokenRepo(store)
	traceMetaRepo := repository.NewTraceMetaRepo(store)

	usersSvc := service.NewUserService(userRepo, groupRepo, logger)
	groupsSvc := service.NewGroupService(groupRepo, userRepo, logger)
	tokensSvc := service.NewTokenService(tokenRepo, logger, nil)
	jwtSvc := service.NewJWTService([]byte("integration-secret-32-bytes-ok!!"), 15*time.Minute, 168*time.Hour)

	admin, err := usersSvc.Create(context.Background(), service.CreateUserParams{Username: "admin", Password: "password123", Role: domain.RoleAdmin})
	if err != nil {
		t.Fatalf("create admin: %v", err)
	}
	adminToken, _, err = tokensSvc.Generate(context.Background(), admin.ID)
	if err != nil {
		t.Fatalf("generate token: %v", err)
	}
	if err := traceMetaRepo.UpsertProvision(context.Background(), "", searchTraceID, admin.ID, "v0.19.0"); err != nil {
		t.Fatalf("seed trace meta: %v", err)
	}

	authSvc := service.NewAuthService(usersSvc, groupRepo, tokensSvc, jwtSvc, nil, logger)
	mintingCA, _ := repository.NewMintingCA(2 * time.Hour)
	versionResolver, _ := service.NewResolver("v0.19.0", nil, nil)
	sessions := service.NewStore(2 * time.Minute)
	store.SetSessionSink(sessions)
	provider := repository.NewStubProvider()
	fleetManager := service.NewManager(provider, sessions, service.ManagerConfig{
		MaxReplicasPerVersion: 3, MaxSessionsPerReplica: 8, ReplicaIdleTTL: 5 * time.Minute,
	}, logger, observ.NewMetrics(nil))
	quotaSvc := service.NewQuotaService(sessions, groupRepo, logger)
	attributionSvc := service.NewAttributionService(
		service.NewProjectService(repository.NewProjectRepo(store), groupRepo, logger),
		groupRepo, traceMetaRepo, logger)

	srv := handler.NewServer(&handler.ServerConfig{
		ControlAddr:     controlAddr,
		DataAddr:        dataAddr,
		ControlListener: controlLn,
		DataListener:    dataLn,
		DataHost:        "localhost",
		PipelineURL:     "https://supv.example.com",
	}, &handler.Deps{
		Logger: logger, Metrics: observ.NewMetrics(nil), MintingCA: mintingCA,
		FleetManager: fleetManager, Sessions: sessions, SessionRegistry: repository.NewSessionRepo(store),
		VersionResolver: versionResolver, Auth: authSvc, InternalAuthEnabled: true,
		Users: usersSvc, Groups: groupsSvc, Tokens: tokensSvc, Quota: quotaSvc,
		Attribution: attributionSvc, TraceMeta: traceMetaRepo,
		Traces: repository.NewSpanTreeReconstructor(tempo.URL),
		Logs:   repository.NewLogsClient(loki.URL),
		JWT:    jwtSvc,
	})

	serverTLS, _ := mintingCA.TLSCertificate()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Start(ctx, serverTLS); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutdownCancel()
		_ = srv.Shutdown(shutdownCtx)
	})
	time.Sleep(500 * time.Millisecond)

	return fmt.Sprintf("http://localhost%s", controlAddr), adminToken
}

func searchRequest(t *testing.T, controlURL, token, query string) (*http.Response, domain.LogSearchPage) {
	t.Helper()
	req, _ := http.NewRequest("GET", fmt.Sprintf("%s/api/v1/traces/%s/search%s", controlURL, searchTraceID, query), http.NoBody)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET search: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		return resp, domain.LogSearchPage{}
	}
	var page domain.LogSearchPage
	if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return resp, page
}

// TestPipelineSearchEndpoint proves the end-to-end search contract against real
// Tempo/Loki clients: whole-trace keyword search, subtree scoping, pagination,
// invalid regex, and unknown span.
func TestPipelineSearchEndpoint(t *testing.T) {
	controlURL, token := startPipelineSearchServer(t)

	// Whole-trace keyword search.
	resp, page := searchRequest(t, controlURL, token, "?q=error")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("whole-trace status = %d, want 200", resp.StatusCode)
	}
	_ = resp.Body.Close()
	if len(page.Entries) != 2 {
		t.Fatalf("whole-trace entries = %d, want 2", len(page.Entries))
	}
	// The matches sit behind ~7500 internal-span and verbose records, i.e. past
	// the old fixed 5000-entry scan cap: the page must still be filled, and the
	// scan verdict must say the whole window was covered.
	if page.Scan.Scanned <= 5000 {
		t.Fatalf("scanned = %d, want more than the old 5000-entry cap", page.Scan.Scanned)
	}
	if !page.Scan.Complete || page.Scan.Reason != "" {
		t.Fatalf("scan = %+v, want complete with no reason", page.Scan)
	}
	wantCounts := map[string]int64{"Y2hpbGQ=": 1, "Z3JhbmQ=": 1}
	if len(page.Counts) != len(wantCounts) {
		t.Fatalf("whole-trace counts = %v, want %v", page.Counts, wantCounts)
	}
	for spanID, want := range wantCounts {
		if page.Counts[spanID] != want {
			t.Fatalf("whole-trace counts[%q] = %d, want %d", spanID, page.Counts[spanID], want)
		}
	}

	// Scoped to the compile child: only its subtree logs (compile + run).
	resp, page = searchRequest(t, controlURL, token, "?span_id=Y2hpbGQ=&q=error")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("scoped status = %d, want 200", resp.StatusCode)
	}
	_ = resp.Body.Close()
	if len(page.Entries) != 2 {
		t.Fatalf("scoped entries = %d, want 2", len(page.Entries))
	}

	// Scoped to the run grandchild: only its own log.
	resp, page = searchRequest(t, controlURL, token, "?span_id=Z3JhbmQ=&q=error")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("grandchild status = %d, want 200", resp.StatusCode)
	}
	_ = resp.Body.Close()
	if len(page.Entries) != 1 || page.Entries[0].SpanID != "Z3JhbmQ=" {
		t.Fatalf("grandchild entries = %+v, want one run log", page.Entries)
	}

	// Pagination across the scan budget: limit=5 gives a 5000-raw-entry fill
	// budget per page, so the two matches behind ~7500 hidden records need
	// several pages. The first page reports the budget stop with a cursor, and
	// paging to exhaustion returns each match exactly once.
	query := "?q=error&limit=5"
	seen := map[string]bool{}
	var matched []string
	budgetPages := 0
	for page := 0; ; page++ {
		if page > 20 {
			t.Fatalf("paging did not terminate after %d pages (matches %v)", page, matched)
		}
		resp, p := searchRequest(t, controlURL, token, query)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("page %d status = %d, want 200", page, resp.StatusCode)
		}
		_ = resp.Body.Close()
		if page == 0 {
			if p.Scan.Complete {
				t.Fatal("page1 complete = true, want false (the matches are past the budget)")
			}
			if p.Scan.Reason != domain.LogSearchReasonScanBudget {
				t.Fatalf("page1 reason = %q, want %q", p.Scan.Reason, domain.LogSearchReasonScanBudget)
			}
			if p.Next == 0 {
				t.Fatal("page1 next = 0, want a resume cursor")
			}
			if len(p.Entries) != 0 {
				t.Fatalf("page1 entries = %d, want 0 (no match before the budget)", len(p.Entries))
			}
		}
		if p.Scan.Reason == domain.LogSearchReasonScanBudget {
			budgetPages++
		}
		for _, e := range p.Entries {
			if seen[e.Line] {
				t.Fatalf("page %d repeated entry %q", page, e.Line)
			}
			seen[e.Line] = true
			matched = append(matched, e.Line)
		}
		if p.Next == 0 {
			if !p.Scan.Complete {
				t.Fatalf("page %d: next = 0 but scan = %+v, want complete", page, p.Scan)
			}
			break
		}
		query = fmt.Sprintf("?q=error&limit=5&cursor=%d", p.Next)
	}
	if budgetPages == 0 {
		t.Fatal("no page reported the scan budget; the fixture no longer exceeds it")
	}
	if len(matched) != 2 {
		t.Fatalf("matches = %v, want the 2 error lines", matched)
	}

	// Invalid regex -> 400.
	resp, _ = searchRequest(t, controlURL, token, "?mode=regex&q=%28%5B")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid regex status = %d, want 400", resp.StatusCode)
	}
	_ = resp.Body.Close()

	// Unknown span -> 404.
	resp, _ = searchRequest(t, controlURL, token, "?span_id=bm9wZQ==")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown span status = %d, want 404", resp.StatusCode)
	}
	_ = resp.Body.Close()
}
