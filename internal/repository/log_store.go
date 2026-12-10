package repository

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// Search batching bounds. logSearchBatch is the raw Loki page size per internal
// query_range; logSearchMaxScan caps the total raw entries examined per
// SearchTraceLogs call so a broad query cannot scan an unbounded stream
// (CWE-400).
const (
	logSearchBatch   = 1000
	logSearchMaxScan = 5000
)

// logVerboseAttr is the Loki record attribute Dagger sets on -v output.
const logVerboseAttr = "dagger.io/logs.verbose"

type LogsClient struct {
	lokiURL    string
	httpClient *http.Client
}

var _ domain.LogRepository = (*LogsClient)(nil)

func NewLogsClient(lokiURL string) *LogsClient {
	return &LogsClient{
		lokiURL: lokiURL,
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
	}
}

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

	sanitized := sanitizeLogQLValue(traceID)

	params := url.Values{}
	params.Set("query", fmt.Sprintf(`{trace_id="%s"}`, sanitized))
	params.Set("start", fmt.Sprintf("%d", start.UnixNano()))
	params.Set("end", fmt.Sprintf("%d", end.UnixNano()))
	params.Set("limit", fmt.Sprintf("%d", limit))
	params.Set("direction", "forward")

	queryURL := fmt.Sprintf("%s/loki/api/v1/query_range?%s", c.lokiURL, params.Encode())

	resp, err := c.httpClient.Get(queryURL)
	if err != nil {
		return nil, fmt.Errorf("loki query failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("loki returned status %d", resp.StatusCode)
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

// SearchTraceLogs returns one page of trace logs filtered by the request's
// span set and text match, ascending by timestamp, strictly after req.Cursor.
// It pages Loki forward in bounded batches and returns a Next cursor for the
// following page (0 when Loki is exhausted).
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

	limit := req.Limit
	if limit <= 0 {
		limit = logSearchBatch
	}

	spanSet := make(map[string]struct{}, len(req.SpanIDs))
	for _, id := range req.SpanIDs {
		spanSet[id] = struct{}{}
	}

	cursor := req.Cursor
	if cursor == 0 {
		cursor = req.Start.UnixNano()
	}

	st := searchScanState{counts: make(map[string]int64)}
	scanned := 0
	exhausted := false

	for scanned < logSearchMaxScan {
		raw, err := c.queryRawLogs(ctx, traceID, cursor, req.End, logSearchBatch)
		if err != nil {
			return domain.LogSearchPage{}, err
		}
		if len(raw) == 0 {
			exhausted = true
			break
		}

		// The per-stream append in queryRawLogs is not globally sorted; sort
		// ascending (stable) so the cursor advances monotonically.
		sort.SliceStable(raw, func(i, j int) bool {
			return raw[i].Timestamp.Before(raw[j].Timestamp)
		})

		if st.scanBatch(raw, spanSet, &req, re, limit) {
			break
		}
		scanned += len(raw)

		if len(raw) < logSearchBatch {
			exhausted = true
			break
		}
		cursor = st.lastRawTs + 1
	}

	// Always return a non-nil slice so the JSON contract is `entries: []`
	// rather than `entries: null` (the UI iterates the array directly).
	if st.matches == nil {
		st.matches = []domain.LogEntry{}
	}
	page := domain.LogSearchPage{Entries: st.matches, Counts: st.counts}
	if st.pageFull {
		// The page filled before the scan ended: anchor the cursor at the last
		// *returned* entry so counting past the page does not skip entries.
		page.Next = st.pageAnchorTs + 1
	} else if !exhausted {
		page.Next = st.lastRawTs + 1
	}
	return page, nil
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
		return nil, fmt.Errorf("loki query failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("loki returned status %d", resp.StatusCode)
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

// entryFromValue decodes one Loki value into a LogEntry; ok=false when the
// timestamp is unparseable (the entry is skipped, as before).
func entryFromValue(stream map[string]string, v lokiLogValue) (domain.LogEntry, bool) {
	ts, err := parseNanos(v.Timestamp)
	if err != nil {
		return domain.LogEntry{}, false
	}
	return domain.LogEntry{
		Timestamp: ts,
		Line:      v.Line,
		SpanID:    spanIDOf(stream, v),
		Verbose:   verboseFromLine(v.Line),
	}, true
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

// spanIDOf returns the span ID for one log entry. The collector no longer
// promotes span_id to a Loki stream label (one active stream per span tripped
// Loki's max_active_streams_per_user limit and dropped every log line), so the
// span ID is recovered from the JSON log line the exporter writes — the
// lokiexporter's json format embeds the record's span id under "spanid".
// Structured metadata and the legacy stream label are honoured first for
// deployments that still send them. The collector sends span IDs as hex
// strings while Tempo exposes them as base64, so the value is normalised so
// the frontend can match logs to spans by string equality.
func spanIDOf(stream map[string]string, entry lokiLogValue) string {
	if id := entry.Metadata["span_id"]; id != "" {
		return normalizeSpanID(id)
	}
	if id := stream["span_id"]; id != "" {
		return normalizeSpanID(id)
	}
	return normalizeSpanID(spanIDFromLine(entry.Line))
}

// spanIDFromLine extracts the record-level span id embedded in a lokiexporter
// JSON log line ("spanid"). Returns "" when the line is not JSON or has no
// span id.
func spanIDFromLine(line string) string {
	var rec struct {
		SpanID string `json:"spanid"`
	}
	if err := json.Unmarshal([]byte(line), &rec); err != nil {
		return ""
	}
	return rec.SpanID
}

// verboseFromLine reports whether a Loki JSON log line carries
// attributes["dagger.io/logs.verbose"] == true. Non-JSON lines and records
// without the attribute are never verbose.
func verboseFromLine(line string) bool {
	var rec struct {
		Attributes map[string]interface{} `json:"attributes"`
	}
	if err := json.Unmarshal([]byte(line), &rec); err != nil {
		return false
	}
	return attrBoolValue(rec.Attributes[logVerboseAttr])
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
