package service

import (
	"time"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// FinalizeSpanStatuses closes the view model of a finished trace: when
// trace.Status is terminal ("success"|"failed"), no span in the returned tree
// may still report "running".
//
// A trace is finished once its status, or its root span's, is terminal — the
// same condition under which StepEventBuilder.Finalize closes the CI event
// stream. The Dagger CLI stops exporting finish records at that point, so every
// span that was in flight keeps a start-only record and would otherwise be read
// as a running step with a frozen zero duration forever.
//
// A still-running span is closed with the trace status and its duration is
// backfilled from the trace's own window (trace start + trace duration), the
// closest bound available once the finish record is gone. A span with no start
// time is treated as spanning the whole trace; a span that started after the
// trace's recorded end keeps a zero duration. An in-flight trace is left
// untouched and a terminal span's status is never rewritten, so the transform is
// idempotent. The root span is the one closed span whose duration is still
// filled in when it recorded none: a failed/aborted CLI can export the root's
// finish record with an error status but no usable end time, and the pipeline
// header must not then read 0ms for a finished run. Any other closed span keeps
// whatever duration it recorded. It mutates trace in place.
func FinalizeSpanStatuses(trace *domain.TraceInfo) {
	if trace == nil {
		return
	}
	// A finished root span is authoritative for the trace status: the pipeline
	// must never read as in flight once its root span closed.
	if trace.RootSpan != nil && isTerminalStatus(trace.RootSpan.Status) && !isTerminalStatus(trace.Status) {
		trace.Status = trace.RootSpan.Status
	}
	if !isTerminalStatus(trace.Status) {
		return
	}
	total := traceTotalDuration(trace)
	end, endOK := traceEndTime(trace, total)
	f := &spanFinalizer{
		status: trace.Status,
		end:    end,
		endOK:  endOK,
		total:  total,
		seen:   make(map[*domain.SpanNode]bool),
	}
	f.walk(trace.RootSpan)
	// A closed root span that recorded no duration still gets the trace window
	// as its duration (see the rule above), so the pipeline header never reads
	// 0ms for a finished run. backfill is a no-op for any span that already
	// carries a duration, so the call is idempotent.
	f.backfill(trace.RootSpan)
}

// spanFinalizer closes the still-running spans of one finished trace.
type spanFinalizer struct {
	status string
	end    time.Time
	endOK  bool
	total  time.Duration
	seen   map[*domain.SpanNode]bool
}

// walk closes n and its descendants. Each node is visited exactly once, so a
// malformed cyclic tree — a parent cycle, or a span with an empty id the
// reconstruction linked to itself — cannot recurse forever.
func (f *spanFinalizer) walk(n *domain.SpanNode) {
	if n == nil {
		return
	}
	if f.seen[n] {
		return
	}
	f.seen[n] = true
	if n.Status == "running" || n.Status == "" {
		n.Status = f.status
		f.backfill(n)
	}
	for _, child := range n.Children {
		f.walk(child)
	}
}

// backfill gives a closed span the wall-clock duration it would have carried had
// its finish record been exported. It never rewrites a span that already has a
// duration.
func (f *spanFinalizer) backfill(n *domain.SpanNode) {
	if n == nil || spanDuration(n) > 0 {
		return
	}
	var d time.Duration
	switch {
	case n.StartTime.IsZero():
		// No start time: the span is only known to belong to the trace, so it
		// spans the whole trace.
		d = f.total
	case f.endOK && !n.StartTime.After(f.end):
		d = f.end.Sub(n.StartTime)
	default:
		// The span started after the trace's recorded end (clock skew or a
		// late-indexed span): no duration is derivable.
		d = 0
	}
	n.Duration = d
	n.DurationMS = d.Milliseconds()
}

// spanDuration returns a span's duration, preferring the nanosecond field and
// falling back to the millisecond field (the reconstruction may fill either).
func spanDuration(n *domain.SpanNode) time.Duration {
	if n.Duration > 0 {
		return n.Duration
	}
	return time.Duration(n.DurationMS) * time.Millisecond
}

// traceTotalDuration returns the trace duration, preferring the nanosecond field
// and falling back to the millisecond field (the JSON and trace_meta paths only
// guarantee duration_ms).
func traceTotalDuration(trace *domain.TraceInfo) time.Duration {
	if trace.Duration > 0 {
		return trace.Duration
	}
	return time.Duration(trace.DurationMS) * time.Millisecond
}

// traceEndTime derives the wall-clock end of a finished trace from its start and
// total duration (or its root span's end, whichever is later). A trace with no
// usable start reports ok=false, and no span duration is backfilled.
func traceEndTime(trace *domain.TraceInfo, total time.Duration) (time.Time, bool) {
	var end time.Time
	if total > 0 && !trace.StartTime.IsZero() {
		end = trace.StartTime.Add(total)
	}
	if root := trace.RootSpan; root != nil && !root.StartTime.IsZero() {
		if d := spanDuration(root); d > 0 {
			if rootEnd := root.StartTime.Add(d); rootEnd.After(end) {
				end = rootEnd
			}
		}
	}
	return end, !end.IsZero()
}
