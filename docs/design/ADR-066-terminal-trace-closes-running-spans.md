# ADR-066: A terminal trace status closes still-running spans

- **Status:** accepted
- **Date:** 2026-12-09
- **Deciders:** dagger-kubernetes maintainers

## Context

The Dagger CLI exports most spans twice: a start record (no `endTimeUnixNano`, no
`status.code`) and a finish record. Some spans never receive a finish record — the
engine handshake spans in every run, and, on a failed or aborted run, every step
that was in flight when the CLI died plus their ancestors. Tempo therefore holds
start-only spans, which the reconstruction maps to `status="running"`,
`duration=0`.

`internal/handler/traces.go` closed only the root span: the pipeline badge flipped
to `success`/`failed` (from the root span or `trace_meta`) while individual steps
kept a `running` dot and a live duration counter that ticked forever, because the
UI's `liveSpanDuration` animates any span whose status is `running`.

## Decision

**1. The trace detail endpoint never reports a `running` span for a terminal
trace.** `service.FinalizeSpanStatuses(trace)` runs in `handleTracesDetail` after
the `trace_meta` merge and before the view-model derivations. When the trace
status (or the root span's) is `success`/`failed`, it walks the whole tree and
closes every still-`running` (or empty-status) span with the trace status, in the
same vocabulary `StepEventBuilder.Finalize` uses to close still-running CI nodes
when a pipeline ends. A running trace is left untouched, and a terminal span's
status is never rewritten, so the transform is idempotent.

**2. Durations are backfilled from the trace window.** A closed span takes
`trace start + trace duration − span start`, which is the closest bound once the
finish record is gone; a span with no start time is treated as spanning the whole
trace, and a span that started after the trace's recorded end keeps a zero
duration. Nothing is ever negative. The root span is the one already-terminal
span that still gets its duration filled in when it recorded none: an aborted CLI
can export the root's finish record with an error status and no usable end time,
and the pipeline header must not then read `0ms` for a finished run (this is the
rule the deleted `promoteRootSpanStatus` applied).

**3. The rule lives in `internal/service`, next to `DeriveExec`/`DeriveTests`.**
It is a read-time view-model transform over `domain` types, it reuses
`isTerminalStatus`, and it must be unit-testable without the HTTP harness. The
repository stays a faithful Tempo decoder (same reasoning as ADR-047's
"ingest is a faithful decoder").

**4. The frontend is defensive.** `liveSpanDuration(node, now, traceStatus)` and
`displayStatus(node, traceStatus)` treat a `running` span in a terminal trace as
finished, so a stale payload can never animate a duration or show a `running`
badge. `traceStatus` is optional so the live behaviour is unchanged for an
in-flight trace.

## Alternatives considered

- **Normalise in the repository's reconstructor.** Rejected: the repository is a
  decoder, the trace status only becomes authoritative after the `trace_meta`
  merge, and the CI wrapper consumes the same endpoint (it would silently change
  the CI event stream's inputs).
- **Synthesise finish records at OTLP ingest.** Rejected: would rewrite telemetry
  the CLI never sent and cannot know across replicas.
- **Frontend-only fix.** Rejected: the API would keep lying to every other
  consumer (CI wrapper, checks, GraphQL integration).
- **Pass a `live` flag per span into the tree.** Rejected: the trace status is a
  trace-level fact; a per-node flag would have to be maintained in every
  transform.

## Consequences

- A finished pipeline renders every step with a terminal status and a frozen
  duration; a live pipeline keeps ticking step by step exactly as before.
- The CI wrapper reads the same endpoint, so a snapshot poll after the pipeline
  ended now closes in-flight nodes itself; `StepEventBuilder.Finalize` remains the
  backstop and stays idempotent.
- Spans whose finish record arrives late are unaffected: they already carry a
  terminal status and are never rewritten.
- No config key, API field, or endpoint changes; the JSON shape is unchanged.
- `handleTracesDetail` now prefers `trace_meta.DurationMS` over the
  Tempo-derived duration for a terminal trace (Tempo's trace-by-ID response can
  lack the root finish record) and backfills the root span's duration **before**
  `FinalizeSpanStatuses`, so the finalizer's trace window is the corrected one
  (ADR-067).

## Cross-references

- ADR-019 — a disconnect/staleness failure is exactly the case whose spans have no
  finish record.
- ADR-024 — the CI step builder's `Finalize` precedent this mirrors.
- ADR-037 / ADR-038 — where the pipeline view's live durations are rendered.
