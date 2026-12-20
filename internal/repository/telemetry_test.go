package repository

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// The reconstruction tests are written against Tempo's JSON shape, so they
// build map-shaped fixtures and decode them through the typed payload the
// production read path uses. Malformed fixtures decode to zero values, which is
// what the pre-typed tests asserted (`nil`/empty results).
func decodeTempoFixture(raw map[string]interface{}) *tempoTrace {
	payload := &tempoTrace{}
	if raw == nil {
		return payload
	}
	blob, err := json.Marshal(raw)
	if err != nil {
		return payload
	}
	if err := json.Unmarshal(blob, payload); err != nil {
		return &tempoTrace{}
	}
	return payload
}

func reconstructFixture(traceID string, raw map[string]interface{}) *domain.TraceInfo {
	info, err := reconstructTrace(traceID, decodeTempoFixture(raw))
	if err != nil {
		return nil
	}
	return info
}

// extractSpansFixture mirrors the pre-typed helper's contract (spans only); the
// error case is covered by TestExtractSpansEnforcesCaps.
func extractSpansFixture(raw map[string]interface{}) []*domain.SpanNode {
	spans, err := extractSpans(decodeTempoFixture(raw))
	if err != nil {
		return nil
	}
	return spans
}

func spanNodeFixture(raw map[string]interface{}) *domain.SpanNode {
	if raw == nil {
		return nil
	}
	payload := decodeTempoFixture(map[string]interface{}{"batches": []interface{}{
		map[string]interface{}{"scopeSpans": []interface{}{
			map[string]interface{}{"spans": []interface{}{raw}},
		}},
	}})
	for _, batch := range payload.Batches {
		for _, scope := range batch.ScopeSpans {
			for _, span := range scope.Spans {
				return spanToNode(&span)
			}
		}
	}
	return nil
}

func parseSpanEventsFixture(raw interface{}) []domain.SpanEvent {
	blob, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var events []tempoEvent
	if err := json.Unmarshal(blob, &events); err != nil {
		return nil
	}
	return parseSpanEvents(events)
}

func TestNewLogsClient(t *testing.T) {
	client := NewLogsClient("http://loki:3100")
	if client == nil {
		t.Fatal("nil logs client")
	}
	if client.lokiURL != "http://loki:3100" {
		t.Fatalf("lokiURL = %q", client.lokiURL)
	}
}

func TestNewLogsClientEmptyURL(t *testing.T) {
	client := NewLogsClient("")
	if client == nil {
		t.Fatal("nil logs client")
	}
}

func TestNewMetricsClient(t *testing.T) {
	client := NewMetricsClient("http://victoria:8428")
	if client == nil {
		t.Fatal("nil metrics client")
	}
	if client.victoriaURL != "http://victoria:8428" {
		t.Fatalf("victoriaURL = %q", client.victoriaURL)
	}
}

func TestNewMetricsClientEmptyURL(t *testing.T) {
	client := NewMetricsClient("")
	if client == nil {
		t.Fatal("nil metrics client")
	}
}

func TestNewSpanTreeReconstructor(t *testing.T) {
	r := NewSpanTreeReconstructor("http://tempo:3200")
	if r == nil {
		t.Fatal("nil reconstructor")
	}
	if r.tempoURL != "http://tempo:3200" {
		t.Fatalf("tempoURL = %q", r.tempoURL)
	}
}

func TestSanitizeLogQLValue(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"simple", "simple"},
		{`contains"quote`, `contains\"quote`},
		{`has{brace`, `has\{brace`},
		{"multi\nline", `multi\nline`},
		{`back\slash`, `back\\slash`},
	}

	for _, tt := range tests {
		got := sanitizeLogQLValue(tt.input)
		if got != tt.want {
			t.Fatalf("sanitizeLogQLValue(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

func TestParseNanos(t *testing.T) {
	ts, err := parseNanos("1700000000000000000")
	if err != nil {
		t.Fatalf("parseNanos: %v", err)
	}
	if ts.UnixNano() != 1700000000000000000 {
		t.Fatalf("unexpected timestamp: %v", ts)
	}
}

func TestParseNanosInvalid(t *testing.T) {
	_, err := parseNanos("not-a-number")
	if err == nil {
		t.Fatal("expected error for invalid nanos")
	}
}

func TestNewLiveHub(t *testing.T) {
	hub := NewLiveHub()
	if hub == nil {
		t.Fatal("nil hub")
	}
}

func TestLiveHubBroadcastNoClients(t *testing.T) {
	hub := NewLiveHub()
	// Should not panic.
	hub.Broadcast("test-trace", map[string]string{"status": "running"})
}

func TestLiveHubBroadcastWithClient(t *testing.T) {
	hub := NewLiveHub()

	client := &LiveClient{
		TraceID: "test-trace",
		Send:    make(chan []byte, 256),
		done:    make(chan struct{}),
	}

	// Directly add to internal map to bypass writePump.
	hub.mu.Lock()
	if hub.clients["test-trace"] == nil {
		hub.clients["test-trace"] = make(map[*LiveClient]bool)
	}
	hub.clients["test-trace"][client] = true
	hub.mu.Unlock()

	hub.Broadcast("test-trace", map[string]string{"status": "done"})

	select {
	case msg := <-client.Send:
		if len(msg) == 0 {
			t.Fatal("empty message received")
		}
	default:
		t.Fatal("expected message in send channel")
	}
}

func TestLiveHubBroadcast(t *testing.T) {
	hub := NewLiveHub()

	client := &LiveClient{
		TraceID: "test-trace",
		Send:    make(chan []byte, 256),
		done:    make(chan struct{}),
	}

	hub.mu.Lock()
	if hub.clients["test-trace"] == nil {
		hub.clients["test-trace"] = make(map[*LiveClient]bool)
	}
	hub.clients["test-trace"][client] = true
	hub.mu.Unlock()

	hub.Broadcast("test-trace", map[string]string{"type": "trace_update"})

	select {
	case msg := <-client.Send:
		if string(msg) != `{"type":"trace_update"}` {
			t.Fatalf("message = %s, want JSON event", msg)
		}
	default:
		t.Fatal("expected message in send channel")
	}
}

func TestLiveHubBroadcastOtherTrace(t *testing.T) {
	hub := NewLiveHub()

	client := &LiveClient{
		TraceID: "trace-a",
		Send:    make(chan []byte, 256),
		done:    make(chan struct{}),
	}

	hub.mu.Lock()
	if hub.clients["trace-a"] == nil {
		hub.clients["trace-a"] = make(map[*LiveClient]bool)
	}
	hub.clients["trace-a"][client] = true
	hub.mu.Unlock()

	// Broadcast to a different trace must not reach trace-a's client.
	hub.Broadcast("trace-b", map[string]string{"type": "trace_update"})

	select {
	case msg := <-client.Send:
		t.Fatalf("unexpected message received: %s", msg)
	default:
	}
}

func TestLiveClientDone(t *testing.T) {
	c := &LiveClient{
		TraceID: "test-trace",
		Send:    make(chan []byte, 256),
		done:    make(chan struct{}),
	}
	done := c.Done()
	if done == nil {
		t.Fatal("nil done channel")
	}
}

func TestExtractSpansNilInput(t *testing.T) {
	spans := extractSpansFixture(nil)
	if spans != nil {
		t.Fatalf("expected nil, got %v", spans)
	}
}

func TestExtractSpansNoBatches(t *testing.T) {
	spans := extractSpansFixture(map[string]interface{}{})
	if spans != nil {
		t.Fatalf("expected nil, got %v", spans)
	}
}

func TestExtractSpansBatchesWrongType(t *testing.T) {
	spans := extractSpansFixture(map[string]interface{}{"batches": "not-a-slice"})
	if spans != nil {
		t.Fatalf("expected nil, got %v", spans)
	}
}

func TestMapToSpanNodeNil(t *testing.T) {
	node := spanNodeFixture(nil)
	if node != nil {
		t.Fatalf("expected nil, got %v", node)
	}
}

func TestMapToSpanNodeEmptyID(t *testing.T) {
	node := spanNodeFixture(map[string]interface{}{"spanId": ""})
	if node != nil {
		t.Fatalf("expected nil, got %v", node)
	}
}

func TestMapToSpanNodeBasic(t *testing.T) {
	node := spanNodeFixture(map[string]interface{}{
		"spanId":  "abc123",
		"traceId": "trace-1",
		"name":    "test-operation",
	})
	if node == nil {
		t.Fatal("nil span node")
	}
	if node.SpanID != "abc123" {
		t.Fatalf("spanID = %q", node.SpanID)
	}
	if node.Name != "test-operation" {
		t.Fatalf("name = %q", node.Name)
	}
}

func TestMapToSpanNodeStatus(t *testing.T) {
	node := spanNodeFixture(map[string]interface{}{
		"spanId": "abc123",
		"status": map[string]interface{}{"code": float64(2)},
	})
	if node == nil {
		t.Fatal("nil node")
	}
	if node.Status != "failed" {
		t.Fatalf("expected failed status, got %q", node.Status)
	}
}

func TestMapToSpanNodeStatusString(t *testing.T) {
	tests := []struct {
		code string
		want string
	}{
		{"STATUS_CODE_OK", "success"},
		{"STATUS_CODE_ERROR", "failed"},
		{"STATUS_CODE_UNSET", "running"},
	}
	for _, tt := range tests {
		node := spanNodeFixture(map[string]interface{}{
			"spanId": "abc123",
			"status": map[string]interface{}{"code": tt.code},
		})
		if node == nil {
			t.Fatal("nil node")
		}
		if node.Status != tt.want {
			t.Fatalf("status for %q = %q, want %q", tt.code, node.Status, tt.want)
		}
	}
}

func TestMapToSpanNodeStatusMissingDefaultsRunning(t *testing.T) {
	node := spanNodeFixture(map[string]interface{}{"spanId": "abc123"})
	if node == nil {
		t.Fatal("nil node")
	}
	if node.Status != "running" {
		t.Fatalf("status = %q, want running", node.Status)
	}
}

func TestMapToSpanNodeTimestamps(t *testing.T) {
	node := spanNodeFixture(map[string]interface{}{
		"spanId":            "abc123",
		"startTimeUnixNano": "1000000000",
		"endTimeUnixNano":   "5000000000",
	})
	if node == nil {
		t.Fatal("nil node")
	}
	if node.StartTime.UnixNano() != 1000000000 {
		t.Fatalf("startTime = %v", node.StartTime.UnixNano())
	}
	if node.Duration != 4000000000 {
		t.Fatalf("duration = %v", node.Duration)
	}
}

func TestMapToSpanNodeAttributes(t *testing.T) {
	node := spanNodeFixture(map[string]interface{}{
		"spanId": "abc123",
		"attributes": []interface{}{
			map[string]interface{}{
				"key": "dagger.io/engine.version",
				"value": map[string]interface{}{
					"stringValue": "v0.21.4",
				},
			},
		},
	})
	if node == nil {
		t.Fatal("nil node")
	}
	if node.Attributes["dagger.io/engine.version"] != "v0.21.4" {
		t.Fatalf("attribute = %q", node.Attributes["dagger.io/engine.version"])
	}
}

func TestMapToSpanNodeBoolAttribute(t *testing.T) {
	node := spanNodeFixture(map[string]interface{}{
		"spanId": "abc123",
		"attributes": []interface{}{
			map[string]interface{}{
				"key": "dagger.io/ui.passthrough",
				"value": map[string]interface{}{
					"boolValue": true,
				},
			},
		},
	})
	if node == nil {
		t.Fatal("nil node")
	}
	if node.Attributes["dagger.io/ui.passthrough"] != "true" {
		t.Fatalf("attribute = %q, want true", node.Attributes["dagger.io/ui.passthrough"])
	}
}

func TestMapToSpanNodeArrayAttribute(t *testing.T) {
	node := spanNodeFixture(map[string]interface{}{
		"spanId": "abc123",
		"attributes": []interface{}{
			map[string]interface{}{
				"key": "dagger.io/exec.args",
				"value": map[string]interface{}{
					"arrayValue": map[string]interface{}{
						"values": []interface{}{
							map[string]interface{}{"stringValue": "go"},
							map[string]interface{}{"stringValue": "build"},
							map[string]interface{}{"stringValue": "./..."},
						},
					},
				},
			},
		},
	})
	if node == nil {
		t.Fatal("nil node")
	}
	if got := node.Attributes["dagger.io/exec.args"]; got != `["go","build","./..."]` {
		t.Fatalf("array attribute = %q, want JSON array string", got)
	}
}

func TestMapToSpanNodeArrayAttributeSkipsNonStrings(t *testing.T) {
	node := spanNodeFixture(map[string]interface{}{
		"spanId": "abc123",
		"attributes": []interface{}{
			map[string]interface{}{
				"key": "dagger.io/exec.args",
				"value": map[string]interface{}{
					"arrayValue": map[string]interface{}{
						"values": []interface{}{
							map[string]interface{}{"intValue": "7"},
							map[string]interface{}{"stringValue": "go"},
						},
					},
				},
			},
		},
	})
	if node == nil {
		t.Fatal("nil node")
	}
	if got := node.Attributes["dagger.io/exec.args"]; got != `["go"]` {
		t.Fatalf("array attribute = %q, want only the string element", got)
	}
}

func TestMapToSpanNodeIntAttribute(t *testing.T) {
	tests := []struct {
		name  string
		value map[string]interface{}
		want  string
	}{
		{"string int", map[string]interface{}{"intValue": "42"}, "42"},
		{"numeric int", map[string]interface{}{"intValue": float64(7)}, "7"},
		{"double", map[string]interface{}{"doubleValue": 1.5}, "1.5"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			node := spanNodeFixture(map[string]interface{}{
				"spanId": "abc123",
				"attributes": []interface{}{
					map[string]interface{}{"key": "exit.code", "value": tc.value},
				},
			})
			if node == nil {
				t.Fatal("nil node")
			}
			if got := node.Attributes["exit.code"]; got != tc.want {
				t.Fatalf("attribute = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestMapToSpanNodeUnrepresentableAttributeSkipped(t *testing.T) {
	node := spanNodeFixture(map[string]interface{}{
		"spanId": "abc123",
		"attributes": []interface{}{
			map[string]interface{}{"key": "empty.array", "value": map[string]interface{}{
				"arrayValue": map[string]interface{}{"values": []interface{}{}},
			}},
			map[string]interface{}{"key": "kvlist", "value": map[string]interface{}{
				"kvlistValue": map[string]interface{}{"values": []interface{}{}},
			}},
			map[string]interface{}{"key": "no.value"},
		},
	})
	if node == nil {
		t.Fatal("nil node")
	}
	if len(node.Attributes) != 0 {
		t.Fatalf("attributes = %v, want none", node.Attributes)
	}
}

func TestParseSpanEvents(t *testing.T) {
	node := spanNodeFixture(map[string]interface{}{
		"spanId": "abc123",
		"events": []interface{}{
			map[string]interface{}{
				"name":         "Container exited",
				"timeUnixNano": "1700000000000000000",
				"attributes": []interface{}{
					map[string]interface{}{
						"key":   "exit.code",
						"value": map[string]interface{}{"intValue": "1"},
					},
				},
			},
		},
	})
	if node == nil {
		t.Fatal("nil node")
	}
	if len(node.Events) != 1 {
		t.Fatalf("events = %d, want 1", len(node.Events))
	}
	ev := node.Events[0]
	if ev.Name != "Container exited" {
		t.Fatalf("event name = %q", ev.Name)
	}
	if ev.TimeUnixNs != 1700000000000000000 {
		t.Fatalf("event time = %d", ev.TimeUnixNs)
	}
	if ev.Attributes["exit.code"] != "1" {
		t.Fatalf("event exit.code = %q, want 1", ev.Attributes["exit.code"])
	}
}

func TestParseSpanEventsMalformed(t *testing.T) {
	tests := []struct {
		name string
		raw  interface{}
	}{
		{"not a slice", "nope"},
		{"non-map element", []interface{}{"nope"}},
		{"empty", []interface{}{}},
		{"bad timestamp", []interface{}{map[string]interface{}{"name": "x", "timeUnixNano": "not-a-number"}}},
		{"bad attribute", []interface{}{map[string]interface{}{
			"name":       "x",
			"attributes": []interface{}{map[string]interface{}{"key": "k"}},
		}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Must not panic.
			got := parseSpanEventsFixture(tc.raw)
			if tc.name == "bad timestamp" || tc.name == "bad attribute" {
				if len(got) != 1 {
					t.Fatalf("events = %d, want 1 (malformed fields skipped)", len(got))
				}
				return
			}
			if got != nil {
				t.Fatalf("events = %v, want nil", got)
			}
		})
	}
}

func TestReconstructEmptyTrace(t *testing.T) {
	info := reconstructFixture("test-trace", map[string]interface{}{})
	if info == nil {
		t.Fatal("nil trace info")
	}
	if info.TraceID != "test-trace" {
		t.Fatalf("traceID = %q", info.TraceID)
	}
}

func TestReconstructWithRoot(t *testing.T) {
	info := reconstructFixture("test-trace", map[string]interface{}{
		"batches": []interface{}{
			map[string]interface{}{
				"scopeSpans": []interface{}{
					map[string]interface{}{
						"spans": []interface{}{
							map[string]interface{}{
								"spanId":            "root",
								"traceId":           "test-trace",
								"name":              "root-op",
								"startTimeUnixNano": "1000000",
								"endTimeUnixNano":   "2000000",
								"status":            map[string]interface{}{"code": float64(1)},
							},
							map[string]interface{}{
								"spanId":       "child",
								"parentSpanId": "root",
								"traceId":      "test-trace",
								"name":         "child-op",
							},
						},
					},
				},
			},
		},
	})
	if info == nil {
		t.Fatal("nil trace info")
	}
	if info.RootSpan == nil {
		t.Fatal("nil root span")
	}
	if info.RootSpan.Name != "root-op" {
		t.Fatalf("root name = %q", info.RootSpan.Name)
	}
	if len(info.RootSpan.Children) != 1 {
		t.Fatalf("expected 1 child, got %d", len(info.RootSpan.Children))
	}
	if info.RootSpan.Children[0].Name != "child-op" {
		t.Fatalf("child name = %q", info.RootSpan.Children[0].Name)
	}
	if info.Status != "success" {
		t.Fatalf("status = %q", info.Status)
	}
}

func TestReconstructMergesDuplicateSpans(t *testing.T) {
	info := reconstructFixture("test-trace", map[string]interface{}{
		"batches": []interface{}{
			map[string]interface{}{
				"scopeSpans": []interface{}{
					map[string]interface{}{
						"spans": []interface{}{
							map[string]interface{}{
								"spanId":            "root",
								"traceId":           "test-trace",
								"name":              "root-op",
								"startTimeUnixNano": "1000000",
							},
							// finish record for the same span ID.
							map[string]interface{}{
								"spanId":            "root",
								"traceId":           "test-trace",
								"name":              "root-op",
								"startTimeUnixNano": "1000000",
								"endTimeUnixNano":   "4000000",
								"status":            map[string]interface{}{"code": "STATUS_CODE_OK"},
							},
						},
					},
				},
			},
		},
	})
	if info == nil {
		t.Fatal("nil trace info")
	}
	if info.RootSpan == nil {
		t.Fatal("nil root span")
	}
	// The two records must collapse into a single root node.
	if len(info.RootSpan.Children) != 0 {
		t.Fatalf("expected 0 children after merge, got %d", len(info.RootSpan.Children))
	}
	if info.RootSpan.Duration != 3000000 {
		t.Fatalf("duration = %v, want 3ms", info.RootSpan.Duration)
	}
	if info.RootSpan.DurationMS != 3 {
		t.Fatalf("duration_ms = %d, want 3", info.RootSpan.DurationMS)
	}
	if info.RootSpan.Status != "success" {
		t.Fatalf("status = %q, want success", info.RootSpan.Status)
	}
	if info.DurationMS != 3 {
		t.Fatalf("trace duration_ms = %d, want 3", info.DurationMS)
	}
	if info.Status != "success" {
		t.Fatalf("trace status = %q, want success", info.Status)
	}
}

// TestReconstructMergesDuplicateSpanEvents proves the finish record's span
// events survive the duplicate-span merge. The Dagger CLI exports the start
// record (no events — none can have fired yet) before the finish record, which
// carries "Container exited" with exit.code; whichever order Tempo returns the
// records in, the merged node must keep the event or the exec exit code is
// lost.
func TestReconstructMergesDuplicateSpanEvents(t *testing.T) {
	startRecord := func() map[string]interface{} {
		return map[string]interface{}{
			"spanId":            "root",
			"traceId":           "test-trace",
			"name":              "exec.run",
			"startTimeUnixNano": "1000000",
		}
	}
	finishRecord := func() map[string]interface{} {
		return map[string]interface{}{
			"spanId":            "root",
			"traceId":           "test-trace",
			"name":              "exec.run",
			"startTimeUnixNano": "1000000",
			"endTimeUnixNano":   "4000000",
			"status":            map[string]interface{}{"code": "STATUS_CODE_OK"},
			"events": []interface{}{
				map[string]interface{}{
					"name":         "Container exited",
					"timeUnixNano": "4000000",
					"attributes": []interface{}{
						map[string]interface{}{
							"key":   "exit.code",
							"value": map[string]interface{}{"intValue": "1"},
						},
					},
				},
			},
		}
	}

	tests := []struct {
		name  string
		order []map[string]interface{}
	}{
		{"start then finish", []map[string]interface{}{startRecord(), finishRecord()}},
		{"finish then start", []map[string]interface{}{finishRecord(), startRecord()}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			spans := make([]interface{}, 0, len(tc.order))
			for _, s := range tc.order {
				spans = append(spans, s)
			}
			info := reconstructFixture("test-trace", map[string]interface{}{
				"batches": []interface{}{
					map[string]interface{}{
						"scopeSpans": []interface{}{
							map[string]interface{}{"spans": spans},
						},
					},
				},
			})
			if info == nil || info.RootSpan == nil {
				t.Fatal("nil root span")
			}
			if len(info.RootSpan.Events) != 1 {
				t.Fatalf("events = %d, want 1 (finish record's event must survive the merge)", len(info.RootSpan.Events))
			}
			ev := info.RootSpan.Events[0]
			if ev.Name != "Container exited" || ev.Attributes["exit.code"] != "1" {
				t.Fatalf("event = %+v, want Container exited with exit.code=1", ev)
			}
		})
	}
}

func TestTraceDurationMSAcrossSpans(t *testing.T) {
	info := reconstructFixture("test-trace", map[string]interface{}{
		"batches": []interface{}{
			map[string]interface{}{
				"scopeSpans": []interface{}{
					map[string]interface{}{
						"spans": []interface{}{
							map[string]interface{}{
								"spanId":            "root",
								"traceId":           "test-trace",
								"name":              "root-op",
								"startTimeUnixNano": "1000000000",
							},
							map[string]interface{}{
								"spanId":            "child",
								"parentSpanId":      "root",
								"traceId":           "test-trace",
								"name":              "child-op",
								"startTimeUnixNano": "5000000000",
								"endTimeUnixNano":   "26000000000",
								"status":            map[string]interface{}{"code": "STATUS_CODE_OK"},
							},
						},
					},
				},
			},
		},
	})
	if info == nil {
		t.Fatal("nil trace info")
	}
	// Duration spans earliest start (1s) to latest end (26s) = 25s.
	if info.DurationMS != 25000 {
		t.Fatalf("duration_ms = %d, want 25000", info.DurationMS)
	}
	// The root span has no final status yet, so the trace must stay running
	// even though a child already completed successfully.
	if info.Status != "running" {
		t.Fatalf("status = %q, want running", info.Status)
	}
}

// A failed child must not finalise the trace while the root span is still
// running: sibling steps may still be in flight, so the trace stays "running".
func TestTraceStatusRunningWithFailedChild(t *testing.T) {
	info := reconstructFixture("test-trace", map[string]interface{}{
		"batches": []interface{}{
			map[string]interface{}{
				"scopeSpans": []interface{}{
					map[string]interface{}{
						"spans": []interface{}{
							map[string]interface{}{
								"spanId":            "root",
								"traceId":           "test-trace",
								"name":              "root-op",
								"startTimeUnixNano": "1000000000",
							},
							map[string]interface{}{
								"spanId":            "child",
								"parentSpanId":      "root",
								"traceId":           "test-trace",
								"name":              "child-op",
								"startTimeUnixNano": "2000000000",
								"endTimeUnixNano":   "3000000000",
								"status":            map[string]interface{}{"code": "STATUS_CODE_ERROR"},
							},
						},
					},
				},
			},
		},
	})
	if info == nil {
		t.Fatal("nil trace info")
	}
	if info.Status != "running" {
		t.Fatalf("status = %q, want running", info.Status)
	}
}

// When the root span itself finishes with an error the trace is failed.
func TestTraceStatusFailedRoot(t *testing.T) {
	info := reconstructFixture("test-trace", map[string]interface{}{
		"batches": []interface{}{
			map[string]interface{}{
				"scopeSpans": []interface{}{
					map[string]interface{}{
						"spans": []interface{}{
							map[string]interface{}{
								"spanId":            "root",
								"traceId":           "test-trace",
								"name":              "root-op",
								"startTimeUnixNano": "1000000000",
								"endTimeUnixNano":   "3000000000",
								"status":            map[string]interface{}{"code": "STATUS_CODE_ERROR"},
							},
						},
					},
				},
			},
		},
	})
	if info == nil {
		t.Fatal("nil trace info")
	}
	if info.Status != "failed" {
		t.Fatalf("status = %q, want failed", info.Status)
	}
}

func TestReconstructPicksEarliestParentlessAsRoot(t *testing.T) {
	info := reconstructFixture("test-trace", map[string]interface{}{
		"batches": []interface{}{
			map[string]interface{}{
				"scopeSpans": []interface{}{
					map[string]interface{}{
						"spans": []interface{}{
							// Orphan child emitted before its parent is indexed:
							// it is parentless but must NOT win the root slot.
							map[string]interface{}{
								"spanId":            "orphan",
								"parentSpanId":      "missing-parent",
								"traceId":           "test-trace",
								"name":              "orphan-op",
								"startTimeUnixNano": "5000000000",
							},
							map[string]interface{}{
								"spanId":            "root",
								"traceId":           "test-trace",
								"name":              "root-op",
								"startTimeUnixNano": "1000000000",
							},
						},
					},
				},
			},
		},
	})
	if info == nil {
		t.Fatal("nil trace info")
	}
	if info.RootSpan == nil {
		t.Fatal("nil root span")
	}
	if info.RootSpan.Name != "root-op" {
		t.Fatalf("root name = %q, want root-op (earliest start)", info.RootSpan.Name)
	}
}

func TestReconstructTieBreakByChildCount(t *testing.T) {
	info := reconstructFixture("test-trace", map[string]interface{}{
		"batches": []interface{}{
			map[string]interface{}{
				"scopeSpans": []interface{}{
					map[string]interface{}{
						"spans": []interface{}{
							map[string]interface{}{
								"spanId":            "real-root",
								"traceId":           "test-trace",
								"name":              "real-root",
								"startTimeUnixNano": "1000000000",
							},
							map[string]interface{}{
								"spanId":            "other-parentless",
								"traceId":           "test-trace",
								"name":              "other-parentless",
								"startTimeUnixNano": "1000000000",
							},
							map[string]interface{}{
								"spanId":            "c1",
								"parentSpanId":      "real-root",
								"traceId":           "test-trace",
								"name":              "c1",
								"startTimeUnixNano": "2000000000",
							},
							map[string]interface{}{
								"spanId":            "c2",
								"parentSpanId":      "real-root",
								"traceId":           "test-trace",
								"name":              "c2",
								"startTimeUnixNano": "3000000000",
							},
						},
					},
				},
			},
		},
	})
	if info == nil {
		t.Fatal("nil trace info")
	}
	if info.RootSpan == nil || info.RootSpan.Name != "real-root" {
		t.Fatalf("root = %v, want real-root (parents the most spans)", info.RootSpan)
	}
}

func TestReconstructMergesParentPresentButEmpty(t *testing.T) {
	info := reconstructFixture("test-trace", map[string]interface{}{
		"batches": []interface{}{
			map[string]interface{}{
				"scopeSpans": []interface{}{
					map[string]interface{}{
						"spans": []interface{}{
							map[string]interface{}{
								"spanId":            "root",
								"traceId":           "test-trace",
								"name":              "root-op",
								"startTimeUnixNano": "1000000",
							},
							// Start record omits the parent; finish record has it.
							map[string]interface{}{
								"spanId":            "child",
								"traceId":           "test-trace",
								"name":              "child-op",
								"startTimeUnixNano": "2000000",
							},
							map[string]interface{}{
								"spanId":            "child",
								"parentSpanId":      "root",
								"traceId":           "test-trace",
								"name":              "child-op",
								"startTimeUnixNano": "2000000",
								"endTimeUnixNano":   "3000000",
							},
						},
					},
				},
			},
		},
	})
	if info == nil || info.RootSpan == nil {
		t.Fatal("nil trace/root")
	}
	if len(info.RootSpan.Children) != 1 {
		t.Fatalf("expected 1 child, got %d", len(info.RootSpan.Children))
	}
	if info.RootSpan.Children[0].Name != "child-op" {
		t.Fatalf("child name = %q", info.RootSpan.Children[0].Name)
	}
}

func TestNormalizeSpanID(t *testing.T) {
	tests := []struct {
		name  string
		label string
		want  string
	}{
		{"empty", "", ""},
		// Hex span id "19364c238ec1f760" == base64 "GTZMI47B92A=" (Tempo form).
		{"hex-to-base64", "19364c238ec1f760", "GTZMI47B92A="},
		{"uppercase-hex", "19364C238EC1F760", "GTZMI47B92A="},
		{"already-base64", "GTZMI47B92A=", "GTZMI47B92A="},
		{"non-hex-short", "abc", "abc"},
		{"non-hex-16", "zzzzzzzzzzzzzzzz", "zzzzzzzzzzzzzzzz"},
	}
	for _, tt := range tests {
		got := normalizeSpanID(tt.label)
		if got != tt.want {
			t.Fatalf("%s: normalizeSpanID(%q) = %q, want %q", tt.name, tt.label, got, tt.want)
		}
	}
}

func TestQueryTraceLogsParsesSpanID(t *testing.T) {
	const traceID = "401ccb197124a8ff2028720fcb5eaa06"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("query") != fmt.Sprintf(`{trace_id=%q}`, traceID) {
			t.Errorf("unexpected query: %s", r.URL.Query().Get("query"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"data": {
				"result": [
					{
						"stream": {"trace_id": "` + traceID + `", "span_id": "19364c238ec1f760"},
						"values": [["1700000000000000000", "{\"body\":\"hello\"}"]]
					},
					{
						"stream": {"trace_id": "` + traceID + `"},
						"values": [["1700000000000000001", "unmatched line"]]
					},
					{
						"stream": {"trace_id": "` + traceID + `", "span_id": "stale-label"},
						"values": [["1700000000000000002", "structured line", {"span_id": "aa38207ca76b8091"}]]
					},
					{
						"stream": {"trace_id": "` + traceID + `"},
						"values": [["1700000000000000003", "{\"body\":\"line json\",\"spanid\":\"aa38207ca76b8091\"}"]]
					}
				]
			}
		}`))
	}))
	defer srv.Close()

	client := NewLogsClient(srv.URL)
	// A single-slice window: /logs scans slice by slice, and this fixture serves
	// the same records for every call, so the window covers exactly one slice.
	entries, err := client.QueryTraceLogs(traceID, time.Unix(0, 1700000000000000000), time.Unix(0, 1700000000000000004), 100)
	if err != nil {
		t.Fatalf("QueryTraceLogs: %v", err)
	}
	if len(entries) != 4 {
		t.Fatalf("expected 4 entries, got %d", len(entries))
	}
	if entries[0].SpanID != "GTZMI47B92A=" {
		t.Fatalf("entry[0] span_id = %q, want GTZMI47B92A=", entries[0].SpanID)
	}
	if entries[1].SpanID != "" {
		t.Fatalf("entry[1] span_id = %q, want empty", entries[1].SpanID)
	}
	if entries[2].SpanID != "qjggfKdrgJE=" {
		t.Fatalf("entry[2] span_id = %q, want structured metadata (normalised to qjggfKdrgJE=)", entries[2].SpanID)
	}
	if entries[3].SpanID != "qjggfKdrgJE=" {
		t.Fatalf("entry[3] span_id = %q, want line json spanid (normalised to qjggfKdrgJE=)", entries[3].SpanID)
	}
}

func TestLokiLogValueUnmarshal(t *testing.T) {
	tests := []struct {
		name string
		json string
		ts   string
		line string
		meta map[string]string
		bad  bool
	}{
		{"two elements", `["1","line"]`, "1", "line", nil, false},
		{"three elements", `["1","line",{"span_id":"abc"}]`, "1", "line", map[string]string{"span_id": "abc"}, false},
		{"one element", `["1"]`, "1", "", nil, false},
		{"empty array", `[]`, "", "", nil, false},
		{"not an array", `"nope"`, "", "", nil, true},
		{"bad third element", `["1","line",7]`, "", "", nil, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var v lokiLogValue
			err := v.UnmarshalJSON([]byte(tc.json))
			if tc.bad {
				if err == nil {
					t.Fatalf("expected error for %s", tc.json)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if v.Timestamp != tc.ts || v.Line != tc.line {
				t.Fatalf("got ts=%q line=%q, want ts=%q line=%q", v.Timestamp, v.Line, tc.ts, tc.line)
			}
			if len(v.Metadata) != len(tc.meta) {
				t.Fatalf("metadata = %v, want %v", v.Metadata, tc.meta)
			}
		})
	}
}

// TestSpanIDFromRecord pins the span-ID precedence on the real path: structured
// metadata, then the legacy stream label, then the record-level "spanid" of the
// decoded line, each normalised to Tempo's base64 form.
func TestSpanIDFromRecord(t *testing.T) {
	tests := []struct {
		name   string
		stream map[string]string
		entry  lokiLogValue
		want   string
	}{
		{
			name:   "metadata wins over the stream label",
			stream: map[string]string{"span_id": "stale"},
			entry:  lokiLogValue{Metadata: map[string]string{"span_id": "19364c238ec1f760"}},
			want:   "GTZMI47B92A=",
		},
		{
			name:   "empty metadata falls back to the stream label",
			stream: map[string]string{"span_id": "19364c238ec1f760"},
			entry:  lokiLogValue{Metadata: map[string]string{"span_id": ""}},
			want:   "GTZMI47B92A=",
		},
		{
			name:   "stream label wins over the line",
			stream: map[string]string{"span_id": "abc"},
			entry:  lokiLogValue{Line: `{"body":"x","spanid":"19364c238ec1f760"}`},
			want:   "abc",
		},
		{
			name:  "line spanid is the fallback",
			entry: lokiLogValue{Line: `{"body":"x","spanid":"19364c238ec1f760"}`},
			want:  "GTZMI47B92A=",
		},
		{
			name:  "non-json line carries no span id",
			entry: lokiLogValue{Line: "plain text line"},
			want:  "",
		},
		{
			name: "empty entry",
			want: "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := spanIDFromRecord(tc.stream, tc.entry, decodeLogLine(tc.entry.Line)); got != tc.want {
				t.Fatalf("spanIDFromRecord(%v, %+v) = %q, want %q", tc.stream, tc.entry, got, tc.want)
			}
		})
	}
}

// TestDecodeLogLineSpanID pins the single-pass line decode the repository uses
// to recover the record-level span id.
func TestDecodeLogLineSpanID(t *testing.T) {
	tests := []struct {
		name string
		line string
		want string
	}{
		{"json with spanid", `{"body":"x","spanid":"aa38207ca76b8091"}`, "aa38207ca76b8091"},
		{"json without spanid", `{"body":"x"}`, ""},
		{"not json", "plain line", ""},
		{"empty", "", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := decodeLogLine(tc.line).SpanID; got != tc.want {
				t.Fatalf("decodeLogLine(%q).SpanID = %q, want %q", tc.line, got, tc.want)
			}
		})
	}
}

func TestDeleteTraceLogs(t *testing.T) {
	const traceID = "401ccb197124a8ff2028720fcb5eaa06"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/loki/api/v1/delete" {
			t.Errorf("path = %s, want /loki/api/v1/delete", r.URL.Path)
		}
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		q := r.URL.Query()
		if q.Get("query") != fmt.Sprintf(`{trace_id=%q}`, traceID) {
			t.Errorf("query = %s", q.Get("query"))
		}
		if q.Get("start") != "0" {
			t.Errorf("start = %s, want 0", q.Get("start"))
		}
		endRaw := q.Get("end")
		if endRaw == "" {
			t.Error("end should be set to now in unix seconds")
		}
		endSec, err := strconv.ParseInt(endRaw, 10, 64)
		if err != nil {
			t.Errorf("end = %q, want integer unix seconds: %v", endRaw, err)
		} else if endSec < 1_000_000_000 || endSec > 10_000_000_000 {
			t.Errorf("end = %d, want seconds-scale timestamp (year 2001..2286)", endSec)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	client := NewLogsClient(srv.URL)
	if err := client.DeleteTraceLogs(context.Background(), traceID); err != nil {
		t.Fatalf("DeleteTraceLogs: %v", err)
	}
}

func TestDeleteTraceLogsNon2xx(t *testing.T) {
	const traceID = "401ccb197124a8ff2028720fcb5eaa06"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	client := NewLogsClient(srv.URL)
	err := client.DeleteTraceLogs(context.Background(), traceID)
	if err == nil {
		t.Fatal("expected error for 404")
	}
	if !strings.Contains(err.Error(), "404") {
		t.Fatalf("err = %v, want containing 404", err)
	}
}

func TestDeleteTraceLogsInvalidTraceID(t *testing.T) {
	client := NewLogsClient("http://loki:3100")
	if err := client.DeleteTraceLogs(context.Background(), "not-hex!"); err == nil {
		t.Fatal("expected error for invalid trace ID")
	}
}

func TestDeleteTraceLogsUnconfigured(t *testing.T) {
	client := NewLogsClient("")
	err := client.DeleteTraceLogs(context.Background(), "401ccb197124a8ff2028720fcb5eaa06")
	if err == nil || !strings.Contains(err.Error(), "loki URL not configured") {
		t.Fatalf("err = %v, want loki URL not configured", err)
	}
}

// TestMapToSpanNodeEndTimeStatus proves the end-timestamp guard and the
// UNSET-with-valid-end promotion: a span that ended (end > start) with an
// UNSET/absent status is "success"; a start-only record (end 0/absent) stays
// "running" with a zero duration; a zero end is never treated as an end.
func TestMapToSpanNodeEndTimeStatus(t *testing.T) {
	cases := []struct {
		name         string
		status       interface{}
		endNano      string
		wantStatus   string
		wantDuration int64
	}{
		{name: "unset with valid end is success", status: "STATUS_CODE_UNSET", endNano: "5000000000", wantStatus: "success", wantDuration: 4000000000},
		{name: "unset with zero end stays running", status: "STATUS_CODE_UNSET", endNano: "0", wantStatus: "running", wantDuration: 0},
		{name: "unset without end stays running", status: "STATUS_CODE_UNSET", endNano: "", wantStatus: "running", wantDuration: 0},
		{name: "error with valid end stays failed", status: "STATUS_CODE_ERROR", endNano: "5000000000", wantStatus: "failed", wantDuration: 4000000000},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := map[string]interface{}{
				"spanId":            "abc123",
				"startTimeUnixNano": "1000000000",
				"status":            map[string]interface{}{"code": tc.status},
			}
			if tc.endNano != "" {
				m["endTimeUnixNano"] = tc.endNano
			}
			node := spanNodeFixture(m)
			if node == nil {
				t.Fatal("nil node")
			}
			if node.Status != tc.wantStatus {
				t.Fatalf("status = %q, want %q", node.Status, tc.wantStatus)
			}
			if node.Duration != time.Duration(tc.wantDuration) {
				t.Fatalf("duration = %v, want %v", node.Duration, time.Duration(tc.wantDuration))
			}
		})
	}
}

// TestOrphanAdoptionNestedPipeline locks in nested-pipeline adoption: Tempo can
// return a child span before its parent (a nested Dagger session's spans land
// in a later batch). The child must nest under its parent in the tree, and the
// trace root must stay the outer span (changelog 1.0, entry 30; ADR-061 G5).
func TestOrphanAdoptionNestedPipeline(t *testing.T) {
	info := reconstructFixture("test-trace", map[string]interface{}{
		"batches": []interface{}{
			map[string]interface{}{
				"scopeSpans": []interface{}{
					map[string]interface{}{
						"spans": []interface{}{
							// Nested work arrives first, parent second.
							map[string]interface{}{
								"spanId": "nested-child", "parentSpanId": "nested-root",
								"traceId": "test-trace", "name": "nested-op",
								"startTimeUnixNano": "3000000",
							},
							map[string]interface{}{
								"spanId": "nested-root", "parentSpanId": "root",
								"traceId": "test-trace", "name": "nested-run",
								"startTimeUnixNano": "2000000",
							},
							map[string]interface{}{
								"spanId": "root", "traceId": "test-trace", "name": "outer",
								"startTimeUnixNano": "1000000", "endTimeUnixNano": "4000000",
								"status": map[string]interface{}{"code": float64(1)},
							},
						},
					},
				},
			},
		},
	})
	if info.RootSpan == nil || info.RootSpan.Name != "outer" {
		t.Fatalf("root = %+v, want outer", info.RootSpan)
	}
	if len(info.RootSpan.Children) != 1 || info.RootSpan.Children[0].Name != "nested-run" {
		t.Fatalf("nested run must be a child of the root: %+v", info.RootSpan.Children)
	}
	grand := info.RootSpan.Children[0]
	if len(grand.Children) != 1 || grand.Children[0].Name != "nested-op" {
		t.Fatalf("nested op must be a child of the nested run: %+v", grand.Children)
	}
}

// TestAttachDeferredReparentsLateParent proves the deferred pass attaches a
// span whose parent was indexed after the first linking pass.
func TestAttachDeferredReparentsLateParent(t *testing.T) {
	parent := &domain.SpanNode{SpanID: "parent", Name: "parent"}
	child := &domain.SpanNode{SpanID: "child", ParentSpanID: "parent", Name: "child"}
	orphan := &domain.SpanNode{SpanID: "orphan", ParentSpanID: "missing", Name: "orphan"}
	self := &domain.SpanNode{SpanID: "self", ParentSpanID: "self", Name: "self"}

	byID := map[string]*domain.SpanNode{"parent": parent, "child": child, "orphan": orphan, "self": self}
	still := attachDeferred(byID, []*domain.SpanNode{child, orphan, self})

	if len(parent.Children) != 1 || parent.Children[0] != child {
		t.Fatalf("child was not re-parented: %+v", parent.Children)
	}
	if len(still) != 2 || still[0] != orphan || still[1] != self {
		t.Fatalf("still parentless = %+v, want [orphan self]", still)
	}
	if len(self.Children) != 0 {
		t.Fatal("self-referencing span must not become its own child")
	}
}

// TestCachedAttributeIngest proves the OTLP bool attribute Dagger uses for
// cache hits (dagger.io/dag.cached) survives reconstruction as "true" — the
// evidence the shared-cache proofs (entries 1, 9, 38) assert against.
func TestCachedAttributeIngest(t *testing.T) {
	info := reconstructFixture("test-trace", map[string]interface{}{
		"batches": []interface{}{
			map[string]interface{}{
				"scopeSpans": []interface{}{
					map[string]interface{}{
						"spans": []interface{}{
							map[string]interface{}{
								"spanId": "root", "traceId": "test-trace", "name": "root",
								"startTimeUnixNano": "1000000",
								"attributes": []interface{}{
									map[string]interface{}{
										"key":   "dagger.io/dag.cached",
										"value": map[string]interface{}{"boolValue": true},
									},
								},
							},
						},
					},
				},
			},
		},
	})
	if info.RootSpan == nil {
		t.Fatal("nil root")
	}
	if got := info.RootSpan.Attributes["dagger.io/dag.cached"]; got != "true" {
		t.Fatalf("dagger.io/dag.cached = %q, want true", got)
	}
}
