package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

const searchTraceID = "401ccb197124a8ff2028720fcb5eaa06"

// lokiSearchServer serves a fixed set of (timestamp, span_id, line) records
// from /loki/api/v1/query_range, honouring start/end/limit so pagination can be
// exercised. Records are returned in the order given (the client must sort).
// Records with structured metadata (meta != nil) are grouped into a single
// stream whose span_id travels per-entry in the values array, the way the
// collector sends it once span_id is demoted from a stream label; records
// without metadata use span_id as a stream label (the legacy form).
func lokiSearchServer(t *testing.T, records []searchRecord) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/loki/api/v1/query_range" {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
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
	}))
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

// TestVerboseFromLine proves the dagger.io/logs.verbose attribute is decoded in
// every shape Dagger/the collector can emit it in.
func TestVerboseFromLine(t *testing.T) {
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
			if got := verboseFromLine(tc.line); got != tc.want {
				t.Fatalf("verboseFromLine(%q) = %v, want %v", tc.line, got, tc.want)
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
