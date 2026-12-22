package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

const searchTraceID = "401ccb197124a8ff2028720fcb5eaa06"

// lokiCallRecorder captures the query params of every Loki call a test server
// serves. It is mutex-guarded: the handler runs on the server's goroutine.
type lokiCallRecorder struct {
	mu    sync.Mutex
	calls []url.Values
}

func (r *lokiCallRecorder) record(v url.Values) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, v)
}

// take returns the calls recorded since the previous take.
func (r *lokiCallRecorder) take() []url.Values {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.calls
	r.calls = nil
	return out
}

// lokiSearchServer serves a fixed set of (timestamp, span_id, line) records
// from /loki/api/v1/query_range, honouring start/end/limit so pagination can be
// exercised. Records are returned in the order given (the client must sort).
// Records with structured metadata (meta != nil) are grouped into a single
// stream whose span_id travels per-entry in the values array, the way the
// collector sends it once span_id is demoted from a stream label; records
// without metadata use span_id as a stream label (the legacy form).
func lokiSearchServer(t *testing.T, records []searchRecord) *httptest.Server {
	t.Helper()
	return recordingLokiServer(t, records, nil)
}

// recordingLokiServer serves the same fixtures while recording every query.
func recordingLokiServer(t *testing.T, records []searchRecord, rec *lokiCallRecorder) *httptest.Server {
	t.Helper()
	return httptest.NewServer(newLokiSearchHandler(records, rec))
}

// newLokiSearchHandler builds the fixture handler without a server, so a test
// can wrap it (delay, fail) and still serve the records.
func newLokiSearchHandler(records []searchRecord, rec *lokiCallRecorder) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/loki/api/v1/query_range" {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		rec.record(q)
		start, _ := parseInt64(q.Get("start"))
		end, _ := parseInt64(q.Get("end"))
		limit, _ := parseInt64(q.Get("limit"))

		type stream struct {
			spanID   string
			withMeta bool
			values   [][]string
		}
		var streams []stream
		index := map[string]int{}
		for _, rec := range records {
			if rec.ts < start || rec.ts > end {
				continue
			}
			key := rec.spanID
			if rec.meta != nil {
				key = "\x00meta"
			}
			idx, ok := index[key]
			if !ok {
				idx = len(streams)
				index[key] = idx
				streams = append(streams, stream{spanID: rec.spanID, withMeta: rec.meta != nil})
			}
			tsJSON, _ := json.Marshal(fmt.Sprintf("%d", rec.ts))
			lineJSON, _ := json.Marshal(rec.line)
			value := []string{string(tsJSON), string(lineJSON)}
			if rec.meta != nil {
				metaJSON, _ := json.Marshal(rec.meta)
				value = append(value, string(metaJSON))
			}
			streams[idx].values = append(streams[idx].values, value)
		}

		var result strings.Builder
		result.WriteString(`{"data":{"result":[`)
		written := 0
		for i, st := range streams {
			if written >= int(limit) {
				break
			}
			if i > 0 {
				result.WriteString(",")
			}
			if st.withMeta || st.spanID == "" {
				result.WriteString(`{"stream":{"trace_id":"` + searchTraceID + `"},"values":[`)
			} else {
				result.WriteString(`{"stream":{"trace_id":"` + searchTraceID + `","span_id":"` + st.spanID + `"},"values":[`)
			}
			for j, v := range st.values {
				if written >= int(limit) {
					break
				}
				if j > 0 {
					result.WriteString(",")
				}
				result.WriteString("[")
				for k, part := range v {
					if k > 0 {
						result.WriteString(",")
					}
					result.WriteString(part)
				}
				result.WriteString("]")
				written++
			}
			result.WriteString(`]}`)
		}
		result.WriteString(`]}}`)

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(result.String()))
	})
}

type searchRecord struct {
	ts     int64
	spanID string
	line   string
	meta   map[string]string
}

func parseInt64(s string) (int64, error) {
	var n int64
	_, err := fmt.Sscanf(s, "%d", &n)
	return n, err
}

func TestMatchLogLine(t *testing.T) {
	re := regexp.MustCompile(`err(or)?`)
	tests := []struct {
		name  string
		line  string
		query string
		mode  domain.LogSearchMode
		re    *regexp.Regexp
		want  bool
	}{
		{"empty query matches", "anything", "", domain.LogSearchContains, nil, true},
		{"contains hit", "hello world", "world", domain.LogSearchContains, nil, true},
		{"contains miss", "hello world", "planet", domain.LogSearchContains, nil, false},
		{"contains case sensitive", "Hello", "hello", domain.LogSearchContains, nil, false},
		{"regex hit", "an error occurred", `err(or)?`, domain.LogSearchRegex, re, true},
		{"regex miss", "all good", `err(or)?`, domain.LogSearchRegex, re, false},
		{"regex nil pattern", "an error", "err", domain.LogSearchRegex, nil, false},
		{"unicode contains", "héllo wörld", "wörld", domain.LogSearchContains, nil, true},
		{"unicode regex", "héllo wörld", `w.rld`, domain.LogSearchRegex, regexp.MustCompile(`w.rld`), true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := matchLogLine(tc.line, tc.query, tc.mode, tc.re); got != tc.want {
				t.Fatalf("matchLogLine(%q, %q, %q) = %v, want %v", tc.line, tc.query, tc.mode, got, tc.want)
			}
		})
	}
}

func TestSearchTraceLogsFiltersAndSorts(t *testing.T) {
	base := time.Now().Add(-time.Hour).UnixNano()
	records := []searchRecord{
		{ts: base + 300, spanID: "span-b", line: "third error"},
		{ts: base + 100, spanID: "span-a", line: "first ok"},
		{ts: base + 200, spanID: "span-a", line: "second error"},
	}
	srv := lokiSearchServer(t, records)
	defer srv.Close()

	client := NewLogsClient(srv.URL)
	page, err := client.SearchTraceLogs(context.Background(), searchTraceID, domain.LogSearchRequest{
		Query: "error",
		Mode:  domain.LogSearchContains,
		Start: time.Unix(0, base),
		End:   time.Unix(0, base+1000),
		Limit: 10,
	})
	if err != nil {
		t.Fatalf("SearchTraceLogs: %v", err)
	}
	if len(page.Entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(page.Entries))
	}
	if page.Entries[0].Line != "second error" || page.Entries[1].Line != "third error" {
		t.Fatalf("entries not ascending: %+v", page.Entries)
	}
	if page.Next != 0 {
		t.Fatalf("next = %d, want 0 (exhausted)", page.Next)
	}
}

func TestSearchTraceLogsSpanFilter(t *testing.T) {
	base := time.Now().Add(-time.Hour).UnixNano()
	records := []searchRecord{
		{ts: base + 100, spanID: "span-a", line: "a line"},
		{ts: base + 200, spanID: "span-b", line: "b line"},
	}
	srv := lokiSearchServer(t, records)
	defer srv.Close()

	client := NewLogsClient(srv.URL)
	page, err := client.SearchTraceLogs(context.Background(), searchTraceID, domain.LogSearchRequest{
		SpanIDs: []string{"span-b"},
		Start:   time.Unix(0, base),
		End:     time.Unix(0, base+1000),
		Limit:   10,
	})
	if err != nil {
		t.Fatalf("SearchTraceLogs: %v", err)
	}
	if len(page.Entries) != 1 || page.Entries[0].SpanID != "span-b" {
		t.Fatalf("entries = %+v, want only span-b", page.Entries)
	}
}

func TestSearchTraceLogsSpanIDFromStructuredMetadata(t *testing.T) {
	base := time.Now().Add(-time.Hour).UnixNano()
	records := []searchRecord{
		{ts: base + 100, meta: map[string]string{"span_id": "19364c238ec1f760"}, line: "hello"},
		{ts: base + 200, meta: map[string]string{"span_id": "aa38207ca76b8091"}, line: "error world"},
	}
	srv := lokiSearchServer(t, records)
	defer srv.Close()

	client := NewLogsClient(srv.URL)
	page, err := client.SearchTraceLogs(context.Background(), searchTraceID, domain.LogSearchRequest{
		SpanIDs: []string{"GTZMI47B92A="},
		Start:   time.Unix(0, base),
		End:     time.Unix(0, base+1000),
		Limit:   10,
	})
	if err != nil {
		t.Fatalf("SearchTraceLogs: %v", err)
	}
	if len(page.Entries) != 1 || page.Entries[0].Line != "hello" {
		t.Fatalf("entries = %+v, want only the hex-span entry", page.Entries)
	}
	if page.Entries[0].SpanID != "GTZMI47B92A=" {
		t.Fatalf("span id = %q, want GTZMI47B92A=", page.Entries[0].SpanID)
	}
}

func TestSearchTraceLogsSpanIDFromLineJSON(t *testing.T) {
	base := time.Now().Add(-time.Hour).UnixNano()
	records := []searchRecord{
		{ts: base + 100, line: `{"body":"hello","spanid":"19364c238ec1f760"}`},
		{ts: base + 200, line: `{"body":"error world","spanid":"aa38207ca76b8091"}`},
	}
	srv := lokiSearchServer(t, records)
	defer srv.Close()

	client := NewLogsClient(srv.URL)
	page, err := client.SearchTraceLogs(context.Background(), searchTraceID, domain.LogSearchRequest{
		SpanIDs: []string{"GTZMI47B92A="},
		Start:   time.Unix(0, base),
		End:     time.Unix(0, base+1000),
		Limit:   10,
	})
	if err != nil {
		t.Fatalf("SearchTraceLogs: %v", err)
	}
	if len(page.Entries) != 1 || page.Entries[0].Line != `{"body":"hello","spanid":"19364c238ec1f760"}` {
		t.Fatalf("entries = %+v, want only the spanid-in-line entry", page.Entries)
	}
	if page.Entries[0].SpanID != "GTZMI47B92A=" {
		t.Fatalf("span id = %q, want GTZMI47B92A=", page.Entries[0].SpanID)
	}
}

func TestSearchTraceLogsPagination(t *testing.T) {
	base := time.Now().Add(-time.Hour).UnixNano()
	records := []searchRecord{
		{ts: base + 100, spanID: "span-a", line: "one"},
		{ts: base + 200, spanID: "span-a", line: "two"},
		{ts: base + 300, spanID: "span-a", line: "three"},
	}
	srv := lokiSearchServer(t, records)
	defer srv.Close()

	client := NewLogsClient(srv.URL)
	req := domain.LogSearchRequest{
		Start: time.Unix(0, base),
		End:   time.Unix(0, base+1000),
		Limit: 1,
	}

	first, err := client.SearchTraceLogs(context.Background(), searchTraceID, req)
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if len(first.Entries) != 1 || first.Entries[0].Line != "one" {
		t.Fatalf("first page = %+v, want [one]", first.Entries)
	}
	if first.Next == 0 {
		t.Fatal("first page next = 0, want a cursor")
	}

	req.Cursor = first.Next
	second, err := client.SearchTraceLogs(context.Background(), searchTraceID, req)
	if err != nil {
		t.Fatalf("second page: %v", err)
	}
	if len(second.Entries) != 1 || second.Entries[0].Line != "two" {
		t.Fatalf("second page = %+v, want [two]", second.Entries)
	}
	if second.Next == 0 {
		t.Fatal("second page next = 0, want a cursor")
	}

	req.Cursor = second.Next
	third, err := client.SearchTraceLogs(context.Background(), searchTraceID, req)
	if err != nil {
		t.Fatalf("third page: %v", err)
	}
	if len(third.Entries) != 1 || third.Entries[0].Line != "three" {
		t.Fatalf("third page = %+v, want [three]", third.Entries)
	}
	if third.Next == 0 {
		t.Fatal("third page next = 0, want a cursor (the pager cannot know the stream ended)")
	}

	// A follow-up query past the last entry returns an empty page and no cursor.
	req.Cursor = third.Next
	fourth, err := client.SearchTraceLogs(context.Background(), searchTraceID, req)
	if err != nil {
		t.Fatalf("fourth page: %v", err)
	}
	if len(fourth.Entries) != 0 {
		t.Fatalf("fourth page = %+v, want empty", fourth.Entries)
	}
	if fourth.Next != 0 {
		t.Fatalf("fourth page next = %d, want 0 (exhausted)", fourth.Next)
	}
}

func TestSearchTraceLogsLimitCap(t *testing.T) {
	base := time.Now().Add(-time.Hour).UnixNano()
	var records []searchRecord
	for i := 0; i < 5; i++ {
		records = append(records, searchRecord{ts: base + int64(i*100), spanID: "span-a", line: fmt.Sprintf("line-%d", i)})
	}
	srv := lokiSearchServer(t, records)
	defer srv.Close()

	client := NewLogsClient(srv.URL)
	page, err := client.SearchTraceLogs(context.Background(), searchTraceID, domain.LogSearchRequest{
		Start: time.Unix(0, base),
		End:   time.Unix(0, base+1000),
		Limit: 2,
	})
	if err != nil {
		t.Fatalf("SearchTraceLogs: %v", err)
	}
	if len(page.Entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(page.Entries))
	}
	if page.Next == 0 {
		t.Fatal("next = 0, want a cursor for the remaining entries")
	}
}

func TestSearchTraceLogsCounts(t *testing.T) {
	base := time.Now().Add(-time.Hour).UnixNano()
	records := []searchRecord{
		{ts: base + 100, spanID: "span-a", line: "error one"},
		{ts: base + 200, spanID: "span-a", line: "ok"},
		{ts: base + 300, spanID: "span-b", line: "error two"},
		{ts: base + 400, spanID: "span-c", line: "error three"},
		{ts: base + 500, spanID: "", line: "error orphan"},
	}
	srv := lokiSearchServer(t, records)
	defer srv.Close()

	tests := []struct {
		name        string
		req         domain.LogSearchRequest
		wantEntries int
		wantCounts  map[string]int64
		wantNext    bool
	}{
		{
			name:        "first page counts matching logs per span",
			req:         domain.LogSearchRequest{Query: "error", Mode: domain.LogSearchContains, Limit: 10, IncludeCounts: true},
			wantEntries: 4,
			wantCounts:  map[string]int64{"span-a": 1, "span-b": 1, "span-c": 1},
		},
		{
			name:        "load-more page omits counts",
			req:         domain.LogSearchRequest{Query: "error", Mode: domain.LogSearchContains, Limit: 10, Cursor: base + 50, IncludeCounts: false},
			wantEntries: 4,
			wantCounts:  map[string]int64{},
		},
		{
			name:        "span filter narrows counts",
			req:         domain.LogSearchRequest{SpanIDs: []string{"span-a"}, Query: "error", Mode: domain.LogSearchContains, Limit: 10, IncludeCounts: true},
			wantEntries: 1,
			wantCounts:  map[string]int64{"span-a": 1},
		},
		{
			name:        "query filter narrows counts",
			req:         domain.LogSearchRequest{Query: "two", Mode: domain.LogSearchContains, Limit: 10, IncludeCounts: true},
			wantEntries: 1,
			wantCounts:  map[string]int64{"span-b": 1},
		},
		{
			name:        "page full still counts full matching set",
			req:         domain.LogSearchRequest{Query: "error", Mode: domain.LogSearchContains, Limit: 1, IncludeCounts: true},
			wantEntries: 1,
			wantCounts:  map[string]int64{"span-a": 1, "span-b": 1, "span-c": 1},
			wantNext:    true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := tc.req
			req.Start = time.Unix(0, base)
			req.End = time.Unix(0, base+1000)
			page, err := NewLogsClient(srv.URL).SearchTraceLogs(context.Background(), searchTraceID, req)
			if err != nil {
				t.Fatalf("SearchTraceLogs: %v", err)
			}
			if len(page.Entries) != tc.wantEntries {
				t.Fatalf("entries = %d, want %d", len(page.Entries), tc.wantEntries)
			}
			if len(page.Counts) != len(tc.wantCounts) {
				t.Fatalf("counts = %v, want %v", page.Counts, tc.wantCounts)
			}
			for spanID, want := range tc.wantCounts {
				if page.Counts[spanID] != want {
					t.Fatalf("counts[%q] = %d, want %d (all=%v)", spanID, page.Counts[spanID], want, page.Counts)
				}
			}
			if tc.wantNext && page.Next == 0 {
				t.Fatal("next = 0, want a cursor")
			}
		})
	}
}

func TestSearchTraceLogsEmptyResult(t *testing.T) {
	base := time.Now().Add(-time.Hour).UnixNano()
	srv := lokiSearchServer(t, nil)
	defer srv.Close()

	client := NewLogsClient(srv.URL)
	page, err := client.SearchTraceLogs(context.Background(), searchTraceID, domain.LogSearchRequest{
		Start: time.Unix(0, base),
		End:   time.Unix(0, base+1000),
		Limit: 10,
	})
	if err != nil {
		t.Fatalf("SearchTraceLogs: %v", err)
	}
	if len(page.Entries) != 0 {
		t.Fatalf("entries = %d, want 0", len(page.Entries))
	}
	if page.Entries == nil {
		t.Fatal("entries is nil, want an empty slice (JSON contract: entries: [])")
	}
	if page.Next != 0 {
		t.Fatalf("next = %d, want 0", page.Next)
	}
}

func TestSearchTraceLogsInvalidRegex(t *testing.T) {
	client := NewLogsClient("http://loki:3100")
	_, err := client.SearchTraceLogs(context.Background(), searchTraceID, domain.LogSearchRequest{
		Query: "([",
		Mode:  domain.LogSearchRegex,
		Start: time.Now().Add(-time.Hour),
		End:   time.Now(),
		Limit: 10,
	})
	if !errors.Is(err, domain.ErrInvalidRegex) {
		t.Fatalf("err = %v, want ErrInvalidRegex", err)
	}
}

func TestSearchTraceLogsInvalidTraceID(t *testing.T) {
	client := NewLogsClient("http://loki:3100")
	_, err := client.SearchTraceLogs(context.Background(), "not-hex!", domain.LogSearchRequest{})
	if err == nil || !strings.Contains(err.Error(), "invalid trace ID") {
		t.Fatalf("err = %v, want invalid trace ID", err)
	}
}

func TestSearchTraceLogsUnconfigured(t *testing.T) {
	client := NewLogsClient("")
	_, err := client.SearchTraceLogs(context.Background(), searchTraceID, domain.LogSearchRequest{})
	if err == nil || !strings.Contains(err.Error(), "loki URL not configured") {
		t.Fatalf("err = %v, want loki URL not configured", err)
	}
}

func TestSearchTraceLogsLokiError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	client := NewLogsClient(srv.URL)
	_, err := client.SearchTraceLogs(context.Background(), searchTraceID, domain.LogSearchRequest{
		Start: time.Now().Add(-time.Hour),
		End:   time.Now(),
		Limit: 10,
	})
	if err == nil || !strings.Contains(err.Error(), "500") {
		t.Fatalf("err = %v, want status 500", err)
	}
}

// TestDecodeLogLineVerbose proves the dagger.io/logs.verbose attribute is
// decoded in every shape Dagger/the collector can emit it in, on the real path:
// one decode of the line, then the attribute reader.
func TestDecodeLogLineVerbose(t *testing.T) {
	tests := []struct {
		name string
		line string
		want bool
	}{
		{"string true", `{"attributes":{"dagger.io/logs.verbose":"true"}}`, true},
		{"json bool true", `{"attributes":{"dagger.io/logs.verbose":true}}`, true},
		{"anyvalue bool", `{"attributes":{"dagger.io/logs.verbose":{"boolValue":true}}}`, true},
		{"anyvalue string", `{"attributes":{"dagger.io/logs.verbose":{"stringValue":"true"}}}`, true},
		{"string false", `{"attributes":{"dagger.io/logs.verbose":"false"}}`, false},
		{"json bool false", `{"attributes":{"dagger.io/logs.verbose":false}}`, false},
		{"anyvalue bool false", `{"attributes":{"dagger.io/logs.verbose":{"boolValue":false}}}`, false},
		{"attribute absent", `{"attributes":{"other":"true"}}`, false},
		{"no attributes", `{"body":"x"}`, false},
		{"not json", `true`, false},
		{"empty line", ``, false},
		{"unexpected type", `{"attributes":{"dagger.io/logs.verbose":42}}`, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := attrBoolValue(decodeLogLine(tc.line).Attributes[logVerboseAttr])
			if got != tc.want {
				t.Fatalf("verbose marker of %q = %v, want %v", tc.line, got, tc.want)
			}
		})
	}
}

// TestSearchTraceLogsVerboseFilter proves verbose records are hidden unless the
// request opts in, and never count toward the per-span counts.
func TestSearchTraceLogsVerboseFilter(t *testing.T) {
	base := time.Now().Add(-time.Hour).UnixNano()
	records := []searchRecord{
		{ts: base + 100, spanID: "span-a", line: "visible a"},
		{ts: base + 200, spanID: "span-a", line: `{"body":"verbose a","attributes":{"dagger.io/logs.verbose":"true"}}`},
		{ts: base + 300, spanID: "span-b", line: "visible b"},
		{ts: base + 400, spanID: "span-b", line: `{"body":"verbose b","attributes":{"dagger.io/logs.verbose":true}}`},
	}
	srv := lokiSearchServer(t, records)
	defer srv.Close()

	tests := []struct {
		name        string
		include     bool
		wantEntries int
		wantCounts  map[string]int64
	}{
		{
			name:        "verbose hidden by default",
			include:     false,
			wantEntries: 2,
			wantCounts:  map[string]int64{"span-a": 1, "span-b": 1},
		},
		{
			name:        "IncludeVerbose returns every record",
			include:     true,
			wantEntries: 4,
			wantCounts:  map[string]int64{"span-a": 2, "span-b": 2},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			page, err := NewLogsClient(srv.URL).SearchTraceLogs(context.Background(), searchTraceID, domain.LogSearchRequest{
				SpanIDs:        []string{"span-a", "span-b"},
				Start:          time.Unix(0, base),
				End:            time.Unix(0, base+1000),
				Limit:          10,
				IncludeCounts:  true,
				IncludeVerbose: tc.include,
			})
			if err != nil {
				t.Fatalf("SearchTraceLogs: %v", err)
			}
			if len(page.Entries) != tc.wantEntries {
				t.Fatalf("entries = %d, want %d (%+v)", len(page.Entries), tc.wantEntries, page.Entries)
			}
			for spanID, want := range tc.wantCounts {
				if page.Counts[spanID] != want {
					t.Fatalf("counts[%q] = %d, want %d (all=%v)", spanID, page.Counts[spanID], want, page.Counts)
				}
			}
			// The Verbose flag rides the returned entries.
			for _, e := range page.Entries {
				want := strings.Contains(e.Line, "verbose")
				if e.Verbose != want {
					t.Fatalf("entry %q verbose = %v, want %v", e.Line, e.Verbose, want)
				}
			}
		})
	}
}

// TestEngineInternalRecord proves the engine-internal classification on the
// JSON line shapes emitted by the collector: content-type payload records and
// empty/whitespace bodies are internal, while real text, records without a
// body field and non-JSON lines stay user logs.
func TestEngineInternalRecord(t *testing.T) {
	tests := []struct {
		name string
		line string
		want bool
	}{
		{
			name: "content type proto payload",
			line: `{"body":"ChV4eGgzOjJlYTcyOTA3NDQ2N2UxMGY=","attributes":{"dagger.io/content.type":"application/vnd.dagger.call+proto"}}`,
			want: true,
		},
		{
			name: "content type anyvalue",
			line: `{"body":"x","attributes":{"dagger.io/content.type":{"stringValue":"application/vnd.dagger.call+proto"}}}`,
			want: true,
		},
		{
			name: "empty body progress record",
			line: `{"body":"","attributes":{"dagger.io/progress.current":107}}`,
			want: true,
		},
		{
			name: "whitespace body",
			line: `{"body":"  \n\t","attributes":{}}`,
			want: true,
		},
		{
			name: "real text body",
			line: `{"body":"tests/integration/foo_test.go:1: error","attributes":{"stdio.stream":1}}`,
			want: false,
		},
		{
			name: "json object without body field",
			line: `{"attributes":{"foo":"bar"}}`,
			want: false,
		},
		{
			name: "non-json line stays a user log",
			line: `plain text line`,
			want: false,
		},
		{
			name: "json non-object line stays a user log",
			line: `true`,
			want: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := decodeLogLine(tc.line)
			if got := engineInternalRecord(rec); got != tc.want {
				t.Fatalf("engineInternalRecord(%q) = %v, want %v", tc.line, got, tc.want)
			}
		})
	}
}

// TestSearchTraceLogsInternalFilter proves engine-internal records are hidden
// unless the request opts in, and never count toward per-span counts; real
// stdout/stderr lines and non-JSON lines remain visible.
func TestSearchTraceLogsInternalFilter(t *testing.T) {
	base := time.Now().Add(-time.Hour).UnixNano()
	records := []searchRecord{
		{ts: base + 100, spanID: "span-a", line: `{"body":"real error line","attributes":{"stdio.stream":1}}`},
		{ts: base + 200, spanID: "span-a", line: `{"body":"ChV4eGgzOjJlYTcyOTA3NDQ2N2UxMGY=","attributes":{"dagger.io/content.type":"application/vnd.dagger.call+proto"}}`},
		{ts: base + 300, spanID: "span-b", line: `{"body":"","attributes":{"dagger.io/progress.current":107}}`},
		{ts: base + 400, spanID: "span-b", line: `{"body":"   ","attributes":{}}`},
		{ts: base + 500, spanID: "span-b", line: `raw non-json stdout error`},
	}
	srv := lokiSearchServer(t, records)
	defer srv.Close()

	tests := []struct {
		name        string
		include     bool
		wantEntries int
		wantCounts  map[string]int64
	}{
		{
			name:        "internal records hidden by default",
			include:     false,
			wantEntries: 2,
			wantCounts:  map[string]int64{"span-a": 1, "span-b": 1},
		},
		{
			name:        "IncludeVerbose returns every record",
			include:     true,
			wantEntries: 5,
			wantCounts:  map[string]int64{"span-a": 2, "span-b": 3},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			page, err := NewLogsClient(srv.URL).SearchTraceLogs(context.Background(), searchTraceID, domain.LogSearchRequest{
				SpanIDs:        []string{"span-a", "span-b"},
				Start:          time.Unix(0, base),
				End:            time.Unix(0, base+1000),
				Limit:          10,
				IncludeCounts:  true,
				IncludeVerbose: tc.include,
			})
			if err != nil {
				t.Fatalf("SearchTraceLogs: %v", err)
			}
			if len(page.Entries) != tc.wantEntries {
				t.Fatalf("entries = %d, want %d (%+v)", len(page.Entries), tc.wantEntries, page.Entries)
			}
			for spanID, want := range tc.wantCounts {
				if page.Counts[spanID] != want {
					t.Fatalf("counts[%q] = %d, want %d (all=%v)", spanID, page.Counts[spanID], want, page.Counts)
				}
			}
			internalSeen := 0
			for _, e := range page.Entries {
				if e.Internal {
					internalSeen++
				}
			}
			if tc.include && internalSeen != 3 {
				t.Fatalf("internal entries = %d, want 3 when IncludeVerbose", internalSeen)
			}
			if !tc.include && internalSeen != 0 {
				t.Fatalf("internal entries = %d, want 0 by default", internalSeen)
			}
		})
	}
}

// TestSearchTraceLogsEmptySpanSet pins the nil-vs-empty contract: a non-nil
// empty span set filters everything out (an all-internal trace at root focus),
// while a nil set means "no span filter".
func TestSearchTraceLogsEmptySpanSet(t *testing.T) {
	base := time.Now().Add(-time.Hour).UnixNano()
	records := []searchRecord{
		{ts: base + 100, spanID: "span-a", line: "a line"},
		{ts: base + 200, spanID: "span-b", line: "b line"},
	}
	srv := lokiSearchServer(t, records)
	defer srv.Close()

	client := NewLogsClient(srv.URL)
	empty, err := client.SearchTraceLogs(context.Background(), searchTraceID, domain.LogSearchRequest{
		SpanIDs: []string{},
		Start:   time.Unix(0, base),
		End:     time.Unix(0, base+1000),
		Limit:   10,
	})
	if err != nil {
		t.Fatalf("empty span set: %v", err)
	}
	if len(empty.Entries) != 0 {
		t.Fatalf("entries = %+v, want none (an empty non-nil span set filters everything)", empty.Entries)
	}
	if empty.Entries == nil {
		t.Fatal("entries is nil, want an empty slice (JSON contract: entries: [])")
	}
	if empty.Next != 0 {
		t.Fatalf("next = %d, want 0", empty.Next)
	}

	all, err := client.SearchTraceLogs(context.Background(), searchTraceID, domain.LogSearchRequest{
		SpanIDs: nil,
		Start:   time.Unix(0, base),
		End:     time.Unix(0, base+1000),
		Limit:   10,
	})
	if err != nil {
		t.Fatalf("nil span set: %v", err)
	}
	if len(all.Entries) != 2 {
		t.Fatalf("entries = %d, want 2 (nil span set means no filter)", len(all.Entries))
	}
}

// --- sliced scan (ADR-068) ------------------------------------------------

// callRange parses a recorded call's inclusive [start, end] window.
func callRange(t *testing.T, q url.Values) (start, end int64) {
	t.Helper()
	start, err := parseInt64(q.Get("start"))
	if err != nil {
		t.Fatalf("parse call start %q: %v", q.Get("start"), err)
	}
	end, err = parseInt64(q.Get("end"))
	if err != nil {
		t.Fatalf("parse call end %q: %v", q.Get("end"), err)
	}
	return start, end
}

// assertSlicedCalls pins the two slicing invariants on one scan's calls: every
// per-call range stays within logQuerySliceWindow, and consecutive calls tile the
// window without overlap or gap (half-open slices queried as inclusive [a, b-1]).
func assertSlicedCalls(t *testing.T, calls []url.Values) {
	t.Helper()
	if len(calls) == 0 {
		t.Fatal("no Loki calls recorded")
	}
	sliceNs := int64(logQuerySliceWindow)
	var prevEnd int64
	for i, q := range calls {
		start, end := callRange(t, q)
		if end-start >= sliceNs {
			t.Fatalf("call %d range = %d ns, want < %d ns (per-call range must be sliced)", i, end-start, sliceNs)
		}
		if i > 0 && start != prevEnd+1 {
			t.Fatalf("call %d start = %d, want %d (half-open slices: next start == prev end + 1)", i, start, prevEnd+1)
		}
		prevEnd = end
	}
}

// fixtures for the sliced scans: a 700 s window (three slices) with entries on
// the exact slice boundaries.
func slicedFixture(base int64) []searchRecord {
	const sec = int64(time.Second)
	return []searchRecord{
		{ts: base + 1*sec, spanID: "span-a", line: "s0-a"},
		{ts: base + 100*sec, spanID: "span-a", line: "s0-b"},
		{ts: base + 300*sec, spanID: "span-b", line: "boundary-300"}, // slice 1 start
		{ts: base + 450*sec, spanID: "span-b", line: "s1-a"},         // inside slice 1
		{ts: base + 600*sec, spanID: "span-c", line: "boundary-600"}, // slice 2 start
		{ts: base + 700*sec, spanID: "span-c", line: "window-end"},   // last ns of the window
	}
}

func TestLogSlices(t *testing.T) {
	const sec = int64(time.Second)
	sliceNs := int64(logQuerySliceWindow)
	tests := []struct {
		name         string
		start, end   int64
		wantSlices   int
		wantLastEnd  int64
		wantEmptyNow bool
	}{
		{name: "zero width window", start: 1000, end: 1000, wantSlices: 1, wantLastEnd: 1001},
		{name: "single slice", start: 0, end: 10 * sec, wantSlices: 1, wantLastEnd: 10*sec + 1},
		{name: "exact slice boundary", start: 0, end: sliceNs, wantSlices: 2, wantLastEnd: sliceNs + 1},
		{name: "three slices", start: 0, end: 700 * sec, wantSlices: 3, wantLastEnd: 700*sec + 1},
		{name: "inverted window", start: 500, end: 400, wantEmptyNow: true},
		// CWE-190: an end near math.MaxInt64 must not overflow the +1
		// exclusive bound or the start+sliceNs addition.
		{name: "int64 ceiling, one slice", start: math.MaxInt64 - 1000, end: math.MaxInt64, wantSlices: 1, wantLastEnd: math.MaxInt64},
		{name: "int64 ceiling, two slices", start: math.MaxInt64 - sliceNs - 5, end: math.MaxInt64, wantSlices: 2, wantLastEnd: math.MaxInt64},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			slices := logSlices(tc.start, tc.end)
			if tc.wantEmptyNow {
				if len(slices) != 0 {
					t.Fatalf("logSlices(%d, %d) = %v, want empty", tc.start, tc.end, slices)
				}
				return
			}
			if len(slices) != tc.wantSlices {
				t.Fatalf("logSlices(%d, %d) = %d slices, want %d", tc.start, tc.end, len(slices), tc.wantSlices)
			}
			if slices[0].Start != tc.start {
				t.Fatalf("first slice start = %d, want %d", slices[0].Start, tc.start)
			}
			if last := slices[len(slices)-1]; last.End != tc.wantLastEnd {
				t.Fatalf("last slice end = %d, want %d (endNs+1: exclusive bound of the inclusive window)", last.End, tc.wantLastEnd)
			}
			for i, sl := range slices {
				if sl.End <= sl.Start {
					t.Fatalf("slice %d = %+v is not half-open and non-empty", i, sl)
				}
				if sl.End-sl.Start > sliceNs {
					t.Fatalf("slice %d width = %d, want <= %d", i, sl.End-sl.Start, sliceNs)
				}
				if i > 0 && sl.Start != slices[i-1].End {
					t.Fatalf("slice %d start = %d, want %d (shared boundary)", i, sl.Start, slices[i-1].End)
				}
			}
		})
	}
}

// TestSearchTraceLogsSlicedBoundaries proves the scan is sliced (per-call range
// bound), that slices tile the window exactly, and that an entry sitting on a
// slice boundary is returned exactly once.
func TestSearchTraceLogsSlicedBoundaries(t *testing.T) {
	const sec = int64(time.Second)
	base := time.Now().Add(-time.Hour).UnixNano()
	records := slicedFixture(base)
	rec := &lokiCallRecorder{}
	srv := recordingLokiServer(t, records, rec)
	defer srv.Close()

	client := NewLogsClient(srv.URL)
	req := domain.LogSearchRequest{
		Start: time.Unix(0, base),
		End:   time.Unix(0, base+700*sec),
		Limit: 3, // forces paging across slices
	}

	var got []string
	for page := 0; ; page++ {
		if page > len(records) {
			t.Fatalf("paging did not terminate after %d pages", page)
		}
		res, err := client.SearchTraceLogs(context.Background(), searchTraceID, req)
		if err != nil {
			t.Fatalf("page %d: %v", page, err)
		}
		// A page resumed past the window end makes no Loki call at all.
		if calls := rec.take(); len(calls) > 0 {
			assertSlicedCalls(t, calls)
		}
		for _, e := range res.Entries {
			got = append(got, e.Line)
		}
		if res.Next == 0 {
			break
		}
		req.Cursor = res.Next
	}

	want := []string{"s0-a", "s0-b", "boundary-300", "s1-a", "boundary-600", "window-end"}
	if len(got) != len(want) {
		t.Fatalf("entries = %v, want %v (no duplicates, no gaps at slice boundaries)", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("entries = %v, want %v", got, want)
		}
	}
}

// TestSearchTraceLogsCursorAcrossSlices proves a resumed scan re-slices from its
// cursor and that the first call is bounded by the slice holding that cursor.
func TestSearchTraceLogsCursorAcrossSlices(t *testing.T) {
	const sec = int64(time.Second)
	base := time.Now().Add(-time.Hour).UnixNano()
	rec := &lokiCallRecorder{}
	srv := recordingLokiServer(t, slicedFixture(base), rec)
	defer srv.Close()

	cursor := base + 400*sec // inside slice 1 [base+300s, base+600s)
	page, err := NewLogsClient(srv.URL).SearchTraceLogs(context.Background(), searchTraceID, domain.LogSearchRequest{
		Start:  time.Unix(0, base),
		End:    time.Unix(0, base+700*sec),
		Cursor: cursor,
		Limit:  10,
	})
	if err != nil {
		t.Fatalf("SearchTraceLogs: %v", err)
	}
	calls := rec.take()
	if len(calls) == 0 {
		t.Fatal("no Loki calls recorded")
	}
	start, end := callRange(t, calls[0])
	if start != cursor {
		t.Fatalf("first call start = %d, want the cursor %d", start, cursor)
	}
	// Slices are anchored at the scan start, so the first call covers at most one
	// slice width from the cursor.
	if maxEnd := cursor + int64(logQuerySliceWindow) - 1; end > maxEnd {
		t.Fatalf("first call end = %d, want <= %d (one slice width from the cursor)", end, maxEnd)
	}
	if len(page.Entries) != 3 || page.Entries[0].Line != "s1-a" || page.Entries[1].Line != "boundary-600" || page.Entries[2].Line != "window-end" {
		t.Fatalf("entries = %+v, want [s1-a boundary-600 window-end] (strictly after the cursor)", page.Entries)
	}
	if page.Next != 0 {
		t.Fatalf("next = %d, want 0 (window covered)", page.Next)
	}
}

// TestSearchTraceLogsTerminatesAtWindowEnd proves the scan stops at the window
// end (no re-query past it) and that a cursor beyond the end makes no Loki call.
func TestSearchTraceLogsTerminatesAtWindowEnd(t *testing.T) {
	const sec = int64(time.Second)
	base := time.Now().Add(-time.Hour).UnixNano()
	rec := &lokiCallRecorder{}
	srv := recordingLokiServer(t, slicedFixture(base), rec)
	defer srv.Close()

	client := NewLogsClient(srv.URL)
	page, err := client.SearchTraceLogs(context.Background(), searchTraceID, domain.LogSearchRequest{
		Start: time.Unix(0, base),
		End:   time.Unix(0, base+700*sec),
		Limit: 100,
	})
	if err != nil {
		t.Fatalf("SearchTraceLogs: %v", err)
	}
	calls := rec.take()
	if want := len(logSlices(base, base+700*sec)); len(calls) != want {
		t.Fatalf("Loki calls = %d, want exactly %d (one per slice, none past the end)", len(calls), want)
	}
	if page.Next != 0 {
		t.Fatalf("next = %d, want 0 (window covered)", page.Next)
	}

	beyond, err := client.SearchTraceLogs(context.Background(), searchTraceID, domain.LogSearchRequest{
		Start:  time.Unix(0, base),
		End:    time.Unix(0, base+700*sec),
		Cursor: base + 700*sec + 1,
		Limit:  100,
	})
	if err != nil {
		t.Fatalf("cursor beyond end: %v", err)
	}
	if hits := len(rec.take()); hits != 0 {
		t.Fatalf("Loki calls = %d, want 0 for a cursor past the window end", hits)
	}
	if beyond.Entries == nil || len(beyond.Entries) != 0 {
		t.Fatalf("entries = %#v, want an empty non-nil slice", beyond.Entries)
	}
	if beyond.Next != 0 {
		t.Fatalf("next = %d, want 0", beyond.Next)
	}
}

// slowSliceServer serves the fixtures but delays every call whose start is at or
// after slowFrom, so a short client timeout fires on that slice only.
func slowSliceServer(t *testing.T, records []searchRecord, rec *lokiCallRecorder, slowFrom int64) *httptest.Server {
	t.Helper()
	handler := newLokiSearchHandler(records, rec)
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start, _ := parseInt64(r.URL.Query().Get("start"))
		if start >= slowFrom {
			time.Sleep(300 * time.Millisecond)
		}
		handler.ServeHTTP(w, r)
	}))
}

// TestSearchTraceLogsSliceTimeoutDegradation pins the partial-page rule: a slice
// that times out mid-scan returns the entries gathered so far with a resume
// cursor; only a scan that gathered nothing surfaces the sentinel.
func TestSearchTraceLogsSliceTimeoutDegradation(t *testing.T) {
	const sec = int64(time.Second)
	base := time.Now().Add(-time.Hour).UnixNano()
	records := []searchRecord{
		{ts: base + 100*sec, spanID: "span-a", line: "s0-a"},
		{ts: base + 400*sec, spanID: "span-b", line: "s1-a"},
		{ts: base + 650*sec, spanID: "span-c", line: "s2-a"},
	}

	t.Run("late slice fails, entries kept", func(t *testing.T) {
		rec := &lokiCallRecorder{}
		srv := slowSliceServer(t, records, rec, base+600*sec)
		defer srv.Close()

		client := NewLogsClient(srv.URL)
		client.httpClient.Timeout = 50 * time.Millisecond
		page, err := client.SearchTraceLogs(context.Background(), searchTraceID, domain.LogSearchRequest{
			Start: time.Unix(0, base),
			End:   time.Unix(0, base+700*sec),
			Limit: 100,
		})
		if err != nil {
			t.Fatalf("SearchTraceLogs: %v, want a partial page with nil error", err)
		}
		if len(page.Entries) != 2 || page.Entries[0].Line != "s0-a" || page.Entries[1].Line != "s1-a" {
			t.Fatalf("entries = %+v, want the slices gathered before the failure", page.Entries)
		}
		if want := base + 600*sec; page.Next != want {
			t.Fatalf("next = %d, want %d (resume at the failed slice)", page.Next, want)
		}
	})

	t.Run("first slice fails, sentinel surfaces", func(t *testing.T) {
		rec := &lokiCallRecorder{}
		srv := slowSliceServer(t, records, rec, base)
		defer srv.Close()

		client := NewLogsClient(srv.URL)
		client.httpClient.Timeout = 50 * time.Millisecond
		page, err := client.SearchTraceLogs(context.Background(), searchTraceID, domain.LogSearchRequest{
			Start: time.Unix(0, base),
			End:   time.Unix(0, base+700*sec),
			Limit: 100,
		})
		if !errors.Is(err, domain.ErrLogQueryTimeout) {
			t.Fatalf("err = %v, want ErrLogQueryTimeout", err)
		}
		if len(page.Entries) != 0 {
			t.Fatalf("entries = %+v, want none", page.Entries)
		}
	})
}

// TestSearchTraceLogsSlicedEqualsGroundTruth is the equivalence guard: paging the
// sliced scan to exhaustion returns exactly the fixture, once each, ascending.
func TestSearchTraceLogsSlicedEqualsGroundTruth(t *testing.T) {
	const sec = int64(time.Second)
	base := time.Now().Add(-time.Hour).UnixNano()
	records := slicedFixture(base)
	srv := lokiSearchServer(t, records)
	defer srv.Close()
	client := NewLogsClient(srv.URL)

	var got []string
	req := domain.LogSearchRequest{Start: time.Unix(0, base), End: time.Unix(0, base+700*sec), Limit: 2}
	for page := 0; ; page++ {
		if page > len(records) {
			t.Fatalf("paging did not terminate after %d pages", page)
		}
		res, err := client.SearchTraceLogs(context.Background(), searchTraceID, req)
		if err != nil {
			t.Fatalf("page %d: %v", page, err)
		}
		for _, e := range res.Entries {
			got = append(got, e.Line)
		}
		if res.Next == 0 {
			break
		}
		req.Cursor = res.Next
	}
	want := make([]string, 0, len(records))
	for _, r := range records { // already ascending by construction
		want = append(want, r.line)
	}
	if len(got) != len(want) {
		t.Fatalf("entries = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("entries = %v, want %v", got, want)
		}
	}

	// A single-slice window returns only the entries inside it: slicing neither
	// adds nor drops entries.
	single, err := client.SearchTraceLogs(context.Background(), searchTraceID, domain.LogSearchRequest{
		Start: time.Unix(0, base+300*sec),
		End:   time.Unix(0, base+500*sec),
		Limit: 100,
	})
	if err != nil {
		t.Fatalf("single-slice window: %v", err)
	}
	if len(single.Entries) != 2 || single.Entries[0].Line != "boundary-300" || single.Entries[1].Line != "s1-a" {
		t.Fatalf("entries = %+v, want [boundary-300 s1-a]", single.Entries)
	}
}

// TestQueryTraceLogsSliced proves /logs is sliced too, returns the first `limit`
// entries and degrades to a partial list instead of erroring.
func TestQueryTraceLogsSliced(t *testing.T) {
	const sec = int64(time.Second)
	base := time.Now().Add(-time.Hour).UnixNano()
	records := slicedFixture(base)

	t.Run("sliced forward fetch", func(t *testing.T) {
		rec := &lokiCallRecorder{}
		srv := recordingLokiServer(t, records, rec)
		defer srv.Close()

		entries, err := NewLogsClient(srv.URL).QueryTraceLogs(searchTraceID, time.Unix(0, base), time.Unix(0, base+700*sec), 1000)
		if err != nil {
			t.Fatalf("QueryTraceLogs: %v", err)
		}
		assertSlicedCalls(t, rec.take())
		if len(entries) != len(records) {
			t.Fatalf("entries = %d, want %d", len(entries), len(records))
		}
		for i, r := range records {
			if entries[i].Line != r.line {
				t.Fatalf("entries[%d] = %q, want %q (ascending)", i, entries[i].Line, r.line)
			}
		}
	})

	t.Run("limit stops mid-window", func(t *testing.T) {
		rec := &lokiCallRecorder{}
		srv := recordingLokiServer(t, records, rec)
		defer srv.Close()

		entries, err := NewLogsClient(srv.URL).QueryTraceLogs(searchTraceID, time.Unix(0, base), time.Unix(0, base+700*sec), 2)
		if err != nil {
			t.Fatalf("QueryTraceLogs: %v", err)
		}
		if len(entries) != 2 || entries[0].Line != "s0-a" || entries[1].Line != "s0-b" {
			t.Fatalf("entries = %+v, want the first 2 of the window", entries)
		}
	})

	t.Run("late slice fails, partial list kept", func(t *testing.T) {
		rec := &lokiCallRecorder{}
		srv := slowSliceServer(t, records, rec, base+600*sec)
		defer srv.Close()

		client := NewLogsClient(srv.URL)
		client.httpClient.Timeout = 50 * time.Millisecond
		entries, err := client.QueryTraceLogs(searchTraceID, time.Unix(0, base), time.Unix(0, base+700*sec), 1000)
		if err != nil {
			t.Fatalf("QueryTraceLogs: %v, want a partial list with nil error", err)
		}
		if len(entries) != 4 {
			t.Fatalf("entries = %d, want the 4 gathered before the failure (%+v)", len(entries), entries)
		}
	})

	t.Run("first slice fails, sentinel surfaces", func(t *testing.T) {
		rec := &lokiCallRecorder{}
		srv := slowSliceServer(t, records, rec, base)
		defer srv.Close()

		client := NewLogsClient(srv.URL)
		client.httpClient.Timeout = 50 * time.Millisecond
		if _, err := client.QueryTraceLogs(searchTraceID, time.Unix(0, base), time.Unix(0, base+700*sec), 1000); !errors.Is(err, domain.ErrLogQueryTimeout) {
			t.Fatalf("err = %v, want ErrLogQueryTimeout", err)
		}
	})
}

// TestSearchTraceLogsDeadlineSentinel proves a timing-out Loki answers with the
// timeout sentinel (mapped to 504), never a generic failure.
func TestSearchTraceLogsDeadlineSentinel(t *testing.T) {
	base := time.Now().Add(-time.Hour).UnixNano()
	srv := slowSliceServer(t, slicedFixture(base), nil, base)
	defer srv.Close()

	client := NewLogsClient(srv.URL)
	client.httpClient.Timeout = 50 * time.Millisecond
	_, err := client.SearchTraceLogs(context.Background(), searchTraceID, domain.LogSearchRequest{
		Start: time.Unix(0, base),
		End:   time.Unix(0, base+int64(time.Second)),
		Limit: 10,
	})
	if !errors.Is(err, domain.ErrLogQueryTimeout) {
		t.Fatalf("err = %v, want ErrLogQueryTimeout", err)
	}
}

// TestQueryTraceLogsUpstreamSentinel proves a non-200 Loki answers with the
// upstream-unavailable sentinel (mapped to 502) on both log paths.
func TestQueryTraceLogsUpstreamSentinel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()

	client := NewLogsClient(srv.URL)
	base := time.Now().Add(-time.Hour).UnixNano()
	if _, err := client.QueryTraceLogs(searchTraceID, time.Unix(0, base), time.Unix(0, base+int64(time.Second)), 10); !errors.Is(err, domain.ErrLogUpstreamUnavailable) {
		t.Fatalf("QueryTraceLogs err = %v, want ErrLogUpstreamUnavailable", err)
	}
	_, err := client.SearchTraceLogs(context.Background(), searchTraceID, domain.LogSearchRequest{
		Start: time.Unix(0, base),
		End:   time.Unix(0, base+int64(time.Second)),
		Limit: 10,
	})
	if !errors.Is(err, domain.ErrLogUpstreamUnavailable) {
		t.Fatalf("SearchTraceLogs err = %v, want ErrLogUpstreamUnavailable", err)
	}
}

// --- request-amplification bounds (CWE-400) --------------------------------

// TestSearchTraceLogsSpanClamped pins the DoS bound on /search: an explicit
// window (or a far-past cursor) wider than maxLogQuerySpan is narrowed to its
// most recent maxLogQuerySpan, so one authenticated request can never multiply
// into millions of Loki calls (start=1, end=now would otherwise slice ~56
// years into ~5.7M query_range calls plus a ~90 MB slice allocation).
func TestSearchTraceLogsSpanClamped(t *testing.T) {
	endNs := time.Now().Add(-time.Hour).UnixNano()
	clampedStart := endNs - int64(maxLogQuerySpan)

	rec := &lokiCallRecorder{}
	srv := recordingLokiServer(t, nil, rec)
	defer srv.Close()

	page, err := NewLogsClient(srv.URL).SearchTraceLogs(context.Background(), searchTraceID, domain.LogSearchRequest{
		Start:  time.Unix(0, 1), // the epoch: a 56-year window without the clamp
		End:    time.Unix(0, endNs),
		Cursor: 1, // a far-past cursor must not widen the scan either
		Limit:  10,
	})
	if err != nil {
		t.Fatalf("SearchTraceLogs: %v", err)
	}
	calls := rec.take()
	if want := len(logSlices(clampedStart, endNs)); len(calls) != want {
		t.Fatalf("Loki calls = %d, want %d (the window must be clamped to maxLogQuerySpan)", len(calls), want)
	}
	if len(calls) > int(int64(maxLogQuerySpan)/int64(logQuerySliceWindow))+2 {
		t.Fatalf("Loki calls = %d, want bounded by the maxLogQuerySpan slice count", len(calls))
	}
	if start, _ := callRange(t, calls[0]); start != clampedStart {
		t.Fatalf("first call start = %d, want the clamped window start %d", start, clampedStart)
	}
	if len(page.Entries) != 0 || page.Next != 0 {
		t.Fatalf("page = %+v, want empty and terminal over an empty window", page)
	}
}

// TestQueryTraceLogsSpanClamped pins the same DoS bound on /logs
// (QueryTraceLogs has no caller-supplied deadline, so the clamp is the only
// bound on the slice loop).
func TestQueryTraceLogsSpanClamped(t *testing.T) {
	endNs := time.Now().Add(-time.Hour).UnixNano()
	clampedStart := endNs - int64(maxLogQuerySpan)

	rec := &lokiCallRecorder{}
	srv := recordingLokiServer(t, nil, rec)
	defer srv.Close()

	entries, err := NewLogsClient(srv.URL).QueryTraceLogs(searchTraceID, time.Unix(0, 1), time.Unix(0, endNs), 100)
	if err != nil {
		t.Fatalf("QueryTraceLogs: %v", err)
	}
	calls := rec.take()
	if want := len(logSlices(clampedStart, endNs)); len(calls) != want {
		t.Fatalf("Loki calls = %d, want %d (the window must be clamped to maxLogQuerySpan)", len(calls), want)
	}
	if start, _ := callRange(t, calls[0]); start != clampedStart {
		t.Fatalf("first call start = %d, want the clamped window start %d", start, clampedStart)
	}
	if len(entries) != 0 {
		t.Fatalf("entries = %+v, want none", entries)
	}
}

// TestQueryTraceLogsScanDeadline pins the whole-scan bound of /logs: the fetch
// is capped by logsFetchDeadline, degrading to the partial list gathered so
// far (nil error) — or the timeout sentinel when nothing was gathered.
func TestQueryTraceLogsScanDeadline(t *testing.T) {
	const sec = int64(time.Second)
	base := time.Now().Add(-time.Hour).UnixNano()
	records := []searchRecord{
		{ts: base + 1*sec, spanID: "span-a", line: "early"},
		{ts: base + 601*sec, spanID: "span-b", line: "late"},
	}

	// hangSliceServer serves the fixtures for the first slice and holds every
	// later slice open until the scan deadline cancels the request.
	hangSliceServer := func(t *testing.T) *httptest.Server {
		t.Helper()
		handler := newLokiSearchHandler(records, nil)
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start, _ := parseInt64(r.URL.Query().Get("start"))
			if start >= base+int64(logQuerySliceWindow) {
				<-r.Context().Done() // the scan deadline cancels the client
				return
			}
			handler.ServeHTTP(w, r)
		}))
	}

	origDeadline := logsFetchDeadline
	logsFetchDeadline = 250 * time.Millisecond // test-only override
	t.Cleanup(func() { logsFetchDeadline = origDeadline })

	t.Run("deadline degrades to the partial list", func(t *testing.T) {
		srv := hangSliceServer(t)
		defer srv.Close()

		entries, err := NewLogsClient(srv.URL).QueryTraceLogs(searchTraceID, time.Unix(0, base), time.Unix(0, base+700*sec), 1000)
		if err != nil {
			t.Fatalf("QueryTraceLogs: %v, want the partial list with a nil error", err)
		}
		if len(entries) != 1 || entries[0].Line != "early" {
			t.Fatalf("entries = %+v, want the entries gathered before the deadline", entries)
		}
	})

	t.Run("deadline before anything gathered surfaces the sentinel", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}))
		defer srv.Close()

		if _, err := NewLogsClient(srv.URL).QueryTraceLogs(searchTraceID, time.Unix(0, base), time.Unix(0, base+700*sec), 1000); !errors.Is(err, domain.ErrLogQueryTimeout) {
			t.Fatalf("err = %v, want ErrLogQueryTimeout", err)
		}
	})
}

// --- fill-until-page-full budget -----------------------------------------

// noisyRecords builds n ascending records (one microsecond apart, starting at
// base) on spanID, with distinct lines so pagination can be checked for
// duplicates and gaps.
func noisyRecords(base int64, n int, spanID, prefix string) []searchRecord {
	records := make([]searchRecord, 0, n)
	for i := 0; i < n; i++ {
		records = append(records, searchRecord{
			ts:     base + int64(i)*int64(time.Microsecond),
			spanID: spanID,
			line:   fmt.Sprintf("%s-%d", prefix, i),
		})
	}
	return records
}

// verboseLine is a lokiexporter-shaped line carrying the dagger -v marker.
func verboseLine(body string) string {
	return fmt.Sprintf(`{"body":%q,"attributes":{"%s":"true"}}`, body, logVerboseAttr)
}

// TestSearchTraceLogsScansPastNoise proves a page is filled even when the
// matching logs sit behind more internal-span and verbose records than the old
// fixed 5000-entry cap: the fill budget grows with the page size instead of
// cutting the scan short.
func TestSearchTraceLogsScansPastNoise(t *testing.T) {
	base := time.Now().Add(-time.Hour).UnixNano()
	ts := base
	next := func() int64 { ts += int64(time.Microsecond); return ts }

	records := make([]searchRecord, 0, 6503)
	records = append(records, noisyRecords(base, 6000, "internal", "internal noise")...)
	ts = records[len(records)-1].ts
	for i := 0; i < 500; i++ {
		records = append(records, searchRecord{ts: next(), spanID: "span-a", line: verboseLine(fmt.Sprintf("verbose error %d", i))})
	}
	for i := 0; i < 3; i++ {
		records = append(records, searchRecord{ts: next(), spanID: "span-a", line: fmt.Sprintf("visible error %d", i)})
	}

	srv := lokiSearchServer(t, records)
	defer srv.Close()

	page, err := NewLogsClient(srv.URL).SearchTraceLogs(context.Background(), searchTraceID, domain.LogSearchRequest{
		SpanIDs:       []string{"span-a"},
		Query:         "error",
		Mode:          domain.LogSearchContains,
		Start:         time.Unix(0, base),
		End:           time.Unix(0, ts),
		Limit:         100,
		IncludeCounts: true,
	})
	if err != nil {
		t.Fatalf("SearchTraceLogs: %v", err)
	}
	if len(page.Entries) != 3 {
		t.Fatalf("entries = %d, want 3 matches behind %d noise records", len(page.Entries), len(records)-3)
	}
	if page.Scan.Scanned != len(records) {
		t.Fatalf("scanned = %d, want %d (every raw record, filtered or not)", page.Scan.Scanned, len(records))
	}
	if !page.Scan.Complete || page.Scan.Reason != "" {
		t.Fatalf("scan = %+v, want complete with no reason (window covered)", page.Scan)
	}
	if page.Counts["span-a"] != 3 {
		t.Fatalf("counts = %v, want exactly 3 for span-a", page.Counts)
	}
}

// TestSearchTraceLogsFillBudgetBound pins the hard budget bound in the middle of
// a single 5-minute slice: batches are cut to the remaining budget, so neither
// the requested Loki limits nor the raw entries examined can exceed it.
func TestSearchTraceLogsFillBudgetBound(t *testing.T) {
	base := time.Now().Add(-time.Hour).UnixNano()
	records := noisyRecords(base, 20000, "span-a", "plain line")
	end := time.Unix(0, records[len(records)-1].ts+1)

	tests := []struct {
		name       string
		limit      int
		wantBudget int
	}{
		// 100 raw entries per match, floored at logSearchMinScan: five exact
		// batches of logSearchBatch.
		{name: "floor budget, exact batches", limit: 1, wantBudget: logSearchMinScan},
		// 55*100 = 5500: the last batch is truncated by the budget.
		{name: "budget truncates the last batch", limit: 55, wantBudget: 5500},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := &lokiCallRecorder{}
			srv := recordingLokiServer(t, records, rec)
			defer srv.Close()

			page, err := NewLogsClient(srv.URL).SearchTraceLogs(context.Background(), searchTraceID, domain.LogSearchRequest{
				Query: "no-such-text",
				Mode:  domain.LogSearchContains,
				Start: time.Unix(0, base),
				End:   end,
				Limit: tc.limit,
			})
			if err != nil {
				t.Fatalf("SearchTraceLogs: %v", err)
			}
			if len(page.Entries) != 0 {
				t.Fatalf("entries = %d, want 0", len(page.Entries))
			}
			if page.Scan.Scanned != tc.wantBudget {
				t.Fatalf("scanned = %d, want exactly the %d-entry budget", page.Scan.Scanned, tc.wantBudget)
			}
			if page.Scan.Complete {
				t.Fatal("complete = true, want false (budget stopped the scan)")
			}
			if page.Scan.Reason != domain.LogSearchReasonScanBudget {
				t.Fatalf("reason = %q, want %q", page.Scan.Reason, domain.LogSearchReasonScanBudget)
			}
			if page.Next == 0 {
				t.Fatal("next = 0, want a resume cursor")
			}

			var requested int
			for _, q := range rec.take() {
				n, err := parseInt64(q.Get("limit"))
				if err != nil {
					t.Fatalf("parse limit %q: %v", q.Get("limit"), err)
				}
				requested += int(n)
			}
			if requested != tc.wantBudget {
				t.Fatalf("sum of requested Loki limits = %d, want the budget %d (batches must be cut to fit)", requested, tc.wantBudget)
			}
		})
	}
}

// TestSearchTraceLogsBudgetAtSliceEnd pins the completeness verdict when the
// budget runs out exactly on the last slice. A scan that consumed every entry
// of the window is complete with exact counts (regression: the budget break
// used to precede the window-coverage check, so a fully covered window was
// reported as scan_budget), while a budget spent mid-slice stays incomplete.
func TestSearchTraceLogsBudgetAtSliceEnd(t *testing.T) {
	base := time.Now().Add(-time.Hour).UnixNano()

	tests := []struct {
		name         string
		total        int
		wantScanned  int
		wantCount    int64
		wantComplete bool
		wantReason   string
	}{
		{
			// The window holds exactly one budget of raw entries: the fifth
			// batch ends on the window's last entry and spends the budget.
			name:         "budget ends exactly at the window end",
			total:        logSearchMinScan,
			wantScanned:  logSearchMinScan,
			wantCount:    logSearchMinScan,
			wantComplete: true,
		},
		{
			// The same budget inside a longer window stops mid-slice.
			name:        "budget spent mid-slice stays incomplete",
			total:       20000,
			wantScanned: logSearchMinScan,
			wantCount:   logSearchMinScan,
			wantReason:  domain.LogSearchReasonScanBudget,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			records := noisyRecords(base, tc.total, "span-a", "needle")
			end := time.Unix(0, records[len(records)-1].ts)
			srv := lokiSearchServer(t, records)
			defer srv.Close()

			page, err := NewLogsClient(srv.URL).SearchTraceLogs(context.Background(), searchTraceID, domain.LogSearchRequest{
				Query:         "needle",
				Mode:          domain.LogSearchContains,
				Start:         time.Unix(0, base),
				End:           end,
				Limit:         10,
				IncludeCounts: true,
			})
			if err != nil {
				t.Fatalf("SearchTraceLogs: %v", err)
			}
			if len(page.Entries) != 10 {
				t.Fatalf("entries = %d, want the 10-entry page", len(page.Entries))
			}
			if page.Scan.Scanned != tc.wantScanned {
				t.Fatalf("scanned = %d, want %d (the whole budget)", page.Scan.Scanned, tc.wantScanned)
			}
			if page.Scan.Complete != tc.wantComplete {
				t.Fatalf("complete = %v, want %v", page.Scan.Complete, tc.wantComplete)
			}
			if page.Scan.Reason != tc.wantReason {
				t.Fatalf("reason = %q, want %q", page.Scan.Reason, tc.wantReason)
			}
			if page.Counts["span-a"] != tc.wantCount {
				t.Fatalf("counts = %v, want exactly %d for span-a", page.Counts, tc.wantCount)
			}
		})
	}
}

// TestSearchTraceLogsCountsComplete pins exact counts when the whole window was
// covered: Scan.Complete is true and Counts sums to every match.
func TestSearchTraceLogsCountsComplete(t *testing.T) {
	base := time.Now().Add(-time.Hour).UnixNano()
	records := []searchRecord{
		{ts: base + 100, spanID: "span-a", line: "error one"},
		{ts: base + 200, spanID: "span-a", line: "ok"},
		{ts: base + 300, spanID: "span-b", line: "error two"},
		{ts: base + 400, spanID: "span-b", line: "error three"},
	}
	srv := lokiSearchServer(t, records)
	defer srv.Close()

	page, err := NewLogsClient(srv.URL).SearchTraceLogs(context.Background(), searchTraceID, domain.LogSearchRequest{
		Query:         "error",
		Mode:          domain.LogSearchContains,
		Start:         time.Unix(0, base),
		End:           time.Unix(0, base+1000),
		Limit:         10,
		IncludeCounts: true,
	})
	if err != nil {
		t.Fatalf("SearchTraceLogs: %v", err)
	}
	if !page.Scan.Complete {
		t.Fatalf("scan = %+v, want complete (the 1µs window fits in one slice)", page.Scan)
	}
	if page.Scan.Reason != "" {
		t.Fatalf("reason = %q, want empty when complete", page.Scan.Reason)
	}
	if page.Scan.Scanned != len(records) {
		t.Fatalf("scanned = %d, want %d", page.Scan.Scanned, len(records))
	}
	var sum int64
	for _, n := range page.Counts {
		sum += n
	}
	if sum != 3 {
		t.Fatalf("counts = %v (sum %d), want 3 matching logs", page.Counts, sum)
	}
}

// TestSearchTraceLogsCountsPartialOnBudget pins the honest lower bound: when the
// counting budget runs out the page reports incomplete counts with a reason,
// and counting stops at logSearchCountScan raw entries.
func TestSearchTraceLogsCountsPartialOnBudget(t *testing.T) {
	const total = 20000
	base := time.Now().Add(-time.Hour).UnixNano()
	records := noisyRecords(base, total, "span-a", "plain line")
	for i := 0; i < total; i += 100 { // 200 matches, one every 100 records
		records[i].line = fmt.Sprintf("needle %d", i)
	}
	end := time.Unix(0, records[len(records)-1].ts+1)

	srv := lokiSearchServer(t, records)
	defer srv.Close()

	page, err := NewLogsClient(srv.URL).SearchTraceLogs(context.Background(), searchTraceID, domain.LogSearchRequest{
		Query:         "needle",
		Mode:          domain.LogSearchContains,
		Start:         time.Unix(0, base),
		End:           end,
		Limit:         10,
		IncludeCounts: true,
	})
	if err != nil {
		t.Fatalf("SearchTraceLogs: %v", err)
	}
	if len(page.Entries) != 10 {
		t.Fatalf("entries = %d, want the 10-entry page", len(page.Entries))
	}
	if page.Scan.Complete {
		t.Fatal("complete = true, want false (the window holds 200 matches)")
	}
	if page.Scan.Reason != domain.LogSearchReasonScanBudget {
		t.Fatalf("reason = %q, want %q", page.Scan.Reason, domain.LogSearchReasonScanBudget)
	}
	if page.Scan.Scanned != logSearchCountScan {
		t.Fatalf("scanned = %d, want counting capped at logSearchCountScan=%d", page.Scan.Scanned, logSearchCountScan)
	}
	var sum int64
	for _, n := range page.Counts {
		sum += n
	}
	if want := int64(logSearchCountScan / 100); sum != want {
		t.Fatalf("counts sum = %d, want %d (every 100th record up to the counting cap)", sum, want)
	}
}

// TestSearchTraceLogsPageFullStopsOrCounts pins the load-more fast path: a full
// page without counts stops on the batch that filled it, while with counts the
// scan keeps going until the counting cap.
func TestSearchTraceLogsPageFullStopsOrCounts(t *testing.T) {
	const total = 20000
	base := time.Now().Add(-time.Hour).UnixNano()
	records := noisyRecords(base, total, "span-a", "plain line")
	for i := 0; i < 20; i++ { // the page fills inside the first batch
		records[i].line = fmt.Sprintf("needle %d", i)
	}
	end := time.Unix(0, records[len(records)-1].ts+1)

	srv := lokiSearchServer(t, records)
	defer srv.Close()

	tests := []struct {
		name          string
		includeCounts bool
		wantScanned   int
		wantCountSum  int64
		wantReason    string
	}{
		{
			name:         "no counts stops at the filling batch",
			wantScanned:  logSearchBatch,
			wantCountSum: 0,
			wantReason:   domain.LogSearchReasonPageFull,
		},
		{
			// Counting is allowed to continue, but only to logSearchCountScan
			// raw entries: the page verdict is then the budget, not the page.
			name:          "counts continue to the counting cap",
			includeCounts: true,
			wantScanned:   logSearchCountScan,
			wantCountSum:  20,
			wantReason:    domain.LogSearchReasonScanBudget,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			page, err := NewLogsClient(srv.URL).SearchTraceLogs(context.Background(), searchTraceID, domain.LogSearchRequest{
				Query:         "needle",
				Mode:          domain.LogSearchContains,
				Start:         time.Unix(0, base),
				End:           end,
				Limit:         10,
				IncludeCounts: tc.includeCounts,
			})
			if err != nil {
				t.Fatalf("SearchTraceLogs: %v", err)
			}
			if len(page.Entries) != 10 {
				t.Fatalf("entries = %d, want 10", len(page.Entries))
			}
			if page.Scan.Scanned != tc.wantScanned {
				t.Fatalf("scanned = %d, want %d", page.Scan.Scanned, tc.wantScanned)
			}
			if page.Scan.Complete {
				t.Fatal("complete = true, want false")
			}
			if page.Scan.Reason != tc.wantReason {
				t.Fatalf("reason = %q, want %q", page.Scan.Reason, tc.wantReason)
			}
			var sum int64
			for _, n := range page.Counts {
				sum += n
			}
			if sum != tc.wantCountSum {
				t.Fatalf("counts sum = %d, want %d", sum, tc.wantCountSum)
			}
		})
	}
}

// TestSearchTraceLogsResumesAfterBudget is the equivalence guard for the budget
// path: paging a sparse match set to exhaustion returns every match exactly
// once, ascending, with no gap even though pages stop on the budget.
func TestSearchTraceLogsResumesAfterBudget(t *testing.T) {
	const total = 20000
	base := time.Now().Add(-time.Hour).UnixNano()
	records := noisyRecords(base, total, "span-a", "plain line")
	want := []string{}
	for i := 0; i < total; i += 1000 { // 20 matches, one every 1000 records
		records[i].line = fmt.Sprintf("needle %d", i)
		want = append(want, records[i].line)
	}
	end := time.Unix(0, records[len(records)-1].ts+1)

	srv := lokiSearchServer(t, records)
	defer srv.Close()
	client := NewLogsClient(srv.URL)

	var got []string
	budgetHits := 0
	req := domain.LogSearchRequest{
		Query: "needle",
		Mode:  domain.LogSearchContains,
		Start: time.Unix(0, base),
		End:   end,
		Limit: 10,
	}
	for page := 0; ; page++ {
		if page > 60 {
			t.Fatalf("paging did not terminate after %d pages (got %d of %d matches)", page, len(got), len(want))
		}
		res, err := client.SearchTraceLogs(context.Background(), searchTraceID, req)
		if err != nil {
			t.Fatalf("page %d: %v", page, err)
		}
		if res.Scan.Reason == domain.LogSearchReasonScanBudget {
			budgetHits++
		}
		for _, e := range res.Entries {
			got = append(got, e.Line)
		}
		if res.Next == 0 {
			if !res.Scan.Complete {
				t.Fatalf("page %d: next = 0 but scan = %+v, want complete", page, res.Scan)
			}
			break
		}
		req.Cursor = res.Next
	}

	if budgetHits == 0 {
		t.Fatal("no page was cut by the budget; the fixture no longer exercises resumption")
	}
	if len(got) != len(want) {
		t.Fatalf("matches = %d (%v), want %d (%v)", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("match %d = %q, want %q (no duplicate, no gap)", i, got[i], want[i])
		}
	}
}

// TestSearchTraceLogsDegradesAfterProgress pins the partial-page rule for a
// failed slice that follows a slice with raw entries but no match: the caller
// gets a page with a reason instead of an error. Only a failure before any raw
// entry was examined surfaces the sentinel.
func TestSearchTraceLogsDegradesAfterProgress(t *testing.T) {
	const sec = int64(time.Second)
	base := time.Now().Add(-time.Hour).UnixNano()
	records := []searchRecord{
		{ts: base + 100*sec, spanID: "span-a", line: "diagnostic a"},
		{ts: base + 200*sec, spanID: "span-a", line: "diagnostic b"},
		{ts: base + 400*sec, spanID: "span-b", line: "later"},
	}
	failFrom := base + 300*sec // slice 1 is held open, then fails

	tests := []struct {
		name       string
		handler    http.Handler
		wantReason string
	}{
		{
			name: "timeout after progress",
			handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				start, _ := parseInt64(r.URL.Query().Get("start"))
				if start >= failFrom {
					time.Sleep(300 * time.Millisecond)
				}
				newLokiSearchHandler(records, nil).ServeHTTP(w, r)
			}),
			wantReason: domain.LogSearchReasonTimeout,
		},
		{
			name: "upstream failure after progress",
			handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				start, _ := parseInt64(r.URL.Query().Get("start"))
				if start >= failFrom {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				newLokiSearchHandler(records, nil).ServeHTTP(w, r)
			}),
			wantReason: domain.LogSearchReasonUpstream,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			defer srv.Close()

			client := NewLogsClient(srv.URL)
			client.httpClient.Timeout = 50 * time.Millisecond // fires on the slow slice
			page, err := client.SearchTraceLogs(context.Background(), searchTraceID, domain.LogSearchRequest{
				Query: "no-such-text", // zero matches: the scan must degrade on progress alone
				Mode:  domain.LogSearchContains,
				Start: time.Unix(0, base),
				End:   time.Unix(0, base+700*sec),
				Limit: 100,
			})
			if err != nil {
				t.Fatalf("SearchTraceLogs: %v, want a partial page", err)
			}
			if page.Scan.Reason != tc.wantReason {
				t.Fatalf("reason = %q, want %q", page.Scan.Reason, tc.wantReason)
			}
			if page.Scan.Complete {
				t.Fatal("complete = true, want false after a degraded scan")
			}
			if page.Scan.Scanned != 2 {
				t.Fatalf("scanned = %d, want the 2 raw entries of the first slice", page.Scan.Scanned)
			}
			if len(page.Entries) != 0 || page.Entries == nil {
				t.Fatalf("entries = %#v, want an empty non-nil slice", page.Entries)
			}
			if page.Next != failFrom {
				t.Fatalf("next = %d, want %d (resume at the failed slice)", page.Next, failFrom)
			}
		})
	}

	t.Run("failure before progress surfaces the sentinel", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
		}))
		defer srv.Close()

		if _, err := NewLogsClient(srv.URL).SearchTraceLogs(context.Background(), searchTraceID, domain.LogSearchRequest{
			Start: time.Unix(0, base),
			End:   time.Unix(0, base+700*sec),
			Limit: 100,
		}); !errors.Is(err, domain.ErrLogUpstreamUnavailable) {
			t.Fatalf("err = %v, want ErrLogUpstreamUnavailable", err)
		}
	})
}

// TestSearchTraceLogsConcurrentScansBounded proves the per-process semaphore: six
// concurrent searches against a blocking Loki keep at most
// logSearchMaxConcurrent calls in flight, and the fifth request only starts once
// a slot is released. The saturation is signalled by the fake Loki itself rather
// than polled, so the test has no timing window.
func TestSearchTraceLogsConcurrentScansBounded(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock) // never leave a handler blocked if an assertion fails

	saturated := make(chan struct{})
	var satOnce sync.Once
	var (
		mu       sync.Mutex
		inFlight int
		maxSeen  int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		inFlight++
		if inFlight > maxSeen {
			maxSeen = inFlight
		}
		atCapacity := inFlight >= logSearchMaxConcurrent
		mu.Unlock()
		defer func() {
			mu.Lock()
			inFlight--
			mu.Unlock()
		}()
		if atCapacity {
			satOnce.Do(func() { close(saturated) })
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"result":[]}}`))
	}))
	defer srv.Close()

	client := NewLogsClient(srv.URL)
	base := time.Now().Add(-time.Hour).UnixNano()

	var wg sync.WaitGroup
	errs := make([]error, 6)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = client.SearchTraceLogs(context.Background(), searchTraceID, domain.LogSearchRequest{
				Start: time.Unix(0, base),
				End:   time.Unix(0, base+int64(time.Second)),
				Limit: 10,
			})
		}(i)
	}

	// Wait until the fake Loki holds logSearchMaxConcurrent calls: every slot of
	// the semaphore is taken, so the two remaining scans are still queued.
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	select {
	case <-saturated:
	case <-timer.C:
		t.Fatalf("timed out waiting for %d in-flight Loki calls", logSearchMaxConcurrent)
	}
	mu.Lock()
	got := inFlight
	mu.Unlock()
	if got != logSearchMaxConcurrent {
		t.Fatalf("in-flight Loki calls = %d while saturated, want exactly %d", got, logSearchMaxConcurrent)
	}

	unblock()
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("scan %d: %v", i, err)
		}
	}
	if maxSeen > logSearchMaxConcurrent {
		t.Fatalf("max concurrent Loki calls = %d, want <= %d", maxSeen, logSearchMaxConcurrent)
	}
	if maxSeen != logSearchMaxConcurrent {
		t.Fatalf("max concurrent Loki calls = %d, want the semaphore saturated at %d", maxSeen, logSearchMaxConcurrent)
	}
}

// TestSearchTraceLogsNilSemaphore proves a LogsClient built as a literal (no
// semaphore) still scans instead of panicking.
func TestSearchTraceLogsNilSemaphore(t *testing.T) {
	base := time.Now().Add(-time.Hour).UnixNano()
	srv := lokiSearchServer(t, []searchRecord{{ts: base + 100, spanID: "span-a", line: "one"}})
	defer srv.Close()

	client := &LogsClient{lokiURL: srv.URL, httpClient: &http.Client{}}
	page, err := client.SearchTraceLogs(context.Background(), searchTraceID, domain.LogSearchRequest{
		Start: time.Unix(0, base),
		End:   time.Unix(0, base+1000),
		Limit: 10,
	})
	if err != nil {
		t.Fatalf("SearchTraceLogs: %v", err)
	}
	if len(page.Entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(page.Entries))
	}
}
