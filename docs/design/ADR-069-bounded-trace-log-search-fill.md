# ADR-069: Bounded fill and honest counts for trace log search

- **Status:** accepted
- **Date:** 2026-12-14
- **Deciders:** dagger-kubernetes maintainers
- **Issue:** #88 — trace log search returned an empty first page, overstated
  `counts`, and scanned without a concurrency bound (follow-up to #87)

## Context

ADR-038 introduced the subtree-scoped `/search` endpoint and ADR-068 sliced the
scan so a long trace stops timing out. Two properties of that scan still made
the endpoint lie or stall:

1. **A fixed raw-entry budget made the first page useless at the root.** The
   scan stopped after `logSearchMaxScan = 5000` raw entries regardless of
   `limit`, then filtered by span set and text. At root focus the span set is
   the whole trace (ADR-067: ~4565 of 8025 spans on the reference trace), so
   the first 5000 raw entries — dominated by engine-internal and sibling
   spans — produced zero matches. The panel rendered "no logs" while the trace
   had plenty; paging forward one cursor at a time was the only way out, and
   each page re-scanned 5000 entries.
2. **The budget was checked only *between* slices.** `logSearchMaxScan` was
   tested once per 5-minute slice, but each slice could issue many batches of
   `logSearchBatch = 1000` raw entries. A dense slice could therefore examine
   far more than the stated bound before the next check, so the "cap" was not
   a hard bound in the worst case.
3. **`counts` was presented as a total while being partial.** The first page
   computed per-span counts over whatever the scan reached and returned them
   in the same shape as an exact total. A caller could not tell "this span has
   12 matches" from "this span has 12 matches in the portion I happened to
   scan", so the step badges under-reported silently.
4. **Concurrency was not bound.** Nothing limited how many `/search` scans ran
   at once in a supervisor process. Hitting the panel on several tabs, or a
   client retry loop, multiplied the number of concurrent Loki queries, and the
   query cost is per request range (ADR-068), so the amplification is real
   (CWE-400).

## Decision

**1. The fill budget is adaptive and capped.** `logSearchFillBudget(limit)`
returns `clamp(100 * limit, 5000, 50000)`: 100 raw entries per requested match,
never below `logSearchMinScan = 5000` (so a small `limit` still scans a useful
window) and never above `logSearchMaxScan = 50000`. A request at `limit >= 500`
is already at the ceiling. The previous constant is no longer "the cap that
stops after 5000 entries"; it is the floor of a range whose ceiling is ten
times higher.

**2. The budget is a hard bound before every Loki call.** The scan computes
`remaining = budget - scanned` at the top of each batch loop and issues
`min(logSearchBatch, remaining)` entries, so no single call can overshoot the
budget. A budget-clamped batch is treated as "may not be exhausted": only a
batch shorter than the requested size concludes that a slice is exhausted, so
a truncated read never skips entries.

**3. Counting past a full page is separately bounded.** When `IncludeCounts`
is set the scan keeps going after the page fills, but `capCountingBudget()`
lowers the remaining budget to `logSearchCountScan = 5000` raw entries, so the
enrichment cannot spend the whole fill budget. The page itself is anchored at
the last *returned* entry, so counting past it never skips a line.

**4. The response states how far the scan got.** `domain.LogSearchPage` gains
`Scan domain.LogSearchScan` (`json:"scan"`):

```go
type LogSearchScan struct {
    Scanned  int    `json:"scanned"`
    Complete bool   `json:"complete"`
    Reason   string `json:"reason,omitempty"`
}
```

`Reason` is one of `page_full`, `scan_budget`, `timeout`, `upstream` (constants
`domain.LogSearchReason*`), and is empty when `Complete` is true. `Complete` is
true only when every slice of the requested window was examined. `Counts` is
exact only when `IncludeCounts` **and** `Complete`; otherwise it is a documented
lower bound over the scanned portion. An absent `scan` in an older response is
read as complete by the UI.

**5. A scan that made progress returns a page, not an error.** If at least one
raw entry was examined, a slice failure returns the entries gathered so far
with `Scan.Reason = timeout|upstream` and a resume cursor (`degradedPage`). The
sentinel error (`ErrLogQueryTimeout`, `ErrLogUpstreamUnavailable`) surfaces only
when nothing at all was examined, so the handler still maps a total failure to
504/502 (ADR-068) but a partial read is useful.

**6. At most four scans run concurrently per process.**
`golang.org/x/sync/semaphore` guards `SearchTraceLogs` with
`logSearchMaxConcurrent = 4`. The permit is acquired *after* request validation,
so a malformed request never holds a slot; a failed acquisition is reported as
`ErrLogQueryTimeout` (504), not an upstream failure, because waiting for a slot
past the deadline is a timeout. This is a **per-process** bound. With N
supervisor replicas the deployment-wide ceiling is 4N; it is not a global
limiter.

**7. The scan is observable.** The handler emits
`dagger_kubernetes_log_search_duration_seconds{outcome}` and
`dagger_kubernetes_log_search_raw_entries_scanned{outcome}` with outcome
`complete | page_full | scan_budget | timeout | upstream | error`, plus one
structured log line per search (`trace_id`, `focus`, `entries`, `scanned`,
`complete`, `reason`, `verbose`, `duration_ms`). The `reason` distribution is
the signal that the budget or the deadline is too tight for real traces.

**8. Incidental fixes.** Each raw line is JSON-decoded once (span ID + verbose
flag together) instead of twice, and `logSlices` no longer loops forever when
`endNs` is close to `math.MaxInt64` (the slice arithmetic would stop advancing).

## Alternatives considered

- **Push the span set and the verbose flag into LogQL.** Rejected: `span_id`
  is not a Loki label (it rides inside the JSON line, ADR-038/067), and a
  `span_id=~"hex1|hex2|…"` alternation over ~4565 IDs is a large regex the
  index cannot help with; `dagger.io/logs.verbose` is likewise a per-line
  attribute. Filtering stays in Go over the fetched lines.
- **Query the span set in parallel chunks.** Rejected: it multiplies Loki CPU
  per request (the exact cost ADR-068 measured as range-width bound), and the
  timestamp cursor is a single global ordering — merging parallel streams would
  re-sort and could break the stateless resume contract.
- **Stream results with SSE/chunked responses.** Rejected: it does not reduce
  the Loki work; the panel would still wait for the same slices, and resumable
  paging would need a second cursor protocol.
- **Pre-aggregate counts in the collector.** Rejected: counts depend on the
  query (`q`), the mode (`contains`/`regex`), `verbose`, and the focus span set
  at request time, so any pre-aggregation would need a cardinality explosion of
  precomputed keys.
- **Size the budget from an extrapolated match density.** Rejected: density
  estimated from the first batches is unstable (a quiet leading slice predicts
  a huge budget) and makes the bound depend on data distribution instead of a
  constant.
- **Expose the budget/semaphore as config keys.** Rejected for the semaphore
  (an operator edit could remove the only concurrency guard); the budget is
  derived from `limit` on purpose, so there is nothing to tune.
- **Return `counts` with an `exact` flag per span.** Rejected: the flag would be
  the same for every span in a page, so one page-level `scan.complete` carries
  the same information without multiplying the payload.

## Consequences

- A root-focus first page now scans up to `clamp(100*limit, 5000, 50000)` raw
  entries instead of a flat 5000, so it fills with matches on a large trace.
  The cost per page is at most ten times the old bound, and it is spent on the
  page the user is looking at.
- The UI shows a trailing `+` on a match count when `!scan.complete`
  ("at least N"), titles it "at least N matching logs", and explains an empty
  partial result as "No matches in the scanned portion — load more to continue"
  instead of "no logs". A page without `scan` (older server) is read as
  complete, so the badge degrades to the old behaviour rather than lying.
- `counts` is exact only when the scan covered the whole window; reaching an
  exact count requires paging to exhaustion. Consumers that need exact numbers
  must check `scan.complete` rather than assume totals.
- Concurrency is bounded per process, not cluster-wide. A deployment with N
  replicas can still issue 4N concurrent scans; the new metrics are the way to
  see whether that is a problem before adding a shared limiter.
- The cursor contract, the span-set/verbose/encapsulate rules (ADR-067), and
  the trace window plus deadlines (ADR-068) are unchanged. No data migration
  and no new config key.
- `P95` duration and Loki request load per outcome are now measurable through
  the two metrics; the `raw_entries_scanned` histogram buckets align with the
  budget (`0, 1000, 2500, 5000, 10000, 25000, 50000`).

## Cross-references

- ADR-038 — the `/search` endpoint, response shape, and cursor contract this
  amends.
- ADR-067 — the span-set and verbose filter the fill now scans over.
- ADR-068 — the trace-scoped window, sliced scanning, and timeout ordering the
  scan still obeys.
