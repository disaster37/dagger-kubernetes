package service

import (
	"reflect"
	"testing"
	"time"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// spanSnapshot is the part of a span this transform may change.
type spanSnapshot struct {
	Status     string
	DurationMS int64
}

// snapshotSpanTree flattens a tree to spanID -> spanSnapshot.
func snapshotSpanTree(root *domain.SpanNode) map[string]spanSnapshot {
	out := make(map[string]spanSnapshot)
	var walk func(n *domain.SpanNode)
	walk = func(n *domain.SpanNode) {
		if n == nil {
			return
		}
		out[n.SpanID] = spanSnapshot{Status: n.Status, DurationMS: n.DurationMS}
		for _, c := range n.Children {
			walk(c)
		}
	}
	walk(root)
	return out
}

func TestFinalizeSpanStatuses(t *testing.T) {
	t0 := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)

	cases := []struct {
		name         string
		trace        *domain.TraceInfo
		wantStatus   string
		wantDuration int64
		want         map[string]spanSnapshot
	}{
		{
			name: "running trace left untouched",
			trace: &domain.TraceInfo{
				TraceID: "t", Status: "running", StartTime: t0,
				Duration: 5 * time.Second, DurationMS: 5000,
				RootSpan: &domain.SpanNode{
					SpanID: "root", Status: "running", StartTime: t0,
					Children: []*domain.SpanNode{
						{SpanID: "connect", Status: "running", StartTime: t0.Add(10 * time.Millisecond)},
					},
				},
			},
			wantStatus:   "running",
			wantDuration: 5000,
			want: map[string]spanSnapshot{
				"root":    {Status: "running", DurationMS: 0},
				"connect": {Status: "running", DurationMS: 0},
			},
		},
		{
			name: "failed trace closes in-flight descendants",
			trace: &domain.TraceInfo{
				TraceID: "t", Status: "failed", StartTime: t0,
				Duration: 5 * time.Second, DurationMS: 5000,
				RootSpan: &domain.SpanNode{
					SpanID: "root", Status: "failed", StartTime: t0,
					Duration: 5 * time.Second, DurationMS: 5000,
					Children: []*domain.SpanNode{
						{
							SpanID: "connect", Status: "running",
							StartTime: t0.Add(100 * time.Millisecond),
							Children: []*domain.SpanNode{
								{SpanID: "starting-engine", Status: "running", StartTime: t0.Add(150 * time.Millisecond)},
							},
						},
					},
				},
			},
			wantStatus:   "failed",
			wantDuration: 5000,
			want: map[string]spanSnapshot{
				"root":            {Status: "failed", DurationMS: 5000},
				"connect":         {Status: "failed", DurationMS: 4900},
				"starting-engine": {Status: "failed", DurationMS: 4850},
			},
		},
		{
			name: "success trace closes start-only descendants",
			trace: &domain.TraceInfo{
				TraceID: "t", Status: "success", StartTime: t0,
				Duration: 5 * time.Second, DurationMS: 5000,
				RootSpan: &domain.SpanNode{
					SpanID: "root", Status: "success", StartTime: t0,
					Duration: 5 * time.Second, DurationMS: 5000,
					Children: []*domain.SpanNode{
						{SpanID: "starting-engine", Status: "running", StartTime: t0.Add(200 * time.Millisecond)},
					},
				},
			},
			wantStatus:   "success",
			wantDuration: 5000,
			want: map[string]spanSnapshot{
				"root":            {Status: "success", DurationMS: 5000},
				"starting-engine": {Status: "success", DurationMS: 4800},
			},
		},
		{
			name: "empty span status is closed",
			trace: &domain.TraceInfo{
				TraceID: "t", Status: "failed", StartTime: t0,
				Duration: 2 * time.Second, DurationMS: 2000,
				RootSpan: &domain.SpanNode{
					SpanID: "root", Status: "failed", StartTime: t0,
					Duration: 2 * time.Second, DurationMS: 2000,
					Children: []*domain.SpanNode{
						{SpanID: "blank", Status: "", StartTime: t0.Add(time.Second)},
					},
				},
			},
			wantStatus:   "failed",
			wantDuration: 2000,
			want: map[string]spanSnapshot{
				"root":  {Status: "failed", DurationMS: 2000},
				"blank": {Status: "failed", DurationMS: 1000},
			},
		},
		{
			name: "span started after the trace end keeps a zero duration",
			trace: &domain.TraceInfo{
				TraceID: "t", Status: "failed", StartTime: t0,
				Duration: 5 * time.Second, DurationMS: 5000,
				RootSpan: &domain.SpanNode{
					SpanID: "root", Status: "failed", StartTime: t0,
					Duration: 5 * time.Second, DurationMS: 5000,
					Children: []*domain.SpanNode{
						{SpanID: "late", Status: "running", StartTime: t0.Add(10 * time.Second)},
					},
				},
			},
			wantStatus:   "failed",
			wantDuration: 5000,
			want: map[string]spanSnapshot{
				"root": {Status: "failed", DurationMS: 5000},
				"late": {Status: "failed", DurationMS: 0},
			},
		},
		{
			name: "already terminal descendants untouched",
			trace: &domain.TraceInfo{
				TraceID: "t", Status: "failed", StartTime: t0,
				Duration: 5 * time.Second, DurationMS: 5000,
				RootSpan: &domain.SpanNode{
					SpanID: "root", Status: "failed", StartTime: t0,
					Duration: 5 * time.Second, DurationMS: 5000,
					Children: []*domain.SpanNode{
						{SpanID: "done", Status: "success", StartTime: t0.Add(time.Second)},
						{SpanID: "still", Status: "running", StartTime: t0.Add(time.Second)},
					},
				},
			},
			wantStatus:   "failed",
			wantDuration: 5000,
			want: map[string]spanSnapshot{
				"root":  {Status: "failed", DurationMS: 5000},
				"done":  {Status: "success", DurationMS: 0},
				"still": {Status: "failed", DurationMS: 4000},
			},
		},
		{
			name: "terminal root promotes the trace status",
			trace: &domain.TraceInfo{
				TraceID: "t", Status: "running", StartTime: t0,
				Duration: time.Second, DurationMS: 1000,
				RootSpan: &domain.SpanNode{
					SpanID: "root", Status: "failed", StartTime: t0,
					Duration: time.Second, DurationMS: 1000,
					Children: []*domain.SpanNode{
						{SpanID: "connect", Status: "running", StartTime: t0},
					},
				},
			},
			wantStatus:   "failed",
			wantDuration: 1000,
			want: map[string]spanSnapshot{
				"root":    {Status: "failed", DurationMS: 1000},
				"connect": {Status: "failed", DurationMS: 1000},
			},
		},
		{
			name: "non-terminal trace status leaves the tree untouched",
			trace: &domain.TraceInfo{
				TraceID: "t", Status: "canceled", StartTime: t0,
				Duration: 5 * time.Second, DurationMS: 5000,
				RootSpan: &domain.SpanNode{
					SpanID: "root", Status: "running", StartTime: t0,
					Children: []*domain.SpanNode{
						{SpanID: "connect", Status: "running", StartTime: t0},
					},
				},
			},
			wantStatus:   "canceled",
			wantDuration: 5000,
			want: map[string]spanSnapshot{
				"root":    {Status: "running", DurationMS: 0},
				"connect": {Status: "running", DurationMS: 0},
			},
		},
		{
			name: "terminal root without a recorded duration gets the trace window",
			trace: &domain.TraceInfo{
				TraceID: "t", Status: "failed", StartTime: t0,
				Duration: 5 * time.Second, DurationMS: 5000,
				RootSpan: &domain.SpanNode{
					SpanID: "root", Status: "failed", StartTime: t0,
					Children: []*domain.SpanNode{
						{SpanID: "step", Status: "failed", StartTime: t0.Add(time.Second), DurationMS: 2000},
					},
				},
			},
			wantStatus:   "failed",
			wantDuration: 5000,
			want: map[string]spanSnapshot{
				"root": {Status: "failed", DurationMS: 5000},
				"step": {Status: "failed", DurationMS: 2000},
			},
		},
		{
			name: "span without a start time spans the whole trace",
			trace: &domain.TraceInfo{
				TraceID: "t", Status: "success", DurationMS: 1847,
				RootSpan: &domain.SpanNode{
					SpanID: "root", Status: "running",
					Children: []*domain.SpanNode{
						{SpanID: "connect", Status: "running"},
					},
				},
			},
			wantStatus:   "success",
			wantDuration: 1847,
			want: map[string]spanSnapshot{
				"root":    {Status: "success", DurationMS: 1847},
				"connect": {Status: "success", DurationMS: 1847},
			},
		},
		{
			name: "running root in a terminal trace is closed and backfilled",
			trace: &domain.TraceInfo{
				TraceID: "t", Status: "failed", StartTime: t0,
				Duration: 4 * time.Second, DurationMS: 4000,
				RootSpan: &domain.SpanNode{
					SpanID: "root", Status: "running", StartTime: t0,
					Children: []*domain.SpanNode{
						{SpanID: "connect", Status: "running", StartTime: t0.Add(time.Second)},
					},
				},
			},
			wantStatus:   "failed",
			wantDuration: 4000,
			want: map[string]spanSnapshot{
				"root":    {Status: "failed", DurationMS: 4000},
				"connect": {Status: "failed", DurationMS: 3000},
			},
		},
		{
			name: "no derivable trace end closes statuses only",
			trace: &domain.TraceInfo{
				TraceID: "t", Status: "failed",
				RootSpan: &domain.SpanNode{
					SpanID: "root", Status: "running",
					Children: []*domain.SpanNode{
						{SpanID: "connect", Status: "running", StartTime: t0},
					},
				},
			},
			wantStatus:   "failed",
			wantDuration: 0,
			want: map[string]spanSnapshot{
				"root":    {Status: "failed", DurationMS: 0},
				"connect": {Status: "failed", DurationMS: 0},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			FinalizeSpanStatuses(tc.trace)
			if tc.trace.Status != tc.wantStatus {
				t.Fatalf("trace status = %q, want %q", tc.trace.Status, tc.wantStatus)
			}
			if tc.trace.DurationMS != tc.wantDuration {
				t.Fatalf("trace duration_ms = %d, want %d", tc.trace.DurationMS, tc.wantDuration)
			}
			if got := snapshotSpanTree(tc.trace.RootSpan); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("tree = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestFinalizeSpanStatusesNil(t *testing.T) {
	FinalizeSpanStatuses(nil)
	trace := &domain.TraceInfo{TraceID: "t", Status: "failed"}
	FinalizeSpanStatuses(trace)
	if trace.Status != "failed" {
		t.Fatalf("trace status = %q, want failed", trace.Status)
	}
}

func TestFinalizeSpanStatusesIdempotent(t *testing.T) {
	t0 := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	trace := &domain.TraceInfo{
		TraceID: "t", Status: "failed", StartTime: t0,
		Duration: 2 * time.Second, DurationMS: 2000,
		RootSpan: &domain.SpanNode{
			SpanID: "root", Status: "failed", StartTime: t0,
			Duration: 2 * time.Second, DurationMS: 2000,
			Children: []*domain.SpanNode{
				{SpanID: "connect", Status: "running", StartTime: t0.Add(time.Second)},
			},
		},
	}
	FinalizeSpanStatuses(trace)
	first := snapshotSpanTree(trace.RootSpan)
	FinalizeSpanStatuses(trace)
	second := snapshotSpanTree(trace.RootSpan)
	if !reflect.DeepEqual(first, second) {
		t.Fatalf("not idempotent: first %+v, second %+v", first, second)
	}
	if got := first["connect"]; got.Status != "failed" || got.DurationMS != 1000 {
		t.Fatalf("connect = %+v, want failed/1000", got)
	}
}

// TestFinalizeSpanStatusesCyclicTree proves the walk terminates on a malformed
// span tree. Two spans that each name the other as their parent are linked into
// a cycle by the reconstruction (it only guards a self-referencing parent), so
// without the visited-node dedupe the recursion would never end (CWE-674).
func TestFinalizeSpanStatusesCyclicTree(t *testing.T) {
	t0 := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	root := &domain.SpanNode{
		SpanID: "root", Status: "failed", StartTime: t0,
		Duration: 2 * time.Second, DurationMS: 2000,
	}
	first := &domain.SpanNode{SpanID: "a", Status: "running", StartTime: t0.Add(time.Second)}
	second := &domain.SpanNode{SpanID: "b", Status: "running", StartTime: t0.Add(time.Second)}
	root.Children = []*domain.SpanNode{first}
	first.Children = []*domain.SpanNode{second}
	second.Children = []*domain.SpanNode{first} // cycle: b -> a -> b ...

	trace := &domain.TraceInfo{
		TraceID: "t", Status: "failed", StartTime: t0,
		Duration: 2 * time.Second, DurationMS: 2000, RootSpan: root,
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		FinalizeSpanStatuses(trace)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("FinalizeSpanStatuses did not terminate on a cyclic span tree")
	}

	for _, n := range []*domain.SpanNode{first, second} {
		if n.Status != "failed" {
			t.Fatalf("span %q status = %q, want failed", n.SpanID, n.Status)
		}
		if n.DurationMS != 1000 {
			t.Fatalf("span %q duration_ms = %d, want 1000", n.SpanID, n.DurationMS)
		}
	}
}

// TestFinalizeSpanStatusesSelfReferencingSpan proves the walk terminates when a
// node is its own ancestor: a malformed span with an empty id can be linked to
// itself by the reconstruction (its parent loop does not guard a self
// reference). An id-keyed dedupe would skip such a node and recurse forever
// (CWE-674); the visited-node dedupe closes it once.
func TestFinalizeSpanStatusesSelfReferencingSpan(t *testing.T) {
	t0 := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	self := &domain.SpanNode{SpanID: "", Status: "running", StartTime: t0}
	self.Children = []*domain.SpanNode{self} // self-cycle

	root := &domain.SpanNode{
		SpanID: "root", Status: "failed", StartTime: t0,
		Duration: 2 * time.Second, DurationMS: 2000,
		Children: []*domain.SpanNode{self},
	}
	trace := &domain.TraceInfo{
		TraceID: "t", Status: "failed", StartTime: t0,
		Duration: 2 * time.Second, DurationMS: 2000, RootSpan: root,
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		FinalizeSpanStatuses(trace)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("FinalizeSpanStatuses did not terminate on a self-referencing span")
	}

	if self.Status != "failed" {
		t.Fatalf("self span status = %q, want failed", self.Status)
	}
	if self.DurationMS != 2000 {
		t.Fatalf("self span duration_ms = %d, want 2000", self.DurationMS)
	}
}

// TestFinalizeSpanStatusesSetsNanos proves a closed span's duration is written to
// both fields the API exposes (duration_ns and duration_ms), so no consumer sees
// one filled in and the other zero.
func TestFinalizeSpanStatusesSetsNanos(t *testing.T) {
	t0 := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	child := &domain.SpanNode{SpanID: "connect", Status: "running", StartTime: t0.Add(1500 * time.Millisecond)}
	trace := &domain.TraceInfo{
		TraceID: "t", Status: "success", StartTime: t0,
		Duration: 2 * time.Second, DurationMS: 2000,
		RootSpan: &domain.SpanNode{
			SpanID: "root", Status: "success", StartTime: t0,
			Duration: 2 * time.Second, DurationMS: 2000,
			Children: []*domain.SpanNode{child},
		},
	}
	FinalizeSpanStatuses(trace)
	if child.Duration != 500*time.Millisecond || child.DurationMS != 500 {
		t.Fatalf("connect = %v/%d, want 500ms/500", child.Duration, child.DurationMS)
	}
}
