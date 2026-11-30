# ADR-064 — Server-side check → trace correlation

## Status

Accepted.

## Context

The Checks view gates its per-check "Logs" button and name link on
`CheckItem.TraceID` (`ui/app/pages/checks.vue`). Until this change the field was
never populated: `RecordLoad` created items without it and nothing assigned it
afterwards. The check runner's `DAGGER_KUBERNETES_TRACE_ID_FILE`
(`cmd/ci/check_runner.go`) is a flag of our own wrapper (ADR-039), not of the
upstream `dagger` binary, so the upstream CLI never writes the file and the
completion payload always carried an empty `TraceID`. The button was therefore
permanently disabled.

Cloud Checks runs each check as a separate `dagger check <name>` invocation, and
the engine's own OTLP trace for that invocation carries
`dagger.io/check.name` (verified; also consumed by `internal/service/tests.go`
and documented in ADR-061). The supervisor already decodes every OTLP body once
at ingest (`service.ExtractOTLPBatch`), so it can learn the check identity from
the trace instead of trusting client output.

## Decision

Correlate checks to traces **server-side, at OTLP ingest, using data that
originates in the trace itself**, with a bounded backfill at completion:

1. **Extract per trace at ingest.** The single OTLP pass additionally collects,
   per trace, the unique non-empty `dagger.io/check.name` (from any span, not
   just the root) and the module commit from `dagger.io/module.commit`
   (span, then resource), falling back to the suffix after the final `@` of
   `dagger.io/module.ref`. A trace with zero or several distinct check names is
   not attributed.
2. **Persist the identity on `trace_meta`.** `CheckName`/`ModuleCommit` are new
   fields on the existing `TraceMeta` payload. They are client-influenced lookup
   keys and are never trusted for authorization.
3. **Attribute push-on-ingest.** `ChecksService.AttributeCheckTrace` finds the
   matching `(CheckRunRecord, CheckItem)` pair and, only when the item's
   `TraceID` is still empty, writes the trace's own id through
   `CheckRunRepository.Upsert` (Raft leader forwarding). Records are never
   deleted on completion, so a trace arriving after `/complete` still fills the
   item.
4. **Backfill at completion.** `RecordComplete` first snapshots the
   server-resolved ids by sanitized name, then rebuilds the item list from the
   runner payload. The payload's own `TraceID` is discarded (it is
   client-supplied and has always been empty), and any item still empty is
   backfilled from `trace_meta` by the exact key. This makes server-resolved ids
   survive the runner-payload overwrite.

### Correlation key

`(org.ID, SHA, checkName)`, all server-resolved:

- `org.ID` comes from the authenticated OTLP request. A trace can only ever
  attribute within its own organization.
- `SHA` is matched against `CheckRunRecord.SHA` case-insensitively, exact or as
  a git abbreviation prefix of at least 7 characters (`domain.CommitMatchesSHA`).
- `checkName` is `domain.StripControl`-ed and matched exactly to the stored
  check name. A module-qualified spelling (`build:lint` vs `lint`) is accepted
  only as a second pass, and only when it yields a unique match.

**Never-guess rule.** Attribution happens only when exactly one `(record, item)`
matches. Zero or several candidates leave `TraceID` empty, which keeps the UI
button disabled and suppresses the forge link (`pipelineURL("")` is `""`).

### A1 — degradation path when the trace has no commit attribute

`dagger.io/module.commit` is not guaranteed to be emitted by every
engine/CLI build (it appears nowhere in this repository). Without a SHA the
`(org, SHA, name)` key degenerates and the feature could silently stay inert, so
a second, still-never-guessing stage applies **only when the trace reports no
commit at all**:

- candidates are the check items across the trace's org whose owning
  `CheckRunRecord.Status` is `running` and whose sanitized name matches;
- attribute only if exactly one `(record, item)` matches.

Ordering is explicit: **SHA-based match first (precise) → runtime fallback second
(narrow) → empty otherwise**. A trace that *does* carry a commit but does not
match any record is a precise negative and never degrades to runtime matching;
otherwise a foreign or incorrect SHA could attach a link.

## Alternatives considered

- **Runner captures the trace id from CLI output / env file.** The upstream CLI
  does not write the configured file or print a trustworthy trace id (ADR-039).
  Rejected; the runner field stays for compatibility but is ignored server-side.
- **Supervisor injects a per-check attribute/env.** There is no supported
  injection channel in the Dagger CLI for an arbitrary span/resource attribute.
  Rejected.
- **Correlate only at `/complete` by scanning stored traces.** Ingest is
  asynchronous, so traces that arrive after completion would be missed. Kept
  only as the backfill safety net.
- **Root-span-name matching alone.** The root span name is not a stable unique
  check identifier; `dagger.io/check.name` is explicit.

## Security and concurrency

- Every write goes through the repositories (`kindUpsertCheckRun`,
  `kindUpsertTraceIngest`) and therefore through Raft leader forwarding. No
  direct FSM mutation from the service.
- A check's `TraceID` is always the OTLP trace's own id, validated with
  `domain.ValidTraceIDKey`. A client-supplied id (runner payload) is never
  accepted.
- `checkName`/`moduleCommit` are bounded by `maxIngestFieldLen`; `ListByCheck`
  requires a non-empty org, name and commit.
- Org scoping is part of every read and write key.
- Writes are idempotent (set only when empty) and the `trace_meta` identity
  write is skipped when unchanged, bounding Raft churn from the many batches a
  live check emits.
- `AttributeCheckTrace` attributes through a **surgical merge**
  (`CheckRunRepository.SetCheckTraceID`): only the named item's `TraceID` is
  written and only when still empty, leaving status, item states and every
  other field untouched. A concurrent `RecordComplete` is therefore never
  reverted by a stale snapshot (the whole-record `Upsert` read-modify-write
  race is avoided). The payload carries the caller's snapshot so an older node
  that ignores the merge hint falls back to a full-record `Upsert`, which is no
  worse than the pre-merge behaviour.
- The completion backfill re-runs the cross-record uniqueness rule: a stored
  trace whose short `module.commit` is a prefix of more than one record's SHA in
  the org is rejected, so it can never link a check to a different run.

## Failure modes (all degrade to an empty `trace_id`)

1. No `dagger.io/check.name` in the trace → nothing to attribute.
2. Commit absent → A1 runtime fallback, which is inert unless exactly one
   running run of that check exists in the org.
3. Short/full commit matches more than one record → empty.
4. Module-qualified name still not unique → empty.
5. Two concurrent running runs of the same check and no commit → empty.
6. Trace never arrives (clone/CLI failure) → empty (pre-existing safe state).
7. `trace_meta` GC removes the row before backfill → empty link; the pipeline
   view would 404 for a GC'd trace anyway.

## Rolling upgrade

No new Raft command kind and no new config. The new `TraceMeta` fields ride the
existing `kindUpsertTraceIngest` JSON payload and the surgical-merge hint rides
the existing `kindUpsertCheckRun` payload (`trace_only_item`/`trace_only_id`):
old nodes ignore unknown fields (and perform a full-record upsert for the
attribution write), new nodes tolerate missing fields. `CheckItem.TraceID`
already existed. Reads (`ListByCheck`) are read-only and safe on every node.

## Tests

- `internal/service/otlp_extract_test.go` — per-trace extraction from non-root
  spans, commit precedence, ref fallback, ambiguity, bounding.
- `internal/service/checks_correlation_test.go` — SHA/prefix match, wrong
  commit, cross-org, ambiguity, late/terminal records, module-qualified names,
  A1 unique/ambiguous/terminal, completion merge and backfill.
- `internal/repository/fsm_test.go` — `upsertTraceIngest` merge and
  `listTracesByCheck` scoping.
- `internal/domain/commit_match_test.go` — `CommitMatchesSHA`.
- `tests/integration/checks_trace_correlation_test.go` — real Hertz ingest of a
  crafted OTLP check trace asserting the stored `CheckItem.TraceID`, including
  wrong-commit, cross-org and A1 negatives.
