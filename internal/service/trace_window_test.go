package service

import (
	"testing"
	"time"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// traceWindowTree builds a trace whose root span starts at start and lasts
// rootDur, with one child ending at start+childEnd (childEnd 0 = start-only).
func traceWindowTree(status string, start time.Time, traceDur, childEnd time.Duration) *domain.TraceInfo {
	root := &domain.SpanNode{
		SpanID:     "root",
		Name:       "root",
		Status:     status,
		StartTime:  start,
		Duration:   traceDur,
		DurationMS: traceDur.Milliseconds(),
		Children:   []*domain.SpanNode{},
	}
	if childEnd > 0 {
		root.Children = append(root.Children, &domain.SpanNode{
			SpanID:     "child",
			Name:       "child",
			Status:     status,
			StartTime:  start.Add(time.Second),
			Duration:   childEnd,
			DurationMS: childEnd.Milliseconds(),
			Children:   []*domain.SpanNode{},
		})
	}
	return &domain.TraceInfo{
		TraceID:    "trace-1",
		RootSpan:   root,
		Status:     status,
		StartTime:  start,
		Duration:   traceDur,
		DurationMS: traceDur.Milliseconds(),
	}
}

// TestTraceLogWindow pins the trace-scoped window: the default log window is a
// function of the TRACE, never of the current wall clock.
func TestTraceLogWindow(t *testing.T) {
	t0 := time.Date(2026, 12, 11, 14, 44, 41, 0, time.UTC)
	now := t0.Add(30 * 24 * time.Hour) // "opened days later"

	tests := []struct {
		name      string
		trace     *domain.TraceInfo
		meta      *domain.TraceMeta
		wantStart time.Time
		wantEnd   time.Time
		wantOK    bool
	}{
		{
			name:      "terminal trace, meta duration larger",
			trace:     traceWindowTree("success", t0, 28*time.Minute, 0),
			meta:      &domain.TraceMeta{Status: "success", DurationMS: 1728094},
			wantStart: t0,
			wantEnd:   t0.Add(1728094 * time.Millisecond),
			wantOK:    true,
		},
		{
			name:      "terminal trace without meta uses the Tempo duration",
			trace:     traceWindowTree("success", t0, 28*time.Minute, 0),
			wantStart: t0,
			wantEnd:   t0.Add(28 * time.Minute),
			wantOK:    true,
		},
		{
			name:      "terminal trace, no duration, spans carry ends",
			trace:     traceWindowTree("success", t0, 0, 3*time.Minute),
			wantStart: t0,
			wantEnd:   t0.Add(time.Second + 3*time.Minute),
			wantOK:    true,
		},
		{
			name:      "terminal trace, no duration, no span ends uses the bounded default",
			trace:     traceWindowTree("success", t0, 0, 0),
			wantStart: t0,
			wantEnd:   t0.Add(logWindowDefaultSpan),
			wantOK:    true,
		},
		{
			name:      "running trace ends at now",
			trace:     traceWindowTree("running", t0, 0, 0),
			wantStart: t0,
			wantEnd:   now,
			wantOK:    true,
		},
		{
			name:      "trace start zero, meta.StartedAt set",
			trace:     &domain.TraceInfo{Status: "success", Duration: 5 * time.Second, DurationMS: 5000},
			meta:      &domain.TraceMeta{Status: "success", StartedAt: t0, DurationMS: 5000},
			wantStart: t0,
			wantEnd:   t0.Add(5 * time.Second),
			wantOK:    true,
		},
		{
			name:   "no start anywhere falls back",
			trace:  &domain.TraceInfo{Status: "success"},
			meta:   &domain.TraceMeta{Status: "success"},
			wantOK: false,
		},
		{
			name:      "meta terminal while the Tempo status is still running",
			trace:     traceWindowTree("running", t0, 0, 10*time.Second),
			meta:      &domain.TraceMeta{Status: "failed", DurationMS: 20000},
			wantStart: t0,
			wantEnd:   t0.Add(20 * time.Second),
			wantOK:    true,
		},
		{
			name:      "nil trace, meta only",
			meta:      &domain.TraceMeta{Status: "success", StartedAt: t0, DurationMS: 5000},
			wantStart: t0,
			wantEnd:   t0.Add(5 * time.Second),
			wantOK:    true,
		},
		{
			name:   "nil trace and nil meta",
			wantOK: false,
		},
		{
			name:      "meta duration smaller than the Tempo duration",
			trace:     traceWindowTree("success", t0, 10*time.Second, 0),
			meta:      &domain.TraceMeta{Status: "success", DurationMS: 4000},
			wantStart: t0,
			wantEnd:   t0.Add(10 * time.Second),
			wantOK:    true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			start, end, ok := TraceLogWindow(tc.trace, tc.meta, now)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if !ok {
				return
			}
			if !start.Equal(tc.wantStart) {
				t.Fatalf("start = %s, want %s", start, tc.wantStart)
			}
			if !end.Equal(tc.wantEnd) {
				t.Fatalf("end = %s, want %s", end, tc.wantEnd)
			}
		})
	}
}
