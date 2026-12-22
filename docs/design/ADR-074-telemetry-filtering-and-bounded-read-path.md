# ADR-074: Telemetry attribute filtering, bounded trace read path, and honest user signal

- **Status:** proposed (accepted on merge)
- **Date:** 2026-12-20
- **Deciders:** dagger-kubernetes maintainers
- **Relates to:** [ADR-009](ADR-009-clean-architecture-layering.md),
  [ADR-012](ADR-012-magiccache-dashboard.md),
  [ADR-068](ADR-068-trace-scoped-log-window-and-timeout-ordering.md),
  [ADR-069](ADR-069-bounded-trace-log-search-fill.md),
  [ADR-070](ADR-070-tempo-trace-size-and-duration-policy.md)

## Context

A large Dagger run (the "witness" trace, ~23 min, ~36 700 span records, 56.1 MB Tempo
response, 2 066 archived OTLP objects / 137 MB) showed
three separate problems.

1. **Ingest volume is dominated by attributes nobody reads.** The engine emits whole classes
   of `dagger.io/cache.*`/`wcprof.*` attributes carrying digests, part addresses, and internal
   cache plumbing. Measured on the witness, 18.1 MB of the 56.1 MB Tempo response (32.3 %) is
   attributes with no consumer in the read path, UI, or remote cache.
2. **The read path was unbounded.** `SpanTreeReconstructor` decoded Tempo's protobuf-JSON into
   an untyped `map[string]any`, with no cap on response size, span count, or concurrency, and
   it re-decoded the whole 56 MB payload on every UI poll. A single supervisor pod (1 Gi limit)
   was OOMKilled (exit 137) while ingesting the witness run's OTLP traffic, which closed the
   engine session and failed the run.
3. **Filtering is dangerous if it is guessed.** The one thing that must never happen is that
   a filter removes what the read path consumes: `dagger.io/dag.call` (exec env/cwd/user),
   `dagger.io/exec.*`/`process.environment_variable.*` (exec env, secret names), exit codes,
   status/events, or the remote cache's `dagger.io/cache.parts`/`cache.parts.sizes` (read by
   `handleOTel` **before** the collector, §"Ordering").

## Decision

### 1. Attribute filtering lives in the collector, default OFF

Two independent knobs, both rendered by this chart into the collector config
(`<release>-otel-collector-config`, key `relay`, mounted at `/conf/relay.yaml`):

- `opentelemetry-collector.config.filtering.spanAttributeDenylist` (default `[]` = no
  processor rendered at all). When non-empty it renders `transform/traces_filter`, which
  deletes **attributes only** — never spans — on non-error spans.
- `opentelemetry-collector.config.filtering.dropEmptyEofLogs` (default `false`). When true it
  renders `filter/empty_eof_logs`, which drops only log records whose body is whitespace **and**
  that carry `stdio.eof=true` (zero information by construction).

Both processors are inserted after `memory_limiter` and before `batch`/exporters, in the
`traces` (resp. `logs`) pipeline only.

The knobs live under `opentelemetry-collector.config.*` because the subchart's
`values.schema.json` sets `additionalProperties: false` on its own top level: a sibling
`opentelemetry-collector.filtering` path is rejected by Helm before rendering. The template
removes `filtering` from the map it serialises, so no chart knob ever reaches the collector's
own configuration (asserted by `TestRenderedCollectorFilteringDefaultsOff`).

### 2. Filtering is fail-closed against the keys the read path consumes

`helm template` **fails** when the denylist names an attribute the product actually uses.
Protected (exact): `dagger.io/dag.call`, `process.command_args`, `wcprof.op.kind`,
`wcprof.exec.argv`, `dagger.io/dag.digest`, and the retained debug indicators
`dagger.io/cache.outcome|type|hit.route|hit.remote|retained|contract`.
Protected (prefix): `dagger.io/exec.`, `process.environment_variable.`, `dagger.io/ui.`,
`dagger.io/module.`, `dagger.io/check.`, `dagger.io/telemetry.`.
A non-string entry also fails the render.

Whole prefixes `dagger.io/cache.*` and `wcprof.*` stay **allowed**, because the remote cache
reads `cache.parts`/`cache.parts.sizes` before the collector ever sees the payload, and
`wcprof.parent`/`wcprof.wait.*` have no consumer.

The candidate denylist measured on the witness (still OFF by default, to be enabled only after
a filtered re-run keeps the class-A invariants green):

```
dagger.io/cache.parts, dagger.io/cache.parts.sizes, dagger.io/cache.deps,
dagger.io/cache.structural_inputs, dagger.io/cache.result.id,
dagger.io/cache.pairing_digest, dagger.io/cache.self_digest,
dagger.io/cache.output.content_digest, dagger.io/cache.hit.merged_at_unix_ns,
dagger.io/cache.value., dagger.io/cache.lookup., dagger.io/cache.offer.,
dagger.io/dag.content_preferred_digest, dagger.io/dag.inputs, dagger.io/dag.output,
dagger.io/dag.pending, wcprof.parent, wcprof.wait., dagger.io/link
```

Trailing-dot entries are prefixes and render as anchored `delete_matching_keys` with `[.]`
character classes (OTTL string literals reject the Go `\.` escape).

### 3. The error guard is ONE ANDed condition (0.108 ORs a conditions list)

A span survives the filter untouched when **all** of these hold: its status is not
`STATUS_CODE_ERROR`, it carries no `dagger.io/exec.exitCode` and no `exit.code`
attribute, and it carries **no event at all** (`Len(events) == 0`).

Two semantics were verified against `otel/opentelemetry-collector-contrib:0.108.1`
at runtime (debug exporter + a payload with an ok span, an Error span, a span
carrying an exit-code attribute, and a span whose only failure signal is a
"Container exited" event):

- the transform processor evaluates a statement group's `conditions` **list with
  OR** — the statements run when ANY condition is true. A guard split across
  list entries therefore protects nothing: with the three clauses as separate
  entries, the STATUS_CODE_ERROR span **lost** its denylisted attributes. The
  guard is a single condition with the clauses joined by `and`, which was
  re-verified to keep the errored span's attributes intact.
- on the witness trace, all 9 errored spans carry `exception` events and **no**
  span-level exit-code attribute (the exit code rides on the event), so the
  `Len(events) == 0` clause is what actually covers failed spans. It widens the
  guard to every event-carrying span (~0.3 % of the witness, fail-closed and
  cheap). Events themselves are never deleted: the statements only touch span
  attributes.

The guard deliberately does **not** use `dagger.io/ui.*` or `wcprof.op.kind`:
both appear on nearly every span, so guarding on them would make the filter a
no-op.

### 3b. The log filter is a DROP predicate (0.108 filter drops on match)

The 0.108 filter processor **drops** a record when its condition matches
(conditions are ORed), not "includes what matches". The rendered condition is
therefore the drop predicate itself — `IsMatch(body, "^\s*$") and
(stdio.eof == true in bool or string form)`. The negated form
(`not (...)`, an include-style rule) inverts the filter and would drop every
useful stdout/stderr line while keeping the zero-information records — proven
live with a debug exporter (3 records in: the not()-form emitted the two empty
records and dropped the real line; the corrected form keeps only the real line).
`helm template` and the render tests pin the non-negated form, and
`docker run otel/opentelemetry-collector-contrib:0.108.0 validate` passes on the
rendered config with both flags ON and OFF.

### 4. Secret values are protected by contract, not by OTTL

The guarantee that a secret value never reaches Tempo/Loki/UI is:

1. the **engine contract** — a secret is exported as a name with `IsSecret: true`, never a value;
2. **read-path redaction** — `DeriveExec` keeps `is_secret` names with an empty value and the
   API/UI render `<secret>`;
3. **canary scans** — tests and live checks grep for the canary value in every tracked file,
   API response, Loki/Tempo payload, and screenshot.

`dagger.io/dag.call` does carry `withEnvVariable` values in clear (that is the non-secret engine
contract, unchanged by this ADR) and is therefore never droppable.

### 5. Bounded, typed read path with an immutable-template cache

`internal/repository/trace_store.go` now:

- decodes Tempo's payload into **typed structs** (not `map[string]any`);
- refuses a response above `maxTraceResponseBytes` (64 MiB) with `domain.ErrTraceTooLarge`,
  which the handler maps to **413** — a >64 MiB trace is unreachable instead of OOM;
- caps `maxTraceSpans` (50 000) and `maxSpanAttributes` (128) with the same honest error;
- bounds concurrency with a **weighted semaphore** (`reconstructWeightBudget`): the
  worst-case weight (`maxTraceResponseBytes`) is reserved **before** the Tempo read and
  traded down to the measured body size once known. Reserving only after the read would
  let any number of concurrent callers each finish reading a 64 MiB body and then park on
  the limiter with the body in hand — bodies held while waiting would be bounded by
  nothing but the caller count, which is exactly how a burst of distinct large-trace
  views OOMs the pod. A caller holds exactly one reservation at a time, so concurrent
  large traces queue instead of deadlocking;
- **always** returns a deep `CloneTraceInfo` to each caller, so a caller mutating its view can
  never corrupt another caller's (or the cache's) data;
- caches reconstructed templates **only for terminal traces** (`success`/`failed`/`canceled`,
  decided by `domain.TraceMetaRepository` via `SetTraceMeta`, wired in `cmd/api/main.go`);
  a `nil`/absent/`""`/`running`/`error` status always re-fetches, so a running trace is never
  frozen in the UI;
- keeps the cache in an LRU bounded by **bytes** (`templateCacheBudget`, 128 MiB), not entries;
- collapses concurrent requests for one trace with a singleflight group, so the UI's parallel
  detail+search polls cost one Tempo query and one decode.

The budget formula, with the measured numbers. The benchmark fixture carries
**unique span IDs** at the witness's record density (~1.45 KB/record): a fixture
whose records share one span ID merges into a single node and measures nothing
about the real tree (that flaw invalidated the first round of numbers). Measured
after a forced GC, per reconstructed tree:

| payload | retained tree (after GC) | clone per caller | notes |
|---|---|---|---|
| 56 MiB (witness-sized, 47k spans) | ~66 MiB | ~57 MiB | accepted |
| 64 MiB (`maxTraceResponseBytes`, 46k spans) | ~75 MiB | ~65 MiB | worst case accepted |
| 123 MiB (witness's ingested size) | — (transient read buffer only) | — | **refused** with `ErrTraceTooLarge` |

`estimateTraceBytes` is calibrated against the 56 MiB measurement (64 bytes per
attribute map entry makes the estimate slightly over-count the real tree, which
is the safe direction for a byte budget), so the 128 MiB cache budget holds a
little over one witness-sized tree of real heap.

`reconstructWeightBudget = 64 MiB` = exactly ONE maximum-size payload: with the
worst-case reservation taken before the read, at most one fetch+decode flight is
in flight at a time (peak per flight ≈ 64 MiB body + ~75 MiB tree + ≤150 MiB
transient decode garbage ≈ 290 MiB), every other caller waits holding **no**
body, and a second concurrent large trace waits — intended back-pressure, not an
error. When the upstream declares the size, an oversized response is also
refused from `Content-Length` **before** reading, so a hammering client cannot
turn the read cap into a 64 MiB-per-request garbage generator.

The repository limiter bounds **fetch+decode only** — it is released the moment
`GetTrace` returns, while the handler still holds the tree (clone ~57 MiB) plus
the JSON response buffer (~60 MiB) plus marshal garbage. The trace
detail/search handlers therefore add a **view semaphore**
(`defaultMaxTraceViews = 2` permits, `internal/handler`): a permit is acquired
**before** `GetTrace` — so the singleflight owner always holds one, a waiter
never waits on a permit held by its own flight's waiters, and there is no
permit cycle — and held for the WHOLE request path (clone + `DeriveExec` +
enrichment + serialization). On the search path the permit is released right
after the tree's last use (before the Loki round-trip), so a slow log search
does not pin large-trace capacity. Saturated capacity queues briefly (queued
callers hold nothing) and then fails honestly with **503**, never piling trees.

**Full-path soak** (`TestTraceDetailSearchSoakBoundedMemory`, the real handler
+ real reconstructor + a stub Tempo serving a 56 MiB witness-shaped tree):
10 concurrent detail + 10 concurrent search on the same trace, plus 10
concurrent detail requests for a 66 MiB trace refused with 413:

| metric | measured |
|---|---|
| peak permits held | 2 (the bound held; none leaked) |
| peak heap | 791-833 MiB over 4 runs, under the 900 MiB soft limit |
| peak RSS (test process, incl. 122 MiB of test fixtures) | ~931-934 MiB |
| total allocation / request (incl. the first fetch + marshal garbage) | ~215-230 MiB |

With 3 permits the same burst peaked at 960 MiB heap — a measurable overshoot
of the soft limit — which is why the default is 2 (a user's pipeline view polls
detail+search together, exactly 2 permits).

As the final guard against transient allocation spikes (decode garbage, a burst
of concurrent clones and JSON marshal buffers), the chart sets a **Go soft memory
limit** on the supervisor container (`GOMEMLIMIT`, chart value
`supervisor.gomemlimit`, default **900MiB** just under the default 1Gi pod
limit). The unit must be one the Go runtime accepts: an integer with a
`B`/`KiB`/`MiB`/`GiB`/`TiB` suffix, or plain bytes. `900Mi`/`3Gi` (and
fractions such as `1.5GiB`) abort the process at startup with `fatal error:
malformed GOMEMLIMIT`, so the chart now **fails the render** on any other form
instead of shipping it (the rev-207 CrashLoopBackOff). Nothing is hardcoded in the process: the Go runtime reads the env var
natively, the value stays per-environment configurable, and the caps, the
weight budget and the view semaphore remain the primary bounds. The limit is
soft — a legitimately larger live heap degrades to continuous GC rather than
death. Without it, the same soak peaked at **1193 MiB heap / 1397 MiB RSS**:
the lazy default GC does not keep up with a large-trace burst.

Residual, documented: `forge.go` (check-run test derivation) and the `logs.go`
legacy window fallback also call `GetTrace` outside the view semaphore; they
hold one tree at a time per request, never serialize the tree, and are not
bursty endpoints, but a sustained large-trace storm on those paths is bounded
only by HTTP concurrency + GOMEMLIMIT.

### 6. User signal is kept, internal spans keep their logs when they carry signal

`internal/service/telemetry_search.go` gains `HasMeaningfulExec`, which reads only the
already-derived `Exec`/`Status` and mirrors `ui/app/utils/spanTree.ts hasMeaningfulExec`
one-for-one (parity vectors in `telemetry_search_test.go` and `ui/tests/span-tree.mjs`).
An internal span (`dagger.io/ui.internal=true`, transport spans) now keeps its log scope when
it **failed** or carries a meaningful exec, so a failing hidden command still shows its
stdout/stderr instead of losing it with the span.

`DeriveExec` is called before `LevelSpanIDs` in the search handler, so the log scope uses the
same derived exec the tree renders.

### 7. Ordering: the supervisor reads OTLP before the collector can filter

`handleOTel` decodes the body, extracts summaries/trace IDs/cache events/cache roots, and only
then reverse-proxies the **same bytes** to the collector. Enabling the collector's drop rules
therefore cannot change what the remote cache or the attribution service learn. This is
asserted by `TestSupervisorIngestUnaffectedByCollectorFiltering`, which proves both halves: the
raw body yields the complete cache roots, and the filtered copy Tempo receives still carries
every protected attribute (`dag.call`, exec argv/env, secret names).

### 8. UI: exec and cache-mount detail

`internal/service/exec_info.go` derives `ExecInfo.Mounts` (`path`, `sharing`, `name`) from
`withMountedCache` occurrences in `dagger.io/dag.call` (a span carries one dag.call, so at most
one mount per span; the derived values are capped like every other string). `StepTree.vue`
renders a "Cache mounts (n)" block.

The `sharing` mode is an **enum literal** in the dagql argument (Literal field 4, e.g.
`SHARED`), not a string literal; `service.parseLiteralStrings` decodes both forms, so a
`withMountedCache(path: "/go/pkg/mod", sharing: SHARED)` call renders `SHARED` next to the mount
point. A call that omits `sharing` (the engine default, `LOCKED`) renders no sharing value —
nothing is inferred.

**Known pre-existing UI behavior (not introduced by this branch, kept visible so
it is not lost):** during the shim-based UI proof, an expand-all drill followed by
a live refresh once rendered an empty tree ("No steps for this level"). Analysis:
`visibleChildren` and the internal-span folding are byte-identical to the
pre-branch revision, `hasMeaningfulExec` only gained the additive entrypoint
clause, and the `watch(root)` focus re-resolution + debounced refresh machinery
predates this branch — so a zoom into a node whose children are all
internal-without-signal legitimately renders the empty state. In the shim the
effect was amplified because the live backend does not emit the new
`exec.entrypoint`/`exec.mounts` fields yet (the spans folded away entirely).
Mandatory follow-up (part of the post-deploy Playwright run, which must use the
deployed backend, no shim): expand-all + live-refresh on a running trace; if the
empty state still appears while the breadcrumb resolves, file a dedicated UI fix
for the `watch(root)` re-resolution, separate from this ADR.

Cache mounts of **folded** descendants stay reachable. `StepTree.vue` calls
`collectHiddenCacheMounts`, which walks a row's already-derived subtree, resolves the span
IDs `flattenVisibleChildren` actually renders, and collects the `exec.mounts` of every span
that is NOT rendered (internal, passthrough, encapsulated, or inside a collapsed row). It
renders them in that row's detail as a collapsible **Hidden cache mounts (n)** block using
the same `cacheMountLabel` form (`<unnamed cache> → /go/pkg/mod [SHARED]`), with labels
deduplicated, the label list capped at 20 (+ `+N more`), and the walk capped at 2 000 spans
so a pathological tree cannot stall a render. A label already carried by a rendered span is
dropped, so the block never duplicates what zooming in shows. This is a detail-only
affordance: `hasMeaningfulExec`, `visibleChildren`/`flattenVisible` and the log scope
(`LevelSpanIDs`) are untouched — a mount-only `withMountedCache` span still never becomes a
row, but its mount is reachable from its parent (`ui/tests/span-tree.mjs` covers the
internal, visible-child, dedupe, cap, empty-tree and encapsulate vectors).

`withEntrypoint` is derived the same way: the declared argv rides the call's `args` list
(`Container.withEntrypoint(["/runtime"])` → `["/runtime"]`), so `ExecInfo.Entrypoint` shows the
entrypoint content the pipeline set, bounded by the same cap as `Args` and rendered next to the
command line (`entrypoint /runtime`). An internal `Container.withEntrypoint` span whose
`Entrypoint` is non-empty therefore counts as meaningful in **both** `service.HasMeaningfulExec`
and `ui/app/utils/spanTree.ts hasMeaningfulExec`: it stays visible in the tree and its span ID
stays inside `LevelSpanIDs`, so its logs are not silently dropped.

## Amendments

### 2026-12-22 — pipeline log fidelity (`exec.run` pairing, engine-internal records)

A live failed CI trace (`ci export --path out` where `golangci-lint` emitted the
real error) exposed two gaps left by §6:

1. **Engine-internal records flooded the root log panel.** Internal
   `Container.withWorkdir` spans (`dagger.io/ui.internal=true`) derive
   `Exec.Kind=config` with `cwd=/scratch`; because §6 counted `cwd`/`user` as a
   meaningful exec, those spans stayed in `LevelSpanIDs` and their Loki records
   — `dagger.io/content.type=application/vnd.dagger.call+proto` base64 protobuf
   call payloads, plus empty-body progress ticks — filled the panel (`xxh3:…`,
   `Container.withExec`, `[binary log data]`, `unattributed`). `HasMeaningfulExec`
   now ignores `cwd`/`user` alone on an **internal** span (non-internal spans
   keep the workdir/user signal), so hidden config spans stay folded and out of
   scope. Independently, `repository.LogsClient` classifies records as
   `LogEntry.Internal` when they carry `dagger.io/content.type` (flat string or
   OTLP AnyValue) or a JSON body that is empty/whitespace-only; search hides
   them unless `IncludeVerbose` is set, before text matching and counts (same
   contract as `LogEntry.Verbose`). Non-JSON lines and JSON records without a
   body field remain user logs.
2. **`exec.run` focus lost its stdout/stderr.** In engine v1.0.0-beta.30 the
   stdio stream is attached to the enclosing `Container.withExec` span while the
   row the user zooms into is its `exec.run` child (same
   `dagger.io/dag.digest`). `service.LevelSpanIDs` now includes that paired
   parent span when the focus is `exec.run`, and `spanTree.computeRowOwners`
   maps the parent span ID to the focused `exec.run` step so its lines carry a
   step badge instead of `unattributed`. Pairing requires the same digest (or
   the same derived command when no digest exists) and a parent whose name
   contains `withExec` (not `resume withExec`); mirrors
   `service.execLogPairParent` / `spanTree.execLogPairParent`.

The UI `logText` helper also rejects base64-decoded payloads containing control
bytes (NUL, ESC, C0 except tab/newline/CR, DEL) and renders `[binary log data]`
instead of printing protobuf text that happens to be valid UTF-8.

### Upstream follow-ups (not invented here)

Two pieces of information the UI now displays do **not** exist in current telemetry, and this
ADR does not fabricate them:

- **`withMountedCache` cache name.** A `withMountedCache` call site carries the mount `path` and
  `sharing` as dagql literals (`{"path":["/go/pkg/mod"],"sharing":[],"cache":[],"source":[]}`),
  but the cache argument is an **object reference** with no literal and no attribute names the
  cache. The UI shows `<unnamed cache>` plus the real mount point. Proposed follow-up: an
  engine-side marker (e.g. `dagger.io/cache.mount.name`/`dagger.io/cache.mount.path` span
  attributes) — until then nothing is guessed.
- ~~**`withEntrypoint` content.**~~ **Resolved**: live beta.30 traces do emit
  `Container.withEntrypoint` spans (`dagger.io/ui.internal=true`) whose `dagger.io/dag.call`
  carries the declared argv in its `args` list (`["/runtime"]` in both the witness and the
  canary captures). The view-model now surfaces it; an earlier revision of this ADR
  wrongly claimed the call was absent from telemetry.

## Consequences

- Filtering ships **disabled**: enabling it is a values-only change, taken after a filtered
  re-run keeps every class-A invariant, the canary scan, and the memory checks green.
- Span dropping, MinIO/Raft projection, a Loki-side span tree, and `tail_sampling` remain out of
  scope: they need an explicit upstream marker to be safe.
- Retention is unchanged by this ADR (Tempo/Loki/history at 48 h, chart generic default 720 h).
- The read path cannot OOM the 1 Gi supervisor on trace size: it refuses oversized payloads
  honestly (413), bounds fetch+decode concurrency by measured weight, and bounds the whole
  detail/search request path (clone + derive + serialize) by the 2-permit view semaphore;
  the chart's default `GOMEMLIMIT` (900MiB) is the soft backstop, not the bound.
- A finished trace is decoded once and then served from an immutable template at ~33 µs/request
  (measured: `BenchmarkSpanTreeReconstructorGetTraceCacheHit`, 2 236 B/op — the clone).

### Log ingest size ladder (the large-batch incident, added rev3)

While the denylist was active on a live run, the collector→Loki log path lost **3 581 user log
records**: Loki answered `HTTP 500 … grpc: received message larger than max (5127162 vs.
4194304)` on 13 retries over ~4.5 min and the exporter dropped the batch
(`Exporting failed. Dropping data. dropped_items: 3581`).

Root cause, proven from the run's archived OTLP bodies (kept under the local backup directory)
and reproduced against `grafana/loki:3.6.11`:

- The failing gRPC message was a **batch of 3 581 small records (~1.4 KiB each), not one
  oversized record** — the largest record in either archive is a **65 586 B** stdout chunk; no
  record exceeds 4 MiB (histogram >4 MiB = 0 on both runs).
- The 4 MiB rejection threshold is Loki's **default `server.grpc_server_max_recv_msg_size`**
  (the chart never set it); the value 4194304 in the error matches it exactly, and a local Loki
  with the default reproduces the 500 on a 5.7 MB push while the same push against
  `grpc_server_max_recv_msg_size: 64 MiB` returns 204.
- Collector 0.108's batch processor **cannot bound batches in bytes**: `send_batch_size` /
  `send_batch_max_size` count items (an int — a `"4MiB"` string fails schema validation) and every
  byte-flavored candidate key (`send_batch_max_size_bytes`, …) fails validation against the
  0.108.0 image. Batching also cannot split a single oversized record, so the Loki-side limit is
  the only protection for large stdout/stderr.

Investigating the fix exposed **two further silent drop cliffs one threshold up**, both defaults
of Loki 3.6.11 (read from the running process's effective config): a per-tenant token bucket
(`ingestion_rate_mb: 4` / `ingestion_burst_size_mb: 6`) and a per-stream one
(`per_stream_rate_limit: 3MB` / `per_stream_rate_limit_burst: 15MB`), plus
`max_line_size: 256KB` which fails the *whole push* on one long line. A token bucket can never
bank more tokens than its burst size, so **a push larger than the burst is rejected with 429
forever** and dropped after the exporter's ~5 min retry budget — the same permanent-loss class
as the gRPC error. The incident's 5 127 162-byte batch sat within 20% of the 6 MiB tenant burst;
fixing only the gRPC limit would have moved the next failure, not removed it.

Decision: one documented ladder, pinned by `TestRenderedLokiIngestSizeBounds`, where
**the 64 MiB gRPC limit (aligned with the supervisor's 64 MiB OTLP body cap and the Tempo
precedent) is the single real ceiling** and every other bound admits whatever it admits:

| Bound | Value | Why |
| --- | --- | --- |
| collector `batch.send_batch_size`/`send_batch_max_size` | 512 items | push ≤ ~32 MiB at the measured 65 586 B max record; the 8192 default could assemble hundreds of MiB |
| Loki `server.grpc_server_max_recv_msg_size` | 64 MiB | every push and any single record (≤ 64 MiB OTLP body cap) passes; ~12× the observed worst batch |
| Loki `limits_config.ingestion_rate_mb`/`ingestion_burst_size_mb` | 16/64 | the tenant bucket can bank any admissible push; sustained chatty runs drain at 16 MiB/s instead of dropping |
| Loki `limits_config.per_stream_rate_limit`/`_burst` | 16MB/64MB | same for one very chatty trace (one stream per trace_id × level) |
| Loki `limits_config.max_line_size` | 64 MiB | one ceiling: any record the supervisor's 64 MiB OTLP body cap can relay is ingestible; the 256KB default fails the whole push on one long line |

Memory: none of the Loki changes allocate — the gRPC limit bounds a transient buffer sized by
the actual message (~5 MB observed, ≤ ~32 MiB by the batch cap), rate/burst are token counters,
and `max_line_size` is validation. Loki holds RSS ~411 Mi under its unchanged 2Gi limit; the
collector is unchanged at 512 Mi (its `memory_limiter` 400 Mi + 64 Mi spike keeps refusing data
honestly long before any of these limits). End-to-end proof against the real images
(collector 0.108 → Loki 3.6.11): an 800 × 65 586 B OTLP request (52.5 MiB, 12× the incident's
per-request volume) ingests 800/800 with zero errors under the ladder, while the same request
against a 34 MiB Loki limit drops 800/800 after 11 retries without the batch cap
(`dropped_items: 800` — the incident reproduced exactly), and a 33.6 MB push against the
default 6 MiB tenant burst 429-retries indefinitely (the burst cliff reproduced).

The read path is deliberately NOT raised: the querier's internal gRPC hops keep their 4 MiB
client limits and the supervisor's bounded log windows (ADR-069) keep responses below them; a
full-trace `limit=5000` query on a chatty run legitimately fails with
`trying to send message larger than max` instead of unbounded read memory.

Post-deploy validation is mandatory and committed: `tests/canary/loki_ingest_canary_test.go`
(env-gated, skipped in CI) runs both shapes — the incident batch (3 600 records × 1.4 KiB in
one OTLP request) and a single 5 MiB record (the case batching cannot split) — against the
live collector + Loki and fails if any record is dropped. Runbook: chart README,
"Log ingest size ladder: post-deploy validation".
