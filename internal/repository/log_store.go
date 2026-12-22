package repository

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/semaphore"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// Search batching bounds. logSearchBatch is the raw Loki page size per internal
// query_range. logSearchMinScan/logSearchMaxScan bound the fill budget: the raw
// entries one SearchTraceLogs call may examine while looking for enough matches
// to fill a page. A pipeline log stream is dominated by internal-span and
// dagger -v records, so the budget scales with the page (100 raw entries per
// requested match) between a floor that always looks past the old fixed
// 5000-entry cap and a ceiling that keeps one request bounded (CWE-400). Once a
// page is full, counting past it is bounded separately by logSearchCountScan.
// logSearchMaxConcurrent caps the scans running per process.
const (
	logSearchBatch         = 1000
	logSearchMinScan       = 5000
	logSearchMaxScan       = 50000
	logSearchCountScan     = 5000
	logSearchMaxConcurrent = 4
)

// logSearchFillBudget returns the raw-entry budget of one fill scan: 100 entries
// per requested match, clamped to [logSearchMinScan, logSearchMaxScan]. A page
// at or above logSearchMaxScan/100 is at the ceiling already, which also keeps
// 100*limit from overflowing int on a huge limit.
func logSearchFillBudget(limit int) int {
	if limit <= 0 {
		return logSearchMinScan
	}
	if limit >= logSearchMaxScan/100 {
		return logSearchMaxScan
	}
	if budget := 100 * limit; budget > logSearchMinScan {
		return budget
	}
	return logSearchMinScan
}

// logQuerySliceWindow bounds the time RANGE of a single Loki query_range call.
// Measured on a live 28.8-minute trace: one query spanning the full 1728 s
// window exceeds even a 30 s client timeout with limit=10, while every 300 s
// slice of the same window returns in 0.10-0.28 s — the cost is per-request
// range width, not the entries. 5 min is the measured-safe granularity: a
// 29-minute trace scans in ~6 calls.
const logQuerySliceWindow = 5 * time.Minute

// lokiHTTPTimeout bounds each individual Loki HTTP call (one query_range over
// one slice). It stays below the handler's whole-scan deadline so the server
// always writes its own verdict, and far below the UI's request timeout.
const lokiHTTPTimeout = 20 * time.Second

// maxLogQuerySpan caps the total window a single log query may scan. Explicit
// ?start/?end overrides can otherwise name a window of years, which the
// slicing below would multiply into millions of Loki calls plus a proportional
// slice allocation (CWE-400: one authenticated request must not amplify into
// an unbounded upstream scan). A wider window is narrowed to its most recent
// maxLogQuerySpan — the legacy wall-clock fallback width.
const maxLogQuerySpan = 24 * time.Hour

// logsFetchDeadline bounds one whole QueryTraceLogs scan, the same way the
// handler's traceSearchDeadline bounds /search. It must stay at or above the
// per-call lokiHTTPTimeout budget (a single pathological slice still gets its
// full chance) and below the UI's request timeout. A var (not a const) so
// tests can shorten it; production code never assigns it.
var logsFetchDeadline = 25 * time.Second

// logVerboseAttr is the Loki record attribute Dagger sets on -v output.
const logVerboseAttr = "dagger.io/logs.verbose"

// logContentTypeAttr marks a Loki record whose body is a serialized Dagger
// payload (e.g. application/vnd.dagger.call+proto) rather than a log line.
const logContentTypeAttr = "dagger.io/content.type"

type LogsClient struct {
	lokiURL    string
	httpClient *http.Client
	// searchSem bounds the SearchTraceLogs scans running at once per process:
	// each scan fans out into several Loki calls, so an unbounded number of
	// concurrent /search requests would multiply into unbounded upstream load
	// (CWE-400). Nil means unbounded (tests build LogsClient literals).
	searchSem *semaphore.Weighted
}

var _ domain.LogRepository = (*LogsClient)(nil)

func NewLogsClient(lokiURL string) *LogsClient {
	return &LogsClient{
		lokiURL: lokiURL,
		httpClient: &http.Client{
			Timeout: lokiHTTPTimeout,
		},
		searchSem: semaphore.NewWeighted(logSearchMaxConcurrent),
	}
}

// lokiSlice is one half-open query slice [Start, End) in unix nanoseconds.
type lokiSlice struct{ Start, End int64 }

// logSlices splits the inclusive window [startNs, endNs] into half-open slices of
// at most logQuerySliceWindow. Slice i covers [a, b) and is queried as [a, b-1]
// because Loki's end param is inclusive; consecutive slices share exactly the
// boundary (next.Start == prev.End), so no entry is duplicated and none is
// skipped. Empty when endNs < startNs; the slice count is bounded by
// ceil((endNs-startNs)/logQuerySliceWindow)+1 — callers must clamp the span
// first (see maxLogQuerySpan). Overflow-safe: an end near math.MaxInt64 must
// not wrap the +1 exclusive bound or the start+sliceNs addition.
func logSlices(startNs, endNs int64) []lokiSlice {
	if endNs < startNs {
		return nil
	}
	if endNs == math.MaxInt64 {
		// Keep the exclusive bound endNs+1 representable; the final
		// nanosecond of year 2262 is not a query target in practice.
		endNs--
	}
	sliceNs := int64(logQuerySliceWindow)
	slices := make([]lokiSlice, 0, (endNs-startNs)/sliceNs+1)
	for start := startNs; start <= endNs; {
		end := start + sliceNs
		if end < start || end > endNs+1 {
			// Past the window end, or the addition wrapped int64: the final
			// slice covers the remainder up to endNs inclusive.
			end = endNs + 1
		}
		slices = append(slices, lokiSlice{Start: start, End: end})
		if end > endNs {
			break // the last slice reached the window end: do not advance past it
		}
		start = end
	}
	return slices
}

// QueryTraceLogs returns the first `limit` log entries of traceID inside
// [start, end], fetched forward slice by slice (each Loki call is bounded to
// logQuerySliceWindow so a long trace cannot time out on one wide query). The
// scan is bounded: the window span is clamped to maxLogQuerySpan and the whole
// fetch to logsFetchDeadline (CWE-400), so an explicit multi-year window can
// neither multiply into unbounded Loki calls nor hang the request. A slice
// that fails mid-scan returns the entries gathered so far with a nil error — a
// partial list is more useful than an error, and the caller re-polls; the
// failure is surfaced only when nothing at all was gathered.
func (c *LogsClient) QueryTraceLogs(traceID string, start, end time.Time, limit int) ([]domain.LogEntry, error) {
	if !hexTraceID.MatchString(traceID) {
		return nil, fmt.Errorf("invalid trace ID format")
	}
	if c.lokiURL == "" {
		return nil, fmt.Errorf("loki URL not configured")
	}

	if limit <= 0 {
		limit = 1000
	}
	if end.IsZero() {
		end = time.Now()
	}
	startNs := start.UnixNano()
	if start.IsZero() || startNs < 0 {
		// A zero time would give a huge negative UnixNano: scan from the
		// epoch. The floor also keeps the span subtraction below in int64
		// range (nothing was logged before 1970).
		startNs = 0
	}
	endNs := end.UnixNano()
	if endNs-startNs > int64(maxLogQuerySpan) {
		startNs = endNs - int64(maxLogQuerySpan)
	}

	ctx, cancel := context.WithTimeout(context.Background(), logsFetchDeadline)
	defer cancel()

	entries := []domain.LogEntry{}
	for _, sl := range logSlices(startNs, endNs) {
		remaining := limit - len(entries)
		if remaining <= 0 {
			break
		}
		raw, err := c.queryRawLogs(ctx, traceID, sl.Start, time.Unix(0, sl.End-1), remaining)
		if err != nil {
			if len(entries) > 0 {
				return entries, nil
			}
			return nil, err
		}
		// The per-stream append in queryRawLogs is not globally sorted; sort
		// ascending (stable) so the accumulated list reads chronologically.
		sort.SliceStable(raw, func(i, j int) bool {
			return raw[i].Timestamp.Before(raw[j].Timestamp)
		})
		entries = append(entries, raw...)
	}

	return entries, nil
}

// SearchTraceLogs returns one page of trace logs filtered by the request's
// span set and text match, ascending by timestamp, strictly after req.Cursor.
// It pages Loki forward in bounded batches and returns a Next cursor for the
// following page (0 when the whole window was covered).
//
// The scan fills the page instead of stopping at a fixed cap: it examines raw
// entries until it holds req.Limit matches, bounded by
// logSearchFillBudget(limit) (100 raw entries per match, from
// logSearchMinScan to logSearchMaxScan). When req.IncludeCounts is set it then
// keeps counting for at most logSearchCountScan raw entries in total, and
// stops as soon as the page is full without counts. The returned Scan states
// exactly how far the scan got: Complete is true only when the requested
// window was fully examined, in which case Counts is exact; otherwise Reason
// is page_full or scan_budget and Counts is a lower bound.
//
//nolint:gocritic // req is passed by value to satisfy domain.LogRepository.
func (c *LogsClient) SearchTraceLogs(ctx context.Context, traceID string, req domain.LogSearchRequest) (domain.LogSearchPage, error) {
	if !hexTraceID.MatchString(traceID) {
		return domain.LogSearchPage{}, fmt.Errorf("invalid trace ID format")
	}
	if c.lokiURL == "" {
		return domain.LogSearchPage{}, fmt.Errorf("loki URL not configured")
	}

	var re *regexp.Regexp
	if req.Mode == domain.LogSearchRegex && req.Query != "" {
		compiled, err := regexp.Compile(req.Query)
		if err != nil {
			return domain.LogSearchPage{}, fmt.Errorf("%w: %v", domain.ErrInvalidRegex, err)
		}
		re = compiled
	}

	if c.searchSem != nil {
		// Acquired after validation so a malformed request never holds a slot;
		// a scan waiting for a slot past its deadline is a timeout (504), not
		// an upstream failure (502).
		if err := c.searchSem.Acquire(ctx, 1); err != nil {
			return domain.LogSearchPage{}, fmt.Errorf("%w: search slot: %v", domain.ErrLogQueryTimeout, err)
		}
		defer c.searchSem.Release(1)
	}

	limit := req.Limit
	if limit <= 0 {
		limit = logSearchBatch
	}

	spanSet := make(map[string]struct{}, len(req.SpanIDs))
	for _, id := range req.SpanIDs {
		spanSet[id] = struct{}{}
	}

	// A zero Start would give a huge negative UnixNano: clamp it to the epoch.
	startNs := int64(0)
	if !req.Start.IsZero() && req.Start.UnixNano() > 0 {
		startNs = req.Start.UnixNano()
	}
	if req.End.IsZero() {
		// Slices need a concrete end; the handler always sets one.
		req.End = time.Now()
	}
	endNs := req.End.UnixNano()
	if endNs-startNs > int64(maxLogQuerySpan) {
		// An explicit window wider than maxLogQuerySpan is narrowed to its most
		// recent maxLogQuerySpan: slicing multiplies the span into Loki calls,
		// so a multi-year window must not amplify one request into millions of
		// them (CWE-400).
		startNs = endNs - int64(maxLogQuerySpan)
	}
	cursor := req.Cursor
	if cursor < startNs {
		// The cursor selects entries INSIDE the window: one before the window
		// start scans from the start, and a far-past cursor must not widen
		// the slice count past the span clamp (CWE-400).
		cursor = startNs
	}
	if cursor > endNs {
		// A bounded window terminates paging: empty page, no Loki call. The
		// remaining window is empty, so the scan is trivially complete.
		return domain.LogSearchPage{
			Entries: []domain.LogEntry{},
			Scan:    domain.LogSearchScan{Complete: true},
		}, nil
	}

	scan := &searchScan{
		client:  c,
		traceID: traceID,
		req:     &req,
		re:      re,
		limit:   limit,
		budget:  logSearchFillBudget(limit),
		spanSet: spanSet,
		state:   searchScanState{counts: make(map[string]int64)},
		cursor:  cursor,
	}
	return scan.run(ctx, endNs)
}

// searchScan carries the state of one SearchTraceLogs call while it walks the
// slices covering its window.
type searchScan struct {
	client  *LogsClient
	traceID string
	req     *domain.LogSearchRequest
	re      *regexp.Regexp
	limit   int
	spanSet map[string]struct{}

	state     searchScanState
	cursor    int64
	scanned   int  // raw entries examined, filtered or not
	budget    int  // raw entries this scan may examine in total (lowered when counting)
	sliceDone bool // the slice just scanned was consumed to its last entry
	exhausted bool // every slice of the window was scanned
}

// run scans the slices covering [cursor, endNs] in order and returns the page. A
// slice call that fails after any raw entry was examined returns a partial page
// with a resume cursor (nil error) instead of an error.
func (s *searchScan) run(ctx context.Context, endNs int64) (domain.LogSearchPage, error) {
	for _, sl := range logSlices(s.cursor, endNs) {
		if s.scanned >= s.budget {
			break // budget spent: the rest of the window is not examined
		}
		stop, err := s.scanSlice(ctx, sl)
		if err != nil {
			if s.scanned > 0 {
				return s.degradedPage(s.cursor, err), nil
			}
			return domain.LogSearchPage{}, err // nothing examined: handler maps 504/502
		}
		if sl.End > endNs && s.sliceDone {
			// The last slice was consumed to its end: the window is covered even
			// when the budget ran out exactly here, so the counts are exact. A
			// stop mid-slice (or a budget-clamped full batch) leaves sliceDone
			// false and stays incomplete below.
			s.exhausted = true
		}
		if stop || s.scanned >= s.budget {
			// The page filled without counting, or the budget cut this slice:
			// either way the rest of the window was not examined, so the scan
			// must not claim completeness.
			break
		}
		s.cursor = sl.End // the next slice starts at exactly the half-open boundary
	}
	return s.page(), nil
}

// scanSlice pages one half-open slice [sl.Start, sl.End) in Loki batches and
// reports whether the whole scan must stop: the page filled without counting,
// or the raw-entry budget is spent. It also records in the sliceDone field
// whether the slice itself was consumed: only a batch that reached the slice
// boundary, came back short, or came back empty proves the slice is exhausted,
// which is what lets run() report a budget stop on the last slice as complete.
// A batch clamped to the remaining budget that returned exactly its size proves
// nothing, and a page filled without counting stops mid-slice by definition.
func (s *searchScan) scanSlice(ctx context.Context, sl lokiSlice) (stop bool, err error) {
	s.sliceDone = false
	// Loki's end param is inclusive: query [a, b) as [a, b-1] so an entry on a
	// slice boundary belongs to exactly one slice.
	sliceEndIncl := sl.End - 1
	for {
		remaining := s.budget - s.scanned
		if remaining <= 0 {
			// Budget spent inside the slice: the slice is not proven done.
			return true, nil
		}
		batch := logSearchBatch
		if remaining < batch {
			batch = remaining // clamp the last batch to the budget
		}
		raw, err := s.client.queryRawLogs(ctx, s.traceID, s.cursor, time.Unix(0, sliceEndIncl), batch)
		if err != nil {
			return false, err
		}

		// The per-stream append in queryRawLogs is not globally sorted; sort
		// ascending (stable) so the cursor advances monotonically.
		sort.SliceStable(raw, func(i, j int) bool {
			return raw[i].Timestamp.Before(raw[j].Timestamp)
		})

		s.scanned += len(raw)
		if s.state.scanBatch(raw, s.spanSet, s.req, s.re, s.limit) {
			return true, nil // page full, no counts: Next = pageAnchorTs+1
		}
		if s.state.pageFull {
			// Counting past a full page is a best-effort enrichment: keep the
			// total raw entries bounded by logSearchCountScan and accept
			// partial counts rather than stalling the page.
			s.capCountingBudget()
		}
		if len(raw) < batch {
			// Loki answered short (or empty): the slice holds nothing past
			// this batch, so it is done even when the budget ends here.
			s.sliceDone = true
			return false, nil
		}
		s.cursor = s.state.lastRawTs + 1
		if s.cursor > sliceEndIncl {
			// Boundary reached: entries at sl.End belong to the next slice.
			s.sliceDone = true
			return false, nil
		}
		// A full batch that stopped short of the boundary proves nothing about
		// the slice end; a spent budget ends the slice at the next iteration.
	}
}

// capCountingBudget narrows the scan budget to logSearchCountScan once the page
// is full, so counting past the page cannot spend the whole fill budget.
func (s *searchScan) capCountingBudget() {
	if s.budget > logSearchCountScan {
		s.budget = logSearchCountScan
	}
}

// page assembles the response from the scan state.
func (s *searchScan) page() domain.LogSearchPage {
	page := domain.LogSearchPage{
		Entries: s.state.pageEntries(),
		Counts:  s.state.counts,
		Scan:    s.scanInfo(),
	}
	switch {
	case s.state.pageFull:
		// The page filled before the scan ended: anchor the cursor at the last
		// *returned* entry so counting past the page does not skip entries.
		page.Next = s.state.pageAnchorTs + 1
	case !s.exhausted:
		page.Next = s.state.lastRawTs + 1
	}
	return page
}

// scanInfo is the honest verdict of the scan: Complete only when every slice of
// the requested window was examined (so requested counts are exact), otherwise
// the reason the scan stopped early. A budget stop outranks a full page: with
// counts requested the page fills long before the budget ends, so a spent
// budget is what makes the counts a lower bound.
func (s *searchScan) scanInfo() domain.LogSearchScan {
	info := domain.LogSearchScan{Scanned: s.scanned, Complete: s.exhausted}
	if s.exhausted {
		return info
	}
	if s.scanned >= s.budget {
		info.Reason = domain.LogSearchReasonScanBudget
		return info
	}
	info.Reason = domain.LogSearchReasonPageFull
	return info
}

// searchScanState accumulates one SearchTraceLogs scan: the returned page, the
// per-span matching counts, and the cursor anchors.
type searchScanState struct {
	matches      []domain.LogEntry
	counts       map[string]int64
	lastRawTs    int64 // timestamp of the last raw entry examined
	pageAnchorTs int64 // timestamp of the last entry appended to the page
	pageFull     bool
}

// pageEntries returns the entries to return, never nil so the JSON contract is
// `entries: []` rather than `entries: null` (the UI iterates the array).
func (st *searchScanState) pageEntries() []domain.LogEntry {
	if st.matches == nil {
		return []domain.LogEntry{}
	}
	return st.matches
}

// scanBatch filters one sorted raw batch by span set + text match, appending
// matches up to limit and counting matching logs per span when req.IncludeCounts
// is set. It returns true when the page filled and counting is off, so the
// caller can stop scanning early (the load-more fast path).
func (st *searchScanState) scanBatch(raw []domain.LogEntry, spanSet map[string]struct{}, req *domain.LogSearchRequest, re *regexp.Regexp, limit int) (stop bool) {
	for _, entry := range raw {
		st.lastRawTs = entry.Timestamp.UnixNano()
		if req.SpanIDs != nil {
			// Non-nil (even empty) = explicit span filter: only listed spans match.
			if _, ok := spanSet[entry.SpanID]; !ok {
				continue
			}
		}
		if entry.Verbose && !req.IncludeVerbose {
			// Dagger -v output: hidden unless the caller opted in (?verbose=1).
			continue
		}
		if entry.Internal && !req.IncludeVerbose {
			// Engine-internal payload (content.type proto) or empty-body record:
			// hidden unless the caller opted in (?verbose=1).
			continue
		}
		if !matchLogLine(entry.Line, req.Query, req.Mode, re) {
			continue
		}
		if req.IncludeCounts && entry.SpanID != "" {
			st.counts[entry.SpanID]++
		}
		if st.pageFull {
			continue
		}
		st.matches = append(st.matches, entry)
		st.pageAnchorTs = st.lastRawTs
		if len(st.matches) >= limit {
			st.pageFull = true
			if !req.IncludeCounts {
				return true
			}
		}
	}
	return false
}

// degradedPage is the partial page returned when a slice call fails mid-scan:
// the entries gathered so far plus a resume cursor — the page anchor when the
// page already filled, else the failure point (the start of the failed slice, or
// the last examined timestamp + 1) so a retry resumes exactly there. The scan is
// never Complete: the failure cut it short. Timeouts are distinguished from
// other upstream failures so the client can tell "retry" from "narrow".
func (s *searchScan) degradedPage(cursor int64, cause error) domain.LogSearchPage {
	reason := domain.LogSearchReasonUpstream
	if errors.Is(cause, domain.ErrLogQueryTimeout) {
		reason = domain.LogSearchReasonTimeout
	}
	page := domain.LogSearchPage{
		Entries: s.state.pageEntries(),
		Counts:  s.state.counts,
		Scan:    domain.LogSearchScan{Scanned: s.scanned, Reason: reason},
	}
	if s.state.pageFull {
		page.Next = s.state.pageAnchorTs + 1
	} else {
		page.Next = cursor
	}
	return page
}

// queryRawLogs runs one forward Loki query_range for traceID over
// [startNanos, end] and returns the decoded entries (unsorted).
func (c *LogsClient) queryRawLogs(ctx context.Context, traceID string, startNanos int64, end time.Time, limit int) ([]domain.LogEntry, error) {
	sanitized := sanitizeLogQLValue(traceID)

	params := url.Values{}
	params.Set("query", fmt.Sprintf(`{trace_id="%s"}`, sanitized))
	params.Set("start", fmt.Sprintf("%d", startNanos))
	params.Set("end", fmt.Sprintf("%d", end.UnixNano()))
	params.Set("limit", fmt.Sprintf("%d", limit))
	params.Set("direction", "forward")

	queryURL := fmt.Sprintf("%s/loki/api/v1/query_range?%s", c.lokiURL, params.Encode())

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, queryURL, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("loki search request: %w", err)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		if isDeadlineErr(err) {
			return nil, fmt.Errorf("%w: %v", domain.ErrLogQueryTimeout, err)
		}
		return nil, fmt.Errorf("%w: loki query failed: %v", domain.ErrLogUpstreamUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: loki returned status %d", domain.ErrLogUpstreamUnavailable, resp.StatusCode)
	}

	var result lokiResult
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("loki decode failed: %w", err)
	}

	var entries []domain.LogEntry
	for _, stream := range result.Data.Result {
		for _, v := range stream.Values {
			if e, ok := entryFromValue(stream.Stream, v); ok {
				entries = append(entries, e)
			}
		}
	}
	return entries, nil
}

// isDeadlineErr reports whether err is a query deadline: a context expiry, an OS
// deadline, or a transport timeout (http.Client.Timeout surfaces as a
// *url.Error with the timeout flag, which is not reliably
// errors.Is(err, context.DeadlineExceeded)).
func isDeadlineErr(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var ue *url.Error
	return errors.As(err, &ue) && ue.Timeout()
}

// entryFromValue decodes one Loki value into a LogEntry; ok=false when the
// timestamp is unparseable (the entry is skipped, as before). The log line is
// decoded once per entry: a wide scan parses thousands of lines, and the span
// id, verbose marker and internal-record classification all live in the same
// JSON record.
func entryFromValue(stream map[string]string, v lokiLogValue) (domain.LogEntry, bool) {
	ts, err := parseNanos(v.Timestamp)
	if err != nil {
		return domain.LogEntry{}, false
	}
	rec := decodeLogLine(v.Line)
	return domain.LogEntry{
		Timestamp: ts,
		Line:      v.Line,
		SpanID:    spanIDFromRecord(stream, v, rec),
		Verbose:   attrBoolValue(rec.Attributes[logVerboseAttr]),
		Internal:  engineInternalRecord(rec),
	}, true
}

// logLineRecord is the subset of a lokiexporter JSON log line the repository
// reads: the record-level span id, the body (to spot empty progress records)
// and the record attributes that carry the verbose/content-type markers.
type logLineRecord struct {
	SpanID     string                 `json:"spanid"`
	Body       *string                `json:"body"`
	Attributes map[string]interface{} `json:"attributes"`
	// Parsed is true only when the line was a JSON object. A non-JSON line
	// stays a valid user log and is never classified as engine-internal.
	Parsed bool `json:"-"`
}

// decodeLogLine decodes a log line into a logLineRecord in a single pass. A
// non-JSON line decodes to the zero record: no span id, not parsed, not
// verbose/internal.
func decodeLogLine(line string) logLineRecord {
	var rec logLineRecord
	if err := json.Unmarshal([]byte(line), &rec); err != nil {
		return logLineRecord{}
	}
	rec.Parsed = true
	return rec
}

// engineInternalRecord reports whether a decoded Loki record carries no
// readable user log: it is a Dagger payload record (dagger.io/content.type, e.g.
// application/vnd.dagger.call+proto) or its body is empty/whitespace-only
// (stdio.eof markers, engine progress ticks). Non-JSON lines and JSON records
// with real text bodies stay user logs.
func engineInternalRecord(rec logLineRecord) bool {
	if !rec.Parsed {
		return false
	}
	if attrStringValue(rec.Attributes[logContentTypeAttr]) != "" {
		return true
	}
	return rec.Body != nil && strings.TrimSpace(*rec.Body) == ""
}

// attrStringValue reads a flat string attribute or an OTLP AnyValue object
// ({stringValue: "..."}); anything else is empty.
func attrStringValue(v interface{}) string {
	switch t := v.(type) {
	case string:
		return t
	case map[string]interface{}:
		if sv, ok := t["stringValue"].(string); ok {
			return sv
		}
	}
	return ""
}

// lokiResult mirrors the Loki query_range / query response payload.
type lokiResult struct {
	Data struct {
		Result []lokiStream `json:"result"`
	} `json:"data"`
}

type lokiStream struct {
	Stream map[string]string `json:"stream"`
	Values []lokiLogValue    `json:"values"`
}

// lokiLogValue is one Loki entry: [timestamp, line, structuredMetadata?].
// Loki appends a flat string->string JSON object as a third array element
// when the entry carries structured metadata (supported for forward
// compatibility; current deployments embed the span id in the line instead).
type lokiLogValue struct {
	Timestamp string
	Line      string
	Metadata  map[string]string
}

func (v *lokiLogValue) UnmarshalJSON(data []byte) error {
	var raw []json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if len(raw) >= 1 {
		if err := json.Unmarshal(raw[0], &v.Timestamp); err != nil {
			return err
		}
	}
	if len(raw) >= 2 {
		if err := json.Unmarshal(raw[1], &v.Line); err != nil {
			return err
		}
	}
	if len(raw) >= 3 {
		if err := json.Unmarshal(raw[2], &v.Metadata); err != nil {
			return err
		}
	}
	return nil
}

// spanIDFromRecord resolves the span-ID precedence for one entry: structured
// metadata, then the legacy stream label, then the record-level span id of the
// already-decoded line. The collector no longer promotes span_id to a Loki
// stream label (one active stream per span tripped Loki's
// max_active_streams_per_user limit and dropped every log line), so the span ID
// is normally recovered from the JSON log line the exporter writes — the
// lokiexporter's json format embeds the record's span id under "spanid".
// Metadata and the stream label are honoured first for deployments that still
// send them. The collector sends span IDs as hex strings while Tempo exposes
// them as base64, so the value is normalised so the frontend can match logs to
// spans by string equality.
func spanIDFromRecord(stream map[string]string, entry lokiLogValue, rec logLineRecord) string {
	if id := entry.Metadata["span_id"]; id != "" {
		return normalizeSpanID(id)
	}
	if id := stream["span_id"]; id != "" {
		return normalizeSpanID(id)
	}
	return normalizeSpanID(rec.SpanID)
}

// attrBoolValue accepts a flat bool/string attribute or an OTLP AnyValue
// object ({boolValue: true} / {stringValue: "true"}).
func attrBoolValue(v interface{}) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		return t == "true"
	case map[string]interface{}:
		if bv, ok := t["boolValue"].(bool); ok {
			return bv
		}
		if sv, ok := t["stringValue"].(string); ok {
			return sv == "true"
		}
	}
	return false
}

// matchLogLine reports whether line matches query under mode. re is precompiled
// for regex mode; nil for contains mode. An empty query matches every line.
func matchLogLine(line, query string, mode domain.LogSearchMode, re *regexp.Regexp) bool {
	if query == "" {
		return true
	}
	if mode == domain.LogSearchRegex {
		return re != nil && re.MatchString(line)
	}
	return strings.Contains(line, query)
}

// DeleteTraceLogs requests deletion of all log streams for traceID from Loki.
// Endpoint: POST /loki/api/v1/delete with query={trace_id="<id>"}&start=<unix>&end=<unix>.
// Requires Loki compactor with deletion enabled. Returns nil on 204.
func (c *LogsClient) DeleteTraceLogs(ctx context.Context, traceID string) error {
	if !hexTraceID.MatchString(traceID) {
		return fmt.Errorf("invalid trace ID format")
	}
	if c.lokiURL == "" {
		return fmt.Errorf("loki URL not configured")
	}
	sanitized := sanitizeLogQLValue(traceID)
	// Delete all-time logs for this trace_id: start=0, end=now.
	params := url.Values{}
	params.Set("query", fmt.Sprintf(`{trace_id="%s"}`, sanitized))
	params.Set("start", "0")
	params.Set("end", fmt.Sprintf("%d", time.Now().Unix()))
	deleteURL := fmt.Sprintf("%s/loki/api/v1/delete?%s", c.lokiURL, params.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, deleteURL, http.NoBody)
	if err != nil {
		return fmt.Errorf("loki delete request: %w", err)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("loki delete failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusOK {
		return nil
	}
	return fmt.Errorf("loki delete returned status %d", resp.StatusCode)
}

// normalizeSpanID converts a span ID label into the base64 form used by the
// Tempo trace API. The collector promotes span IDs as 16-char hex strings
// (OTTL `span_id.string`); Tempo returns 8-byte span IDs base64-encoded, so a
// hex label is re-encoded as base64. Any other value (already-base64, or a
// non-span value) is passed through unchanged.
func normalizeSpanID(label string) string {
	if len(label) != 16 || !isHexString(label) {
		return label
	}
	raw, err := hex.DecodeString(label)
	if err != nil {
		return label
	}
	return base64.StdEncoding.EncodeToString(raw)
}

func isHexString(s string) bool {
	for _, c := range s {
		if !isHexDigit(c) {
			return false
		}
	}
	return true
}

func isHexDigit(c rune) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func parseNanos(s string) (time.Time, error) {
	ns, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse nanos %q: %w", s, err)
	}
	return time.Unix(0, ns), nil
}

// logQLReplacer escapes characters that would break a LogQL label value.
var logQLReplacer = strings.NewReplacer(
	`\`, `\\`,
	`"`, `\"`,
	`{`, `\{`,
	`}`, `\}`,
	"\n", `\n`,
)

func sanitizeLogQLValue(v string) string {
	return logQLReplacer.Replace(v)
}
