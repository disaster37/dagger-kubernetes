# ADR-067: Trace log scoping, verbose records, `ui.encapsulate`, and duration truth

- **Status:** accepted
- **Date:** 2026-12-10
- **Deciders:** dagger-kubernetes maintainers
- **Issue:** #87 — trace log leak (internal + verbose), stray `filesync` step, duration truth

## Context

Issue #87 reported three leaks in the pipeline view:

1. **Internal-span logs at root focus.** `service.LevelSpanIDs` returned
   `(nil, true)` for `focus == ""` / `focus == root.SpanID` ("whole trace, no
   filter"), and `handleTracesSearch` only resolved the span set for a non-empty
   focus. `repository.LogsClient.SearchTraceLogs` applies the span filter only
   when the set is non-empty, so a root-focus search returned **every** log,
   including logs on `dagger.io/ui.internal` / name-internal spans — 98.4 % of
   the first 2000 lines of one of the reported traces. The UI cannot attribute
   those spans and rendered them `unattributed`.
2. **`dagger.io/logs.verbose=true` records.** Dagger writes its `-v` output with
   that Loki attribute; nothing parsed or filtered it, so module-schema and
   type-definition dumps dominated the panel as normal logs.
3. **`dagger.io/ui.encapsulate` was not implemented.** The UI implemented
   `dagger.io/ui.encapsulated` (hides the span, promotes its children) and
   `dagger.io/ui.passthrough` (promotes children), but not
   `dagger.io/ui.encapsulate` (hides the **children**). A name-internal
   `parsing command line arguments` span carrying `ui.encapsulate=true`
   therefore promoted its whole subtree, and a late start-only `filesync` span
   surfaced as a top-level row and the last pipeline step.
4. **Duration mismatch.** Tempo's trace-by-ID response can lack the root finish
   record, so `repository.traceDurationMS` (latest span end − earliest start)
   only proved 39101 ms of a 123004 ms run. `handleTracesDetail` adopted
   `trace_meta.DurationMS` only when `trace.DurationMS == 0`, so the
   authoritative value was ignored; in the UI, `spanEndMs` synthesised an end for
   a start-only span (`start + 0`) and `subtreeDuration` produced a phantom
   `22.1s` for the `filesync` span, while the root row rendered the subtree max
   instead of `trace.duration_ms`.

## Decision

**1. Root/empty focus means "all non-internal spans".**
`service.LevelSpanIDs` collects the same set for `focus == ""` /
`focus == root.SpanID` as for any other focus: every non-internal span ID
(internal spans excluded, their non-internal descendants kept). The contract of
`domain.LogSearchRequest.SpanIDs` is now explicit: **`nil` = no span filter**
(used only when the tree is absent), a **non-nil, possibly empty** slice = "only
these spans" and the repository filters even when the set is empty.
`LevelSpanIDs` therefore returns a non-nil slice in every `found=true` case, and
`handleTracesSearch` always resolves the set — a Tempo `GetTrace` failure is now
a 404 even without `span_id`, because returning unfiltered logs is the leak.
The split is unchanged: span-set *computation* in `service` (tree semantics),
*application* in `repository` (Loki).

**2. Verbose records are opt-in.** `domain.LogEntry.Verbose` is parsed from the
Loki JSON line's `attributes["dagger.io/logs.verbose"]` (flat bool, string
`"true"`, or an OTLP `AnyValue` `{boolValue:true}` / `{stringValue:"true"}`;
anything else, a missing attribute, or a non-JSON line is not verbose).
`domain.LogSearchRequest.IncludeVerbose` drops verbose entries in
`SearchTraceLogs` — before text matching and counting, so they never inflate
`counts` — and `GET /api/v1/traces/:id/search?verbose=1|true|yes|on`
(case-insensitive, via `parseBoolParam`) opts back in. Absent = hidden, which is
the intended behaviour change. `QueryTraceLogs` (`GET …/logs`, the CI wrapper and
the Services card) still returns every entry, now flagged `verbose`.

**3. `dagger.io/ui.encapsulate` is a RENDER-TIME rule and never scopes logs.**
An encapsulate span keeps its own visibility (unless independently hidden by the
internal/encapsulated rules) but its children are collapsed and counted as
`hidden`, never promoted, and get no log-ownership entry. That rule lives only in
the two rendering paths: `ui/app/utils/spanTree.ts` (`isEncapsulateSpan` used by
`visibleChildren`, `flattenVisible`, `subtreeDuration`, `computeRowOwners`) and
`service/ci_steps.go` (`flattenTrace` folds the subtree into the node via
`foldSubtree`, never emitting it as a step — including the name-internal +
encapsulate combination that produced the stray `filesync` step).
`ui.encapsulated`/`ui.passthrough` semantics are untouched.

**Log scoping excludes INTERNAL spans only.** `service.LevelSpanIDs`/`collect`
do not look at `ui.encapsulate`: an encapsulate span and all of its non-internal
descendants stay in the span set at every focus. Live verification of this ADR's
first implementation got that wrong — the reviewed plan had `collect` skip
encapsulated subtrees below the focus, and on trace
`43e4b141…` (8025 spans) a single depth-1 `load workspace: .` span carrying
`ui.encapsulate=true` wrapped **8013 of the 8025 spans** (47 nested encapsulate
spans), so a root-focus search collected ~12 span IDs instead of ~4565 and the
whole trace returned 4 log entries. Collapsing is a display concern (the user can
always zoom into a row and read its subtree's logs); dropping the logs is data
loss, and it contradicts the issue's own remedy ("for root/empty focus, return
all non-internal span IDs").

**4. Duration truth.** In `handleTracesDetail`, after the `trace_meta` status
promotion and **before** `service.FinalizeSpanStatuses`, a terminal
(`success|failed`) trace adopts `meta.DurationMS` when it is larger than the
Tempo-derived duration, and the root span's duration is backfilled
(`SpanNode` carries `start + duration`, so that *is* the root end). The legacy
`trace.DurationMS == 0` case still adopts the meta value for any status; a
running trace is untouched. `repository.traceDurationMS` stays a faithful
Tempo-derived lower bound — the handler takes the max.

**5. UI duration.** `spanTree.spanEndMs` returns `0` for a start-only span (no
synthetic end), `subtreeDuration` ignores start-only spans entirely and does not
descend into an encapsulate span's children, and the root row of a terminal
trace renders `trace.duration_ms` (`traceDurationMs`) — matching the page header
and the pipeline list — while a running trace keeps ticking from `start_time`.

## Alternatives considered

- **Filter internal spans in the handler by "is this a root focus" special
  case.** Rejected: two code paths for the same rule; root focus is just another
  focus once the nil/empty contract is explicit.
- **Push the verbose filter into LogQL.** Rejected: the flag rides inside the
  JSON line, not a Loki label, so it would need a JSON parser in the query and
  would keep the raw-scan bound meaningless.
- **Treat `ui.encapsulate` as `ui.encapsulated` on the child spans.** Rejected:
  the attribute is set on the parent by the engine; deriving it onto children
  would have to rewrite the tree.
- **Make `ui.encapsulate` narrow the log span set too.** Rejected after live
  verification: one depth-1 `load workspace: .` span wraps 8013 of the 8025
  spans of a real trace, so treating the attribute as a scoping boundary
  silently hid almost every log line. Collapsing belongs to rendering; log
  scoping excludes internal spans only.
- **Fetch the root finish record from Loki/OTLP to compute the duration.**
  Out of scope: the value is already captured by `trace_meta` at ingest, and
  investigating why Tempo's trace-by-ID response omits the record is a separate
  follow-up (now ADR-070, amended below).
- **Return `nil` from `LevelSpanIDs` only for an all-internal tree.** Rejected:
  an empty non-nil slice *is* the "filter to nothing" signal; overloading `nil`
  reintroduces the leak.

## Consequences

- Root-focus log search now needs the Tempo tree: a trace that Tempo lost but
  Loki still has logs for returns 404 instead of unfiltered logs. Both backends
  share the same retention, so this is accepted.
- `/search` gained an optional `verbose` **query param** and an optional
  `verbose` entry field (`omitempty`) — additive; the default behaviour change
  (verbose hidden, internal spans gone at root focus) is the fix.
- The `verbose` toggle is a `StepTree` preference, persisted across zoom,
  navigation and reloads (`?verbose=` in the URL, then browser storage, then
  off — amended below).
- Span-set size at root focus can be large (hundreds of IDs); the repository
  builds one map per call, and the *budget-aware* scan (amended below) bounds
  how many raw entries one call examines, so nothing grows unbounded (CWE-400).
- A `filesync`-style hidden child can no longer become a CI stage: the CI step
  stream and the UI now fold the same spans.
- Collapsing an encapsulate row hides its children from the *tree*, never from
  the *logs*: the panel still aggregates the whole subtree, and zooming into the
  span lists it. The cost is a larger root-focus span set (~4565 IDs on the
  8025-span trace), which the single map build plus the per-call scan budget
  keep bounded (amended below).

## Amendments

**2026-12-22 — #91/post-merge log fidelity.** `LogEntry.Internal` extends the
hidden-by-default record class: a Loki JSON record carrying
`dagger.io/content.type` (base64 protobuf call payloads) or an empty/whitespace
body (progress ticks) is hidden by `SearchTraceLogs` unless `IncludeVerbose` is
set, exactly like `dagger.io/logs.verbose` records, and never counts toward
`counts`. `service.LevelSpanIDs` excludes internal config-only spans
(`cwd`/`user` alone, e.g. `Container.withWorkdir`) and, when the focus is an
`exec.run` span, adds its paired `Container.withExec` parent (same
`dagger.io/dag.digest` or command) because the engine logs exec stdout/stderr on
the parent. The UI mirrors the attribution and renders control-byte base64
decodes as `[binary log data]` (see ADR-074 amendment 2026-12-22).

**2026-12-14 — #88.** Three statements in the original decision went stale; the
decision itself is unchanged.

1. *Verbose toggle lifetime.* The Consequences section claimed the toggle was
   `StepTree` mount state that "resets on zoom/navigation". That was already
   wrong (only `<LogPanel>` carries a `:key`, so `StepTree`'s state survived a
   focus change) and it is now a deliberate feature: the toggle is persisted
   with precedence `?verbose=1|true|0|false` in the URL > browser storage
   (`localStorage["dagger_kubernetes_logs_verbose"]`) > off, a click writes both
   and canonicalises the URL, and back/forward keeps it in sync. A deep link
   never rewrites the stored default. See ADR-069 for the search budget this
   toggle participates in.
2. *Scan bound.* "`logSearchMaxScan` (5000 raw entries) still bounds the scan"
   and "the single map build plus `logSearchMaxScan` keep it bounded" described a
   flat 5000-entry cap. The fill budget is now adaptive —
   `clamp(100*limit, 5000, 50000)` — checked **before every Loki call** with a
   batch truncated to the remaining budget, counting past a full page bounded to
   5000 entries, and at most 4 concurrent scans per process (ADR-069). The page
   also reports `scan.scanned`/`complete`/`reason`, and `counts` is a lower
   bound unless the whole window was scanned. The "nothing grows unbounded"
   conclusion still holds; only the number changed.
3. *Root finish record follow-up.* The open follow-up "why Tempo's trace-by-ID
   response omits the root finish record" is now ADR-070. Its hypothesis
   (`trace_too_large`) is **not proven**, and the chart bounds the risk with
   `tempo.tempo.overrides.defaults.global.max_bytes_per_trace: 32000000`
   (32 MB, versus Tempo's 5 MB default). `trace_meta.DurationMS` stays the
   duration truth for a terminal trace, exactly as decided here.

## Cross-references

- ADR-038 — the search endpoint and scoping rule this amends.
- ADR-047 — the exec view-model that `visibleChildren`/`hasMeaningfulExec`
  preserve.
- ADR-066 — the terminal-status invariant and the duration backfill that now
  runs on the corrected trace window.
- ADR-068 — log queries default to the trace's own window and are scanned in
  bounded ≤ 5-minute Loki slices, with 502/504 status mapping.
- ADR-069 — the adaptive scan budget, honest `scan`/`counts`, and per-process
  scan concurrency bound that replaced the flat 5000-entry cap.
- ADR-070 — the Tempo per-trace size bound and the duration policy for
  oversized traces (the follow-up opened in the Alternatives section).
