package repository

import (
	"bytes"
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

var hexTraceID = regexp.MustCompile(`^[a-fA-F0-9]{16,}$`)

const (
	// tempoQueryTimeout bounds one Tempo by-ID query. It stays well above the
	// observed reconstruction time of a large Dagger run (~2s) so a healthy
	// Tempo always answers, while a dead backend (no ready endpoints, packets
	// dropped) fails fast instead of hanging every UI poll for half a minute.
	tempoQueryTimeout = 10 * time.Second

	// maxTraceResponseBytes caps one Tempo by-ID response (64 MiB). The witness
	// run's trace is ~56 MB stored / ~123 MB ingested; a response above the cap
	// is refused with domain.ErrTraceTooLarge instead of being decoded.
	maxTraceResponseBytes = 64 << 20
	// maxTraceSpans caps the number of span records one trace may carry before
	// reconstruction is refused (50 000 ≫ the ~25 000 records of a large run).
	maxTraceSpans = 50000
	// maxSpanAttributes caps the attributes kept per span. An attribute list
	// above it means the span is not a Dagger span (or the engine started
	// emitting unbounded cache metadata) and is refused rather than silently
	// truncated.
	maxSpanAttributes = 128

	// templateCacheBudget is the LRU budget for reconstructed, immutable
	// TraceInfo templates in bytes (128 MiB), not an entry count.
	templateCacheBudget = 128 << 20
	// minDecodeWeight is the smallest weight charged to the limiter, so a tiny
	// trace still occupies one unit instead of being free.
	minDecodeWeight = 1 << 20
	// reconstructWeightBudget is the weight (in bytes of Tempo payload) the
	// reconstructor admits concurrently. Weight is charged BEFORE the read at
	// the worst case (maxTraceResponseBytes), so a caller can never hold a
	// 64 MiB body while waiting for decode capacity: with the budget equal to
	// one maximum-size payload, at most one fetch+decode flight is in flight
	// at a time and every other caller waits holding nothing.
	//
	// Measured (BenchmarkSpanTreeReconstructorReconstruct on a witness-shaped
	// fixture, unique span IDs): a 56 MiB payload reconstructs into a 47k-node
	// tree of ~66 MiB live heap (the decoder's transient garbage adds up to
	// ~150 MiB until the next GC); a 64 MiB payload costs ~75 MiB of tree.
	// One worst-case flight therefore peaks around
	//
	//	64 MiB body + ~75 MiB tree + ~150 MiB transient decode garbage
	//	≈ 290 MiB,
	//
	// well inside the supervisor's 1 Gi pod even together with the 128 MiB
	// template cache (~137 MiB actual heap, see estimateTraceBytes) and the
	// per-caller clones (~57 MiB each). The clones served to the trace
	// detail/search handlers are bounded by the handler's view semaphore
	// (defaultMaxTraceViews, see internal/handler); the remaining paths hold
	// a tree only transiently. GOMEMLIMIT stays an opt-in soft backstop
	// configured by the chart (supervisor.gomemlimit), never hardcoded here:
	// the caps, the weight budget and the view semaphore are the primary
	// bounds.
	reconstructWeightBudget = 64 << 20
)

// SpanTreeReconstructor turns Tempo's protobuf-JSON trace payload into the
// domain span tree. It bounds its own memory: a weighted semaphore limits the
// concurrent fetch+decode work, hard caps refuse oversized traces honestly, and
// an LRU cache keeps reconstructed templates of *finished* traces so the UI's
// polling does not re-decode a 56 MB payload on every request.
type SpanTreeReconstructor struct {
	tempoURL   string
	httpClient *http.Client
	// group merges concurrent GetTrace calls for the same trace ID into one
	// Tempo query: the UI polls detail + search together, and a large trace
	// response is expensive for Tempo to assemble (memory spikes per query),
	// so it must not be rebuilt once per caller.
	group singleflight.Group
	// limiter bounds the concurrent fetch+decode work by the byte weight of
	// the Tempo payload (see reconstructWeightBudget). The worst-case weight
	// is reserved BEFORE the read and traded down to the measured body size
	// once known.
	limiter *weightedLimiter
	// cache holds immutable templates of terminal traces only.
	cache *traceTemplateCache
	// meta decides whether a trace is terminal. nil disables caching entirely
	// (the pre-existing behaviour), which is what the ~20 test call sites get.
	meta domain.TraceMetaRepository
}

var _ domain.TraceRepository = (*SpanTreeReconstructor)(nil)

func NewSpanTreeReconstructor(tempoURL string) *SpanTreeReconstructor {
	return &SpanTreeReconstructor{
		tempoURL: tempoURL,
		httpClient: &http.Client{
			Timeout: tempoQueryTimeout,
		},
		limiter: newWeightedLimiter(reconstructWeightBudget),
		cache:   newTraceTemplateCache(templateCacheBudget),
	}
}

// SetTraceMeta wires the trace metadata repository used to decide whether a
// trace is finished. Cache writes happen only for a confirmed terminal status
// (success/failed/canceled); a nil repository or an absent/running/unknown meta
// leaves the reconstructor on the uncached path, so a running trace is fetched
// afresh on every call. Mirrors the SetOTLPArchive wiring pattern.
func (r *SpanTreeReconstructor) SetTraceMeta(meta domain.TraceMetaRepository) {
	r.meta = meta
}

// terminalTraceStatuses is the exact set the rest of the repository treats as
// final: "" and "running" are non-terminal (ListRunning/MarkFailed), and any
// other value is not a status this service can vouch for.
var terminalTraceStatuses = map[string]bool{
	"success":  true,
	"failed":   true,
	"canceled": true,
}

func (r *SpanTreeReconstructor) GetTrace(ctx context.Context, traceID string) (*domain.TraceInfo, error) {
	if !hexTraceID.MatchString(traceID) {
		return nil, fmt.Errorf("invalid trace ID format: %w", domain.ErrValidation)
	}
	// The shared flight runs on a detached context bounded by the HTTP client
	// timeout: the first caller's deadline must not cut a flight that other
	// callers (e.g. the trace detail poll) still need.
	v, err, _ := r.group.Do(traceID, func() (interface{}, error) {
		return r.loadTrace(context.WithoutCancel(ctx), traceID)
	})
	if err != nil {
		return nil, err
	}
	// Every caller gets its own deep copy: the template is shared, the response
	// is not. This also keeps two waiters of the same flight independent.
	return domain.CloneTraceInfo(v.(*domain.TraceInfo)), nil
}

// loadTrace returns the immutable template for traceID: from the LRU cache when
// the trace is confirmed terminal, otherwise fetched and reconstructed, then
// cached if (and only if) trace_meta confirms a terminal status.
func (r *SpanTreeReconstructor) loadTrace(ctx context.Context, traceID string) (*domain.TraceInfo, error) {
	// The cache is only consulted with a trace_meta repository wired: without a
	// terminal-status check a cached copy could pin a still-growing tree.
	if r.meta != nil {
		if tmpl, ok := r.cache.get(traceID); ok {
			return tmpl, nil
		}
	}
	tmpl, err := r.fetchTrace(ctx, traceID)
	if err != nil {
		return nil, err
	}
	if r.isTerminal(ctx, traceID) {
		r.cache.put(traceID, tmpl)
	}
	return tmpl, nil
}

// isTerminal reports whether trace_meta confirms a finished trace. Any error
// (missing row, backend failure) is treated as "not terminal": caching is an
// optimisation only, never a correctness assumption.
func (r *SpanTreeReconstructor) isTerminal(ctx context.Context, traceID string) bool {
	if r.meta == nil {
		return false
	}
	meta, err := r.meta.Get(ctx, traceID)
	if err != nil || meta == nil {
		return false
	}
	return terminalTraceStatuses[meta.Status]
}

// fetchTrace queries Tempo once and reconstructs the span tree, under the
// weighted limiter and the payload caps.
func (r *SpanTreeReconstructor) fetchTrace(ctx context.Context, traceID string) (*domain.TraceInfo, error) {
	// The weight is reserved BEFORE the read, at the worst case
	// (maxTraceResponseBytes): a body's real size is only known after it has
	// been read, so reserving only after the read would let any number of
	// concurrent callers each finish reading a 64 MiB body and then park on
	// the limiter with the body in hand — bodies held while waiting would be
	// bounded by nothing but the caller count and each one counts against the
	// pod's memory exactly like a decode (that is how a burst of distinct
	// large-trace views OOMs the supervisor). Once the real size is known the
	// reservation is traded down to it, releasing the difference for other
	// callers. A caller holds exactly one reservation at a time — there is no
	// second acquire while holding one — so concurrent large traces queue
	// instead of deadlocking.
	if err := r.limiter.acquire(ctx, maxTraceResponseBytes); err != nil {
		return nil, fmt.Errorf("acquire trace slot: %w", err)
	}
	// acquire clamps a request larger than the whole budget; mirror that clamp
	// on the trade-down below so the released amount always matches what was
	// actually charged (an over-release would corrupt the limiter's inUse).
	reserve := min(maxTraceResponseBytes, r.limiter.budget)
	body, err := r.readTrace(ctx, traceID)
	if err != nil {
		r.limiter.release(reserve)
		return nil, err
	}

	weight := int64(len(body))
	if weight < minDecodeWeight {
		weight = minDecodeWeight
	}
	// Give back the difference between the worst case and the measured body
	// size, so a small trace only occupies its real weight while decoding.
	held := min(weight, reserve)
	r.limiter.release(reserve - held)
	defer r.limiter.release(held)

	return decodeTrace(traceID, body)
}

// readTrace performs the Tempo by-ID GET and returns the raw payload, refusing
// anything above maxTraceResponseBytes.
func (r *SpanTreeReconstructor) readTrace(ctx context.Context, traceID string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/api/traces/%s", r.tempoURL, traceID), http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("build tempo request: %w", err)
	}
	resp, err := r.httpClient.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || isTimeoutError(err) {
			return nil, fmt.Errorf("query tempo trace %s: %w: %v", traceID, domain.ErrTraceQueryTimeout, err)
		}
		return nil, fmt.Errorf("query tempo trace %s: %w: %v", traceID, domain.ErrTraceUpstreamUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()

	// An upstream failure is never a missing trace: only Tempo's own 404 maps
	// to domain.ErrNotFound, every other non-2xx is an unavailable backend.
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, fmt.Errorf("query tempo trace %s: %w", traceID, domain.ErrNotFound)
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return nil, fmt.Errorf("query tempo trace %s: %w: status %d", traceID, domain.ErrTraceUpstreamUnavailable, resp.StatusCode)
	}

	// When the upstream declares the size, refuse an oversized body BEFORE
	// reading it: a hammering client must not be able to make the server
	// allocate (and immediately discard) a 64 MiB body per request — without
	// this the read cap turns each oversized request into pure garbage that
	// the GC only reclaims under pressure. ContentLength is -1 when the size
	// is unknown (chunked), in which case the bounded read below applies.
	if resp.ContentLength > maxTraceResponseBytes {
		return nil, fmt.Errorf("tempo trace %s: declared %d bytes exceed the %d byte cap: %w",
			traceID, resp.ContentLength, maxTraceResponseBytes, domain.ErrTraceTooLarge)
	}

	// Read one byte past the cap so an oversized response is detected without
	// decoding it.
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTraceResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read tempo response: %w", err)
	}
	if len(body) > maxTraceResponseBytes {
		return nil, fmt.Errorf("tempo trace %s: %d bytes exceed the %d byte cap: %w", traceID, len(body), maxTraceResponseBytes, domain.ErrTraceTooLarge)
	}
	return body, nil
}

// isTimeoutError reports whether err is a network timeout (the http.Client
// timeout surfaces as a *url.Error wrapping an interface{ Timeout() bool }).
func isTimeoutError(err error) bool {
	var t interface{ Timeout() bool }
	return errors.As(err, &t) && t.Timeout()
}

// decodeTrace decodes Tempo's protobuf-JSON payload into typed structs and
// reconstructs the span tree.
func decodeTrace(traceID string, body []byte) (*domain.TraceInfo, error) {
	var payload tempoTrace
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode tempo response: %w", err)
	}
	return reconstructTrace(traceID, &payload)
}

// reconstructTrace builds the span tree from the decoded payload: duplicate span
// records (the Dagger CLI exports a start and a finish record per operation) are
// merged, children are linked to their parents, and the root is picked as the
// earliest-starting parentless span.
func reconstructTrace(traceID string, payload *tempoTrace) (*domain.TraceInfo, error) {
	spans, err := extractSpans(payload)
	if err != nil {
		return nil, err
	}

	nodes := make(map[string]*domain.SpanNode, len(spans))
	order := make([]*domain.SpanNode, 0, len(spans))
	for _, s := range spans {
		if existing, ok := nodes[s.SpanID]; ok {
			mergeSpanNode(existing, s)
		} else {
			nodes[s.SpanID] = s
			order = append(order, s)
		}
	}

	// Link children to their parents, collecting any spans whose parent is
	// absent (the root, plus any orphan whose parent Tempo has not indexed
	// yet). A naive "last parentless span wins" is fragile: while a trace is
	// still being ingested, Tempo can return a child span before its parent,
	// and a trace whose root record is missing would otherwise pick an
	// arbitrary span as root.
	var parentless []*domain.SpanNode
	for _, s := range order {
		parent, ok := nodes[s.ParentSpanID]
		if !ok {
			parentless = append(parentless, s)
			continue
		}
		parent.Children = append(parent.Children, s)
	}

	// A nested pipeline span whose parent arrived in a later batch/query would
	// still be parentless at this point; re-check the complete span map so it
	// attaches under its parent instead of surfacing at the root (where the UI
	// would show nested work as a parallel root step). With a complete Tempo
	// response this is a no-op; it hardens a streaming/partial response.
	parentless = attachDeferred(nodes, parentless)

	// Prefer the earliest-starting parentless span (the true root starts
	// first); tie-break in favour of the span that parents the most others.
	root := pickRoot(parentless)
	if root == nil && len(order) > 0 {
		// Every span claims a parent that is present (cycle or missing root
		// record): fall back to the earliest-starting span so the tree still
		// renders instead of showing an empty "no steps" state.
		root = pickRoot(order)
	}

	info := &domain.TraceInfo{
		TraceID:  traceID,
		RootSpan: root,
		Status:   "running",
	}

	if root != nil {
		info.StartTime = root.StartTime
		if v, ok := root.Attributes["dagger.io/engine.version"]; ok {
			info.Version = v
		}
		if v, ok := root.Attributes["dagger.io/ci"]; ok {
			info.CIProvider = v
		}
		if v, ok := root.Attributes["dagger.io/ci.repo"]; ok {
			info.CIRepo = v
		}
	}

	info.Status = traceStatus(root)
	info.DurationMS = traceDurationMS(order)
	info.Duration = time.Duration(info.DurationMS) * time.Millisecond

	return info, nil
}

// attachDeferred re-parents spans whose parent was indexed after the first
// linking pass (a nested pipeline span whose parent arrives in a later batch or
// query) and returns the spans that are still parentless. A self-referencing
// parent is left alone so a malformed span can never create a cycle.
func attachDeferred(byID map[string]*domain.SpanNode, deferred []*domain.SpanNode) []*domain.SpanNode {
	still := make([]*domain.SpanNode, 0, len(deferred))
	for _, s := range deferred {
		parent, ok := byID[s.ParentSpanID]
		if !ok || parent == s {
			still = append(still, s)
			continue
		}
		parent.Children = append(parent.Children, s)
	}
	return still
}

// pickRoot selects the most likely root span from a list of candidates: the
// span with the earliest start time, breaking ties in favour of the span that
// is the parent of the most other spans (the root typically has the largest
// fan-out and no parent of its own).
func pickRoot(candidates []*domain.SpanNode) *domain.SpanNode {
	var root *domain.SpanNode
	for _, s := range candidates {
		if root == nil {
			root = s
			continue
		}
		// A span with an unknown start time loses to one with a known start.
		if s.StartTime.IsZero() {
			continue
		}
		if root.StartTime.IsZero() || s.StartTime.Before(root.StartTime) {
			root = s
			continue
		}
		if s.StartTime.Equal(root.StartTime) && len(s.Children) > len(root.Children) {
			root = s
		}
	}
	return root
}

// mergeSpanNode folds a duplicate span (same span ID) into dst. The "finish"
// record carries the end time, status code and additional attributes, so those
// win; the "start" record supplies the start time when the finish record
// omits it.
func mergeSpanNode(dst, src *domain.SpanNode) {
	if dst.StartTime.IsZero() && !src.StartTime.IsZero() {
		dst.StartTime = src.StartTime
	}
	if dst.Duration == 0 && src.Duration != 0 {
		dst.Duration = src.Duration
		dst.DurationMS = src.DurationMS
	}
	if dst.Status == "running" && src.Status != "running" {
		dst.Status = src.Status
	}
	if dst.Name == "" && src.Name != "" {
		dst.Name = src.Name
	}
	if dst.TraceID == "" && src.TraceID != "" {
		dst.TraceID = src.TraceID
	}
	if dst.ParentSpanID == "" && src.ParentSpanID != "" {
		// Tempo can return one duplicate record with the parent absent (or
		// empty) and another with it present; keep whichever is non-empty so
		// the span links into the tree instead of being mistaken for a root.
		dst.ParentSpanID = src.ParentSpanID
	}
	for k, v := range src.Attributes {
		if _, ok := dst.Attributes[k]; !ok {
			dst.Attributes[k] = v
		}
	}
	// Span events only exist on the finish record: the start record is exported
	// before any event (e.g. "Container exited" with exit.code) can have fired,
	// so whichever record carries events must win.
	if len(dst.Events) == 0 && len(src.Events) > 0 {
		dst.Events = src.Events
	}
}

// traceStatus derives the overall trace status from the root span. The root
// span represents the whole run; until it carries a final status the pipeline
// is still in flight, so we report "running". Child spans can finish (and even
// fail) while sibling steps are still executing, so deriving the status from
// any single child would surface a final state prematurely.
func traceStatus(root *domain.SpanNode) string {
	if root == nil {
		return "running"
	}
	switch root.Status {
	case "success", "failed":
		return root.Status
	default:
		return "running"
	}
}

// traceDurationMS computes the trace duration as the span of time between the
// earliest span start and the latest span end. This is more robust than using
// the root span alone, whose finish record is often absent in Tempo.
func traceDurationMS(spans []*domain.SpanNode) int64 {
	var minStart, maxEnd int64
	for _, s := range spans {
		if s.StartTime.IsZero() {
			continue
		}
		ns := s.StartTime.UnixNano()
		if minStart == 0 || ns < minStart {
			minStart = ns
		}
		if s.Duration > 0 {
			if endNS := ns + s.Duration.Nanoseconds(); endNS > maxEnd {
				maxEnd = endNS
			}
		}
	}
	if maxEnd <= minStart {
		return 0
	}
	return (maxEnd - minStart) / int64(time.Millisecond)
}

// extractSpans flattens the batches/scopeSpans/spans hierarchy into span nodes,
// enforcing the span and per-span attribute caps.
func extractSpans(payload *tempoTrace) ([]*domain.SpanNode, error) {
	var spans []*domain.SpanNode
	for _, batch := range payload.Batches {
		for _, scopeSpan := range batch.ScopeSpans {
			for i := range scopeSpan.Spans {
				span := &scopeSpan.Spans[i]
				if len(spans) >= maxTraceSpans {
					return nil, fmt.Errorf("tempo trace carries more than %d spans: %w", maxTraceSpans, domain.ErrTraceTooLarge)
				}
				if len(span.Attributes) > maxSpanAttributes {
					return nil, fmt.Errorf("span %s carries %d attributes (cap %d): %w", span.SpanID, len(span.Attributes), maxSpanAttributes, domain.ErrTraceTooLarge)
				}
				if node := spanToNode(span); node != nil {
					spans = append(spans, node)
				}
			}
		}
	}
	return spans, nil
}

// mapStatus maps an OTLP span status code to the internal status string. Tempo
// returns the code as a string ("STATUS_CODE_OK", ...); numeric codes (0/1/2)
// are accepted too.
func mapStatus(code string) string {
	switch code {
	case "STATUS_CODE_OK":
		return "success"
	case "STATUS_CODE_ERROR":
		return "failed"
	case "STATUS_CODE_UNSET":
		return "running"
	}
	return "running"
}

// spanToNode converts one decoded OTLP span into a SpanNode.
func spanToNode(s *tempoSpan) *domain.SpanNode {
	if s.SpanID == "" {
		return nil
	}
	node := &domain.SpanNode{
		SpanID:       s.SpanID,
		ParentSpanID: s.ParentSpanID,
		TraceID:      s.TraceID,
		Name:         s.Name,
		Status:       "running",
		Attributes:   make(map[string]string, len(s.Attributes)),
		Children:     []*domain.SpanNode{},
	}

	if code := s.Status.code(); code != "" {
		node.Status = code
	}

	if s.StartTimeUnixNano != "" {
		if ns, err := strconv.ParseInt(s.StartTimeUnixNano, 10, 64); err == nil {
			node.StartTime = time.Unix(0, ns)
		}
	}
	if s.EndTimeUnixNano != "" {
		if ns, err := strconv.ParseInt(s.EndTimeUnixNano, 10, 64); err == nil && ns > 0 &&
			(node.StartTime.IsZero() || ns >= node.StartTime.UnixNano()) {
			endTime := time.Unix(0, ns)
			node.Duration = endTime.Sub(node.StartTime)
			node.DurationMS = node.Duration.Milliseconds()
			// A span that ended without an explicit OK/ERROR status (OTLP
			// STATUS_CODE_UNSET, mapped to "running") has in fact completed
			// successfully; only a start-only record (end == 0) stays running.
			if node.Status == "running" {
				node.Status = "success"
			}
		}
	}

	for _, attr := range s.Attributes {
		if v, ok := attr.Value.flatten(); ok {
			node.Attributes[attr.Key] = v
		}
	}

	node.Events = parseSpanEvents(s.Events)

	return node
}

// tempoTrace is the subset of Tempo's protobuf-JSON trace response the read
// path needs.
type tempoTrace struct {
	Batches []tempoBatch `json:"batches"`
}

type tempoBatch struct {
	ScopeSpans []tempoScopeSpans `json:"scopeSpans"`
}

type tempoScopeSpans struct {
	Spans []tempoSpan `json:"spans"`
}

type tempoSpan struct {
	TraceID           string          `json:"traceId"`
	SpanID            string          `json:"spanId"`
	ParentSpanID      string          `json:"parentSpanId"`
	Name              string          `json:"name"`
	StartTimeUnixNano string          `json:"startTimeUnixNano"`
	EndTimeUnixNano   string          `json:"endTimeUnixNano"`
	Attributes        []tempoKeyValue `json:"attributes"`
	Events            []tempoEvent    `json:"events"`
	Status            tempoSpanStatus `json:"status"`
}

type tempoSpanStatus struct {
	Code json.RawMessage `json:"code"`
}

type tempoEvent struct {
	Name         string          `json:"name"`
	TimeUnixNano string          `json:"timeUnixNano"`
	Attributes   []tempoKeyValue `json:"attributes"`
}

type tempoKeyValue struct {
	Key   string        `json:"key"`
	Value tempoAnyValue `json:"value"`
}

type tempoAnyValue struct {
	StringValue *string          `json:"stringValue"`
	BoolValue   *bool            `json:"boolValue"`
	IntValue    json.RawMessage  `json:"intValue"`
	DoubleValue *float64         `json:"doubleValue"`
	ArrayValue  *tempoArrayValue `json:"arrayValue"`
}

type tempoArrayValue struct {
	Values []tempoAnyValue `json:"values"`
}

// statusCode returns the mapped status of the decoded OTLP status. It accepts
// both the protobuf-JSON string form ("STATUS_CODE_OK") and a numeric code.
func (s tempoSpanStatus) code() string {
	raw := bytes.TrimSpace(s.Code)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return ""
	}
	if raw[0] == '"' {
		var str string
		if err := json.Unmarshal(raw, &str); err == nil {
			return mapStatus(str)
		}
		return ""
	}
	if n, err := strconv.Atoi(string(raw)); err == nil {
		switch n {
		case 1:
			return "success"
		case 2:
			return "failed"
		}
	}
	return ""
}

// flatten returns the string form of any OTLP AnyValue: string, bool, int,
// double, or an array of strings (encoded as a JSON array string, e.g.
// `["go","build"]`). The second return is false when the value carries no
// representable scalar. Array elements that are not strings are skipped (Dagger
// exec arrays are string-valued).
func (v tempoAnyValue) flatten() (string, bool) {
	if v.StringValue != nil {
		return *v.StringValue, true
	}
	if v.BoolValue != nil {
		// Dagger UI hints (dagger.io/ui.*) are boolean attributes; encode them
		// so the frontend can collapse/passthrough.
		return strconv.FormatBool(*v.BoolValue), true
	}
	if raw := bytes.TrimSpace(v.IntValue); len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
		// protojson encodes int64 as a string; accept a JSON number too.
		if raw[0] == '"' {
			var str string
			if err := json.Unmarshal(raw, &str); err == nil {
				return str, true
			}
			return "", false
		}
		if f, err := strconv.ParseFloat(string(raw), 64); err == nil {
			return strconv.FormatInt(int64(f), 10), true
		}
		return "", false
	}
	if v.DoubleValue != nil {
		return strconv.FormatFloat(*v.DoubleValue, 'g', -1, 64), true
	}
	if v.ArrayValue != nil {
		strs := make([]string, 0, len(v.ArrayValue.Values))
		for _, item := range v.ArrayValue.Values {
			if item.StringValue != nil {
				strs = append(strs, *item.StringValue)
			}
		}
		if len(strs) == 0 {
			return "", false
		}
		encoded, err := json.Marshal(strs)
		if err != nil {
			return "", false
		}
		return string(encoded), true
	}
	return "", false
}

// parseSpanEvents decodes the OTLP events array into []domain.SpanEvent,
// flattening each attribute value. Malformed entries are skipped rather than
// failing the whole span.
func parseSpanEvents(events []tempoEvent) []domain.SpanEvent {
	if len(events) == 0 {
		return nil
	}
	out := make([]domain.SpanEvent, 0, len(events))
	for _, e := range events {
		ev := domain.SpanEvent{Name: e.Name}
		if e.TimeUnixNano != "" {
			if ns, err := strconv.ParseInt(e.TimeUnixNano, 10, 64); err == nil {
				ev.TimeUnixNs = ns
			}
		}
		if len(e.Attributes) > 0 {
			ev.Attributes = make(map[string]string, len(e.Attributes))
			for _, attr := range e.Attributes {
				if v, ok := attr.Value.flatten(); ok {
					ev.Attributes[attr.Key] = v
				}
			}
		}
		out = append(out, ev)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// weightedLimiter bounds concurrent work by a byte weight. It is a small
// context-aware counting semaphore: acquire blocks until the requested weight
// fits the budget or the context ends.
type weightedLimiter struct {
	mu     sync.Mutex
	budget int64
	inUse  int64
}

func newWeightedLimiter(budget int64) *weightedLimiter {
	return &weightedLimiter{budget: budget}
}

// acquire reserves weight w, clamping w to the whole budget so a single request
// larger than the budget can still proceed (alone).
func (l *weightedLimiter) acquire(ctx context.Context, w int64) error {
	if w <= 0 {
		return nil
	}
	if w > l.budget {
		w = l.budget
	}
	for {
		l.mu.Lock()
		if l.inUse+w <= l.budget {
			l.inUse += w
			l.mu.Unlock()
			return nil
		}
		l.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func (l *weightedLimiter) release(w int64) {
	if w <= 0 {
		return
	}
	if w > l.budget {
		w = l.budget
	}
	l.mu.Lock()
	l.inUse -= w
	if l.inUse < 0 {
		l.inUse = 0
	}
	l.mu.Unlock()
}

// traceTemplateCache is a byte-budgeted LRU of immutable TraceInfo templates.
// Entries are keyed by trace ID; the eviction order is least-recently-used, and
// a template larger than the whole budget is never stored.
type traceTemplateCache struct {
	mu     sync.Mutex
	budget int64
	used   int64
	order  *list.List
	items  map[string]*list.Element
}

type templateEntry struct {
	traceID string
	tmpl    *domain.TraceInfo
	size    int64
}

func newTraceTemplateCache(budget int64) *traceTemplateCache {
	return &traceTemplateCache{
		budget: budget,
		order:  list.New(),
		items:  make(map[string]*list.Element),
	}
}

// get returns the cached template and marks it most recently used.
func (c *traceTemplateCache) get(traceID string) (*domain.TraceInfo, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[traceID]
	if !ok {
		return nil, false
	}
	c.order.MoveToFront(el)
	return el.Value.(*templateEntry).tmpl, true
}

// put stores a template, evicting least-recently-used entries until it fits.
func (c *traceTemplateCache) put(traceID string, tmpl *domain.TraceInfo) {
	size := estimateTraceBytes(tmpl)
	if size <= 0 || size > c.budget {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[traceID]; ok {
		c.order.Remove(el)
		c.used -= el.Value.(*templateEntry).size
		delete(c.items, traceID)
	}
	for c.used+size > c.budget {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		entry := oldest.Value.(*templateEntry)
		c.order.Remove(oldest)
		delete(c.items, entry.traceID)
		c.used -= entry.size
	}
	c.items[traceID] = c.order.PushFront(&templateEntry{traceID: traceID, tmpl: tmpl, size: size})
	c.used += size
}

// estimateTraceBytes approximates the heap footprint of a reconstructed trace so
// the cache can be budgeted in bytes rather than entries. The estimate counts
// the string payloads plus a fixed per-object overhead; the per-attribute
// overhead is calibrated against a measured witness-shaped reconstruction
// (46 976 unique spans, 9 attributes each): with 48 bytes per map entry the
// estimate ran ~7 % under the measured tree, so 64 bytes per entry makes the
// estimate slightly conservative (over-counting is safe for a budget: the
// cache then holds a little less than the nominal budget of real heap).
func estimateTraceBytes(tmpl *domain.TraceInfo) int64 {
	if tmpl == nil {
		return 0
	}
	const (
		nodeOverhead      = 240 // SpanNode struct + slice headers
		attrOverhead      = 64  // map bucket entry incl. growth slack
		eventOverhead     = 64
		execOverhead      = 96
		envOverhead       = 64
		attributeValueCap = 64 // most attribute values are short ids/kinds
	)
	var total int64
	var walk func(n *domain.SpanNode)
	walk = func(n *domain.SpanNode) {
		if n == nil {
			return
		}
		total += nodeOverhead + int64(len(n.SpanID)+len(n.ParentSpanID)+len(n.Name))
		for k, v := range n.Attributes {
			total += attrOverhead + int64(len(k)+len(v))
		}
		for _, e := range n.Events {
			total += eventOverhead + int64(len(e.Name))
			for k, v := range e.Attributes {
				total += attrOverhead + int64(len(k)+len(v))
			}
		}
		for _, l := range n.Logs {
			total += eventOverhead + int64(len(l.Message))
		}
		if n.Exec != nil {
			total += execOverhead + int64(len(n.Exec.Command)+len(n.Exec.Cwd)+len(n.Exec.User))
			for _, a := range n.Exec.Args {
				total += int64(len(a))
			}
			for _, env := range n.Exec.Env {
				total += envOverhead + int64(len(env.Name)+len(env.Value))
			}
		}
		if n.Test != nil {
			total += execOverhead + int64(len(n.Test.Name)+len(n.Test.Suite)+len(n.Test.File))
		}
		for _, c := range n.Children {
			walk(c)
		}
	}
	walk(tmpl.RootSpan)
	total += int64(len(tmpl.TraceID)+len(tmpl.Version)+len(tmpl.CIProvider)+len(tmpl.CIRepo)+len(tmpl.URL)) + attributeValueCap
	for _, t := range tmpl.Tests {
		total += execOverhead + int64(len(t.Name)+len(t.Suite)+len(t.File))
	}
	return total
}
