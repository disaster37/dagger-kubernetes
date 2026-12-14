# ADR-070: Tempo per-trace size bound and duration truth for oversized traces

- **Status:** accepted
- **Date:** 2026-12-14
- **Deciders:** dagger-kubernetes maintainers
- **Issue:** #88 — pipeline duration and terminal-span correctness (follow-up to #87)

## Context

A Dagger pipeline produced a trace of **8025 spans**. Tempo's trace-by-ID
response for that trace returned no root **finish** record: the root span
appeared start-only, while the supervisor itself had received the finish event
for the run (the trace metadata records `duration_ms` = 123004 ms and
214056 ms for the two observed runs). The pipeline header therefore disagreed
with the actual run duration, and the root span looked unfinished even though
the trace was terminal.

The deployment runs Tempo **2.9.0** with the upstream chart default
`overrides.defaults: {}`. Tempo's default for
`overrides.defaults.global.max_bytes_per_trace` is **5 000 000 bytes (5 MB)**
(Tempo 2.9 configuration reference). That limit is enforced in three places:
ingestion refuses a trace that exceeds it (`TRACE_TOO_LARGE`), search skips
such traces, and compaction partially drops them. A trace of several thousand
Dagger spans can plausibly cross 5 MB.

**The link is not proven yet.** The hypothesis is `trace_too_large` partial
loss, but:

- the relevant counters were reset / not captured at the time of the incident;
- Tempo retention on the reference deployment is 48 h (the chart default is
  `tempo.tempo.retention: 720h`), so the original trace is gone and cannot be
  re-read;
- no `tempo_discarded_spans_total{reason="trace_too_large"}` delta or raw
  trace JSON from the incident was preserved.

Until the reproduction protocol below runs against a live oversized trace, the
causal claim stays a **hypothesis**, not an established fact.

Independently of the cause, the supervisor-side duration problem is real: the
supervisor receives the CLI finish event even when Tempo's trace-by-ID payload
lacks it.

## Decision

**1. Raise the per-trace bound to 32 MB in the chart.**
`deploy/helm/dagger-kubernetes/values.yaml` sets
`tempo.tempo.overrides.defaults.global.max_bytes_per_trace: 32000000`
(Tempo 2.9 standard-overrides shape, rendered under `overrides.defaults` in the
Tempo ConfigMap). This is a **memory-protection bound, not a size target**: it
gives legitimate large Dagger traces headroom while still refusing runaway
ones. It does not repair traces already stored truncated.

**2. `trace_meta.DurationMS` remains the duration truth for a terminal trace.**
The supervisor's fallback (`trace_meta.duration_ms` preferred over the
Tempo-derived duration when the trace is terminal, with the root span's
duration backfilled to match) is permanent, not a stopgap. Tempo may keep
returning incomplete payloads for other reasons — compaction, partial ingest,
retention races — so the API must not depend on the root finish record being
present. No code path synthesises a finish record for a span the CLI never
finished (ADR-066's "close with the trace status" rule already covers
terminal-status display; this ADR only refuses to invent a root finish).

**3. Reproducing the loss is mandatory before concluding.**
Any future claim that Tempo dropped the root finish record must show, for the
same oversized trace:

- the delta of `tempo_discarded_spans_total{reason="trace_too_large"}` across
  the run, not a point-in-time value;
- the delta of `otelcol_exporter_send_failed_spans` on the collector, to rule
  out an export-side failure that never reached Tempo;
- the root span object in the **raw** `GET /api/traces/<id>` JSON inspected at
  three moments: immediately after ingest, after the trace is flushed/compacted,
  and from the supervisor's rendered response. The comparison must show whether
  the start-only root is already start-only in Tempo or becomes so later.

Without those three artefacts the incident stays "cause unverified" and the
32 MB bound remains a precaution.

## Alternatives considered

- **Keep the 5 MB default.** Rejected: a 8025-span Dagger run can exceed it,
  and the failure mode is silent partial data (the UI shows a wrong duration
  and an unfinished root) rather than an error surfaced to the user.
- **Disable the limit (`max_bytes_per_trace: 0`).** Rejected: it removes the
  only guard against a single pathological trace exhausting distributor and
  ingester memory or the Tempo volume. 32 MB keeps a bounded worst case.
- **Synthesise a root finish at OTLP ingest when the CLI finish is missing.**
  Rejected: it would rewrite telemetry the CLI did not send, hide real losses,
  and require cross-replica state to know whether a finish was merely late.
  The supervisor already has the authoritative duration; use it.
- **Replace the Tempo-derived trace with `trace_meta` alone.** Rejected: the
  span tree, attributes, and events are still required for the pipeline view;
  `trace_meta` only carries duration/status. Duration truth and trace content
  come from different sources on purpose.

## Consequences

- Tempo accepts larger traces, so its peak memory use and PV growth can
  increase. Monitor the Tempo pod memory limit and the volume after upgrade;
  the value is a bound, not an expectation.
- Traces already stored truncated are **not** repaired. Pipelines recorded
  before the chart change may still render a stale duration from Tempo; the
  `trace_meta` fallback keeps the header correct where metadata exists.
- The value is a chart default and a documented operator override: a cluster
  whose traces legitimately exceed 32 MB can raise
  `tempo.tempo.overrides.defaults.global.max_bytes_per_trace` without a code
  change.
- The CI helm matrix asserts the rendered value, so a subchart upgrade that
  moves the key (for example, back to `overrides.global`) fails the gate.
- If the reproduction protocol shows `reason="trace_too_large"` was never
  incremented, this ADR's precaution remains valid but the root-cause
  investigation must move to the collector/Tempo ingest path.

## Cross-references

- ADR-066 — a terminal trace status closes still-running spans and backfills
  durations from the trace window; the root duration is filled from
  `trace_meta` there.
- ADR-067 — duration truth (`trace_meta.DurationMS` over the Tempo-derived
  duration) and the trace-log scoping changes shipped with #87/#88.
