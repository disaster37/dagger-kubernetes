package service

import (
	"time"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// logWindowDefaultSpan bounds the log-query window of a finished trace that
// recorded no duration and whose tree carries no ended span: the window is
// [start, start+logWindowDefaultSpan]. One hour is twice the longest pipeline
// observed on the reference deployment (28.8 min), so a real run keeps all of
// its logs, while the window stays bounded (at most 12 Loki slices) and never
// grows as wall-clock time passes.
const logWindowDefaultSpan = time.Hour

// TraceLogWindow resolves the default log-query window for a trace: the trace's
// OWN window instead of a wall-clock lookback. The window is a function of the
// trace, never of the current time, so a pipeline opened days later shows the
// same logs as one opened right after the run — history depth is bounded by the
// log backend's retention, not by the query window.
//
// start is the trace start (Tempo reconstruction first, trace_meta.StartedAt as
// fallback); ok=false when no start is known at all (the caller then falls back
// to the legacy last-24h window). For a terminal trace (trace or trace_meta
// status success|failed) the end is, in precedence order: start + the
// authoritative duration (trace_meta.DurationMS wins over the Tempo-derived
// duration when larger — ADR-066/067); else the latest span end observed in the
// tree; else start + logWindowDefaultSpan. A still-running trace — or one whose
// status is unknown — ends at now. A nil trace and/or nil meta are accepted;
// each side falls back independently.
func TraceLogWindow(trace *domain.TraceInfo, meta *domain.TraceMeta, now time.Time) (start, end time.Time, ok bool) {
	start = traceWindowStart(trace, meta)
	if start.IsZero() {
		return time.Time{}, time.Time{}, false
	}
	if !traceWindowTerminal(trace, meta) {
		return start, now, true
	}
	if dur := traceWindowDurationMS(trace, meta); dur > 0 {
		return start, start.Add(time.Duration(dur) * time.Millisecond), true
	}
	if observed := traceWindowObservedEnd(trace); observed.After(start) {
		return start, observed, true
	}
	return start, start.Add(logWindowDefaultSpan), true
}

// traceWindowStart is the trace start Tempo reconstructed, falling back to the
// ingest-time trace_meta.StartedAt; the zero time when neither is known.
func traceWindowStart(trace *domain.TraceInfo, meta *domain.TraceMeta) time.Time {
	if trace != nil && !trace.StartTime.IsZero() {
		return trace.StartTime
	}
	if meta != nil && !meta.StartedAt.IsZero() {
		return meta.StartedAt
	}
	return time.Time{}
}

// traceWindowTerminal reports whether the trace finished: either the Tempo
// reconstruction or the persisted trace_meta row can report a final status.
func traceWindowTerminal(trace *domain.TraceInfo, meta *domain.TraceMeta) bool {
	if trace != nil && isTerminalStatus(trace.Status) {
		return true
	}
	return meta != nil && isTerminalStatus(meta.Status)
}

// traceWindowDurationMS is the authoritative duration of a finished trace:
// trace_meta.DurationMS wins when it is larger than the Tempo-derived duration
// (ADR-066/067). 0 when neither recorded a duration.
func traceWindowDurationMS(trace *domain.TraceInfo, meta *domain.TraceMeta) int64 {
	var dur int64
	if trace != nil {
		dur = traceTotalDuration(trace).Milliseconds()
	}
	if meta != nil && meta.DurationMS > dur {
		dur = meta.DurationMS
	}
	return dur
}

// traceWindowObservedEnd is the latest span end in the trace tree (start +
// duration over every span), the closest trace-stable bound when no duration was
// recorded. A start-only span contributed no end, so it widens nothing. The zero
// time when the tree carries no ended span.
func traceWindowObservedEnd(trace *domain.TraceInfo) time.Time {
	if trace == nil {
		return time.Time{}
	}
	var end time.Time
	seen := make(map[*domain.SpanNode]bool)
	var walk func(n *domain.SpanNode)
	walk = func(n *domain.SpanNode) {
		if n == nil || seen[n] {
			return
		}
		seen[n] = true
		if d := spanDuration(n); d > 0 && !n.StartTime.IsZero() {
			if e := n.StartTime.Add(d); e.After(end) {
				end = e
			}
		}
		for _, child := range n.Children {
			walk(child)
		}
	}
	walk(trace.RootSpan)
	return end
}
