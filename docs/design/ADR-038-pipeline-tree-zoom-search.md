# ADR-038: Pipeline tree drill-down, zoom, and subtree-scoped log search

- **Status:** accepted
- **Date:** 2026-09-17
- **Deciders:** dagger-kubernetes maintainers

## Context

The pipeline view (`/pipelines/<id>`, `ui/src/pipeline/PipelineView.vue`) rendered
Dagger spans as a flat, two-level list: "steps" (top-level spans) with sub-spans
flattened inline (indented by depth). There was no way to navigate the Dagger
code/function call hierarchy as a *tree*, no way to "zoom" into a level and
descend to leaves, and no log search. The whole-trace log fetch was capped at
1000 lines, so a search could never reach beyond that window.

Issue #21 asks for: a tree that mirrors the Dagger function nesting; at the top
level the main levels with **all** logs of their sub-levels aggregated; **zoom /
drill-down** into a level (breadcrumb navigation) down to leaf steps; and
**keyword + regex log search** scoped to the currently displayed level (node +
descendants), paging beyond the 1000-line cap.

## Decision

### 1. The backend already serves the full span tree — no tree-building change

`GET /api/v1/traces/:id` returns `domain.TraceInfo.RootSpan` with
`SpanNode.Children`/`ParentSpanID`, built by
`repository.SpanTreeReconstructor.reconstruct`. The feature is therefore a UI
drill-down plus one new server-side search endpoint.

### 2. Server-side, subtree-scoped search endpoint

`GET /api/v1/traces/:traceID/search` resolves the focused node's descendant span
IDs from the reconstructed tree, applies keyword/regex matching in Go, and pages
the results.

**Why server-side.** The search scope is a *subtree* (node + all descendants),
which Loki's `span_id` label cannot express without walking the span tree — so
the supervisor (which owns the reconstructed tree) is the right place. Text
matching stays in Go `regexp`/`strings` (RE2-safe) rather than LogQL line
filters, avoiding LogQL escaping pitfalls and reusing the existing `LogsClient`
Loki fetch.

**Scoping rule (`service.LevelSpanIDs`).** The focused node's subtree is walked
and non-internal span IDs are collected. Internal spans
(`dagger.io/ui.internal` or the name rules from `ci_steps.go`) are excluded, but
their non-internal descendants are kept — mirroring the UI's log-ownership
rules. `focus == ""` or `focus == root.SpanID` selects the whole trace and
returns **every non-internal span ID** of the tree as a non-nil (possibly
empty) slice — an empty slice means "filter to nothing", while `nil` means "no
span filter" and is only used when the tree is absent (ADR-067; returning `nil`
there leaked internal-span logs). Only internal spans narrow the set:
`dagger.io/ui.encapsulate` is a render-time collapse rule and does not scope
logs (ADR-067). A focus not present in the tree yields `found=false` → HTTP 404.
The walk is depth-capped at `ciMaxAbsoluteDepth` (1024) to bound recursion
(CWE-674).

**Request.** `GET /api/v1/traces/:traceID/search?span_id=<base64>&q=<text>&mode=contains|regex&limit=<n>&cursor=<unixns>&verbose=1&start=<unixns>&end=<unixns>`.
All query params are optional. `mode` defaults to `contains`; anything else is
400. `limit` defaults to 500 and is capped at 2000. `verbose` (`1|true|yes|on`,
case-insensitive) includes `dagger.io/logs.verbose=true` records, which are
hidden by default (ADR-067). The window defaults to **the trace's own window**
(`service.TraceLogWindow`: start + authoritative duration, else the latest
observed span end, else a bounded 1 h default; `now` only while the trace runs),
and `start`/`end` (unix nanos) override it per side. An upstream timeout is 504
and any other upstream failure 502 — never 404 (ADR-068).

**Response.** `{"entries":[{"timestamp":"...","line":"...","span_id":"...","verbose":true}],"next":<unixns>,"counts":{"<span_id>":<n>},"scan":{"scanned":<n>,"complete":<bool>,"reason":"<why>"}}`.
`next` is omitted (0) when Loki is exhausted. `counts` maps each span ID to the
number of matching logs in the scanned window and is returned **only on the
first page** (`cursor == 0`); load-more pages omit it. `verbose` is present
(`omitempty`) only on Dagger `-v` records. `scan` reports how much of the
requested window the scan actually covered — `scanned` raw entries, `complete`
only when every slice of the window was examined, and `reason`
(`page_full|scan_budget|timeout|upstream`, omitted when complete). `counts` is
**exact only when `counts` was requested and `scan.complete` is true**;
otherwise it is a lower bound over the scanned portion, and the UI renders it
`N+` (ADR-069). The client rolls the raw per-span counts up to the visible tree
rows (see §4).

**RE2 safety.** Go's `regexp` is RE2 (linear-time, no catastrophic
backtracking), so the server is authoritative and safe. An invalid pattern is
reported as `domain.ErrInvalidRegex` and mapped to HTTP 400. The client
pre-validates `new RegExp(query)` and shows an inline error without calling the
API; the client-side regex only re-runs over the already-limited (≤ page size)
server results, so a pathological JS regex is a low-risk, best-effort display
path.

### 3. Cursor (not offset) pagination

Loki returns forward-sorted entries; a timestamp cursor is the natural,
stateless pager. `SearchTraceLogs` splits the window into half-open slices of at
most `logQuerySliceWindow` (5 min) and scans them in order — the measured fix for
the long-trace timeout, since a single call spanning the whole window dies at
30 s even with `limit=10` (ADR-068). Slice *i* covers `[a, b)` and is queried as
`[a, b-1]` (Loki's `end` is inclusive), so consecutive slices share exactly the
boundary and no entry is duplicated or skipped. Inside a slice Loki is queried
forward in batches of `logSearchBatch` (1000) raw entries, each batch is sorted
ascending (the per-stream append is not globally sorted), filtered by span set +
text, and a `next` cursor of `lastExaminedTimestamp + 1ns` is returned. The scan
stops when the page is full, when a slice returns a short batch, when the window
end is reached, or when its raw-entry budget is spent (CWE-400). The budget is
adaptive — `clamp(100*limit, 5000, 50000)` raw entries per call (ADR-069) — and
is re-checked **before every Loki call**, so a single dense slice cannot
overshoot it. A `cursor` past the window end returns an empty page with **no
Loki call**. If a slice call fails after entries were gathered, the page is
returned with a resume cursor at the failure point (`nil` error) and
`scan.reason=timeout|upstream`; the sentinel error surfaces only when nothing
was gathered.

On the first page (`IncludeCounts`) the scan keeps going past a full page —
counting for at most `logSearchCountScan` (5000) further raw entries — to count
matching logs per span, while still returning only `limit` entries and anchoring
the cursor at the last *returned* entry. Load-more pages keep the old fast path
(stop as soon as the page fills) and omit `counts`. The response's `scan` field
says which of those paths ran, so a partial `counts` is never mistaken for a
total (ADR-069).

**Boundary limitation (documented).** If more than `limit` entries share the
exact final nanosecond returned in a page, the overflow beyond the page is
picked up by the next cursor only at `lastExaminedTimestamp+1ns`, so
same-nanosecond surplus is dropped. The same rule now applies at each slice
boundary (ADR-068). In practice Dagger log lines carry distinct Loki timestamps;
this is the accepted, stateless pager trade-off.

### 4. UI: drill-down tree + breadcrumb + aggregated log panel

- `ui/src/pipeline/spanTree.ts` holds the shared, pure span-visibility helpers
  (`attrBool`, `isInternalSpanName`, `isInternalSpan`, `isHiddenSpan`,
  `isTransparentSpan`, `visibleChildren`, `flattenVisible`) plus `logText` and
  `highlightSegments`, so `PipelineView` (services/ownership) and `StepTree`
  share one truth.
- `StepTree.vue` keeps `focusPath` (breadcrumb root→focus) and an `expanded`
  set. The list is `visibleChildren(focus)`; a chevron toggles in-place
  expansion, a name click zooms in (pushes onto `focusPath`). Breadcrumb crumbs
  zoom back out.
- `LogPanel.vue` is presentational: it renders the aggregated log page for the
  current focus, a debounced search box, a contains/regex toggle, match count,
  and a "Load more" button. It fetches `/search` with `span_id = focus.span_id`
  (omitted for the root = whole trace).
- **Dedicated focused-step panel.** `StepTree.vue` renders the breadcrumb, then
  a focused-step header (status dot, name, live duration, "logs for this step
  and its descendants" subtitle, collapse chevron), then the `LogPanel`, and
  only then the child rows. The panel is keyed by `focus.span_id`, so a zoom
  remounts it and re-pins to the latest logs. The header names the focus, so the
  panel reads as that step's own log section rather than one global panel at the
  end. Collapsing hides the panel only; the child rows remain.
- **Non-disruptive live refresh.** The `refreshKey` bump (SSE `logs_update` /
  5s poll) calls `refresh()`, which fetches only the strictly-newer tail
  (`cursor = max loaded timestamp + 1ns`) and appends it, deduped by
  `timestamp + span_id + line`. It never clears the list, resets the cursor, or
  jumps the scroll position. Auto-scroll pauses while the user is scrolled up
  (`followLogsPinned` false) or a search is active; appended lines then surface
  a "↓ N new logs" affordance, and scrolling to the bottom, clicking it, or
  clearing the search resumes. A full `resetAndLoad()` (page 1 + counts) runs
  only on deliberate navigation: mount, zoom, query/mode change, retry.
- **Log → step.** Each log line carries a clickable step badge resolved from
  `entry.span_id` via `computeRowOwners(focus)` (the same internal/transparent
  ownership rules as the tree). A non-transparent descendant that is not itself
  a visible row (a deeper sub-span) rolls its logs up to the nearest visible
  row, so every badge and count maps to a row that is on screen. Clicking a
  badge scrolls to and briefly flashes the owning row. Logs that cannot be
  attributed (internal span, empty/unknown span, span outside the focus subtree)
  render a muted "unattributed" badge.
- **Step → logs.** The first search page returns per-span matching counts; the
  client rolls them up to the visible rows and renders a count badge per row.
  Clicking a count badge zooms into that step (the breadcrumb zooms back out).
  Counts are query-aware and consistent with the panel (same server-side match).
- **XSS.** Log text is rendered via `{{ }}` interpolation only; highlight uses
  `<mark>` + text segments, never `v-html`. Badge text is likewise interpolated.

## Alternatives considered

- **Pure client-side search + in-memory paging.** Rejected: capped at the
  1000-line whole-trace fetch, cannot search beyond it.
- **Push span/text filters into LogQL** (`span_id=~"hex1|hex2|..."` +
  `|=`/`|~`). Rejected: label-regex escaping, span-ID base64→hex round-trip, and
  URL length limits for large subtrees; supervisor-side filtering is simpler and
  reuses existing code.
- **Keep the old Steps card alongside the new tree.** Rejected: one cohesive
  tree view avoids duplicated log rendering.
- **Offset-based pagination.** Rejected: Loki has no stable global offset; a
  timestamp cursor is the only reliable forward pager.

## Consequences

- The pipeline view mirrors the Dagger function nesting and can drill to leaves.
- Logs and steps are linked in both directions: log lines carry a step badge
  that scrolls to the owning row, and step rows carry a matching-log count badge
  that zooms in. Un-attributable logs are labeled "unattributed" inline; the
  separate "Unmatched / general logs" card is gone.
- Search is server-side and pages beyond the 1000-line cap; the Services card
  still uses the whole-trace fetch (unchanged).
- Search matches the raw Loki JSON line (not the UI's `logText`-decoded body);
  JSON escaping (`\n`, quotes) can cause rare contains/regex misses. Accepted
  for v1.
- Live search during streaming is non-disruptive: `logs_update`/poll appends
  only the new tail via a forward cursor, deduped, and pauses while the user is
  scrolled up or searching (with a "↓ N new logs" affordance). A result may lag
  a few seconds behind a just-ingested line.
- The SPA shell (`index.html` and extension-less routes) is served
  `Cache-Control: no-cache` so a new deploy's hashed asset names are picked up;
  content-hashed `/assets/*` are served `public, max-age=31536000, immutable`.

## Open questions

- Whether to also page the Services card through `/search` (out of scope for
  #21). The former Unmatched card was removed: un-attributable logs now render
  inline in the panel with an "unattributed" badge, so there is nothing left to
  page separately.
- Whether to match the decoded log body instead of the raw JSON line (would
  require decoding server-side).

## Amendments

**2026-12-14 — #88.** The scan bound and the response shape changed; the
endpoint, scoping rule and cursor contract are unchanged.

- The flat `logSearchMaxScan = 5000` cap described in §3 is replaced by the
  adaptive fill budget `clamp(100*limit, 5000, 50000)`, re-checked before every
  Loki call, with counting past a full page capped at 5000 further entries
  (ADR-069). Under the old cap a root-focus first page scanned only a
  filtered-out prefix and returned nothing.
- The `/search` response gained `scan` (`scanned`, `complete`, `reason`), and
  `counts` is exact only when `scan.complete`; otherwise it is a lower bound
  that the UI renders `N+` ("at least N"). A partial scan that finds nothing
  says "No matches in the scanned portion — load more to continue" instead of
  "no logs".
- The UI's `verbose` switch, already an endpoint param here, is now a persisted
  preference (`?verbose=` in the URL > browser storage > off) rather than
  transient panel state.
- Cross-references: ADR-067 (span set and verbose filter), ADR-068 (trace
  window, slicing, timeout ordering), ADR-069 (fill budget, scan verdict,
  concurrency).