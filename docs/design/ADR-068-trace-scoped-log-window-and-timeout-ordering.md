# ADR-068: Trace-scoped log window, sliced Loki scans, and timeout ordering

- **Status:** accepted
- **Date:** 2026-12-11
- **Deciders:** dagger-kubernetes maintainers
- **Follow-up to:** #87 / ADR-067 (the log panel timed out on long traces)

## Context

After ADR-067 the pipeline log panel still failed on long traces: a 28.8-minute
run (1728094 ms, 1039 spans) showed `Loading logs…` for 30 s, then
`Failed to search logs`. Measured against a live deployment:

- Browser: `AxiosError: timeout of 30000ms exceeded`, and
  `GET …/search?mode=contains&limit=500` ended `net::ERR_ABORTED`.
- Server: `/search?limit=500` answered **502 after 30.1 s**
  (`{"message":"log search failed"}`), `/logs` answered **404 after 30.0 s**
  (`{"message":"logs not found"}`). Both were the same upstream timeout — one
  reported honestly, one disguised as "missing trace".
- Bisecting the window from the trace start: ends ≤ 1580 s returned 200 in
  0.11–0.25 s; ends ≥ 1590 s died at 30 s; and **one query spanning the full
  1728 s window still died with `limit=10`** — the cost is per-request range
  width (Loki merging across the whole range), not the entry count.
- Slicing the same window into 300 s slices: 0.16 / 0.10 / 0.10 / 0.10 / 0.11 /
  0.28 s — 972 entries in 0.9 s total, every call 200.

Three defects produced that:

1. **The log query was never scoped to the trace.** `searchWindow()` defaulted to
   `[now-24h, now]` and `/logs` hardcoded the same window; the UI sent no window
   at all, so every panel load scanned ~24 h of the stream instead of the
   trace's own ~29 min.
2. **Two 30 s timeouts collided** (the Loki `http.Client` timeout and the axios
   instance default), so the browser aborted before the server could answer.
3. **`/logs` mapped any upstream failure to 404**, and `/search` mapped every
   failure to 502, losing the distinction between "timeout" and "unavailable".

## Decision

**1. The default log window is the trace's own window — a function of the
trace, never of the current time.** `service.TraceLogWindow(trace, meta, now)`
resolves it: `start` is the Tempo trace start, falling back to
`trace_meta.StartedAt`; `ok=false` when no start is known anywhere (the caller
then keeps the legacy 24 h fallback). For a **terminal** trace (trace or
`trace_meta` status `success`/`failed`) the end is, in precedence order:

1. `start + duration`, with `trace_meta.DurationMS` authoritative when larger
   than the Tempo-derived duration (ADR-066/067);
2. else `start`, widened to the latest span end observed in the reconstructed
   tree (`traceWindowObservedEnd`: max `start + duration` over every span; a
   start-only span contributes nothing);
3. else `start + logWindowDefaultSpan` (1 h — twice the longest observed run, so
   a real pipeline keeps all its logs while the window stays bounded).

A running (or status-unknown) trace still ends at `now`, and the 24 h wall-clock
fallback survives only when no trace start is known at all. Because the window
never depends on wall-clock time, a pipeline opened days later behaves exactly
like one opened right after the run; **history depth is bounded by retention**
(Loki/Tempo retention on the reference deployment is 48 h), so a pipeline older
than retention has no logs to show regardless of the query window and degrades
honestly (empty entries — not an error loop). The UI mirrors this: it sends the
trace's `start` via `traceWindowNanos`; a terminal trace carries `start` only —
the server resolves the end (nanosecond-exact) via `service.TraceLogWindow` —
and a missing `start_time` omits both.

Explicit `?start=`/`?end=` unix-nanos params still override, **per side**.

**2. Sliced scanning.** `repository.LogsClient` splits any window into
half-open slices of at most `logQuerySliceWindow = 5 min` (`logSlices`,
`lokiSlice`) and issues one `query_range` per slice. Slice *i* covers `[a, b)`
and is queried as `[a, b-1]` because Loki's `end` is inclusive; consecutive
slices share exactly the boundary (`next.Start == prev.End`), so no entry is
duplicated and none is skipped for distinct timestamps. Inside a slice the
existing batch loop still pages with `cursor = lastRawTs + 1`, and the per-call
range never exceeds the slice. Both log paths are sliced: `SearchTraceLogs`
(`/search`) and `QueryTraceLogs` (`/logs`, which previously made one full-window
call — exactly the call that timed out). Termination: the `cursor > end` guard
returns an empty page with **zero Loki calls**, and the scan stops at the window
end, bounded by the adaptive fill budget `clamp(100*limit, 5000, 50000)` raw
entries re-checked before every Loki call (ADR-069 — this replaced the flat
`logSearchMaxScan = 5000`), the slice count, and the scan deadline.

**3. Partial-page degradation.** If a slice call fails mid-scan, the scan returns
the entries gathered so far with `Next` set to the failure point
(`pageAnchorTs+1` when the page already filled, else the current cursor), so a
retry resumes exactly there. A partial page with a resume cursor is strictly
more useful than an error, and the UI already follows `next`. The page reports
why it stopped in `scan`: `scan.reason = timeout` (query deadline) or `upstream`
(other Loki failure), and `scan.complete = false`. At least one examined raw
entry is enough to return such a degraded page — even when it contains **no
match** — because the resume cursor plus the reason is more useful than an
error that hides the fact that part of the window was read. The sentinel error
surfaces only when nothing at all was gathered. `Scan.Complete` is the
discriminator between "the whole window was covered" and "the scan was cut
short" (ADR-069), so a caller never mistakes a truncated page's `counts` for a
total.

**4. Timeout ordering — the browser always sees the server's verdict.** All
four are hardcoded, not config keys: the ordering is an invariant coupled to
the UI constant, so making it operator-tunable would let a config edit break it
(`NewLogsClient` already hardcoded its timeout with no config key).

| Deadline | Value | Where |
|---|---|---|
| Per-Loki-call timeout | 20 s | `repository.lokiHTTPTimeout` (`NewLogsClient`) — bounds each sliced call |
| Whole `/search` scan | 25 s | `handler.traceSearchDeadline` — bounds the whole sliced scan |
| Whole `/logs` fetch | 25 s | `repository.logsFetchDeadline` (`log_store.go`) — bounds one `QueryTraceLogs` scan |
| UI request timeout (`/search`, `/logs` only) | 60 s | `ui/app/api/client.ts` `logRequestTimeoutMs` |

Ordering: **20 s ≤ 25 s < 60 s**. Hertz runs with no read/write timeout, so the
server never cuts first, and the ingress default `proxy_read_timeout` (60 s) is
above the server deadline. With slices answering in 0.10–0.28 s the budget is
generous; the values are kept (not lowered) so a single pathological slice still
gets a full chance.

**5. Honest status mapping.** Two stdlib sentinels in `domain` —
`ErrLogQueryTimeout` and `ErrLogUpstreamUnavailable` — are wrapped by the
repository (`isDeadlineErr` detects a context deadline, an OS deadline, or a
`*url.Error` timeout, since `http.Client.Timeout` is not reliably
`context.DeadlineExceeded`). One handler helper, `writeLogError`, maps them for
both endpoints: invalid regex → **400**, query deadline → **504** (`log query
timed out; narrow the window with start/end and retry`), other upstream failure
→ **502** (`log storage unavailable; retry shortly`), anything else → **502**
with the endpoint's message. An upstream timeout is never a 404; `/search` keeps
its 404 for an unknown trace/span, and `/logs` no longer 404s on upstream errors
(`authorizeTrace` already 404s unknown traces for non-admins).

## Alternatives considered

- **Raise the 30 s timeouts.** Rejected: measured — a full-window query fails at
  30 s even with `limit=10`, so no timeout above 30 s is bounded.
- **Auto-narrow the window server-side** (e.g. cap at N minutes from the trace
  start). Rejected: silently drops the tail of a long run; the sliced scan
  returns the whole window instead.
- **Lower `logSearchMaxScan`.** Rejected: the cap was never the problem (the
  entry-bounded query timed out too); slicing the *range* is the fix.
- **Return `time.Now()` as the end for a terminal trace without a duration.**
  Rejected: the window must be a function of the trace; a wall-clock end makes
  the same pipeline behave differently days later. The observed span end, then
  the bounded default, are trace-stable.
- **Map a timeout onto `context.DeadlineExceeded` only.** Rejected: an
  `http.Client.Timeout` expiry surfaces as `*url.Error` with a timeout flag, not
  reliably `context.DeadlineExceeded` across Go versions.
- **Expose the three deadlines as config keys.** Rejected (see 4).

## Consequences

- A 29-minute trace costs ~6 Loki calls instead of 1, each 0.10–0.28 s
  (0.9 s measured); bounded by `ceil(window/5min)+1` slices (≤ 289 for the 24 h
  fallback), the adaptive fill budget (ADR-069), and the 25 s deadline. Empty
  slices are single cheap calls.
- The pre-existing same-nanosecond caveat (ADR-038 §3: surplus entries sharing
  the final returned timestamp are dropped) now also applies at slice
  boundaries; distinct-timestamp entries are provably neither duplicated nor
  skipped.
- `/logs` honours the `start`/`end`/`limit` params the CI wrapper always sent
  (they were silently ignored) and may return a partial list with a nil error
  when a late slice fails; the wrapper re-polls, so this is strictly better than
  a hard failure.
- `domain.LogRepository`, the cursor contract, `logSearchBatch`, the verbose
  filter and the encapsulate behaviour are unchanged. The scan *bound* is no
  longer the flat `logSearchMaxScan = 5000`: it is the adaptive budget of
  ADR-069 (see Amendments).
- Deployment is generic: no hostnames, cluster names or live trace IDs appear in
  tracked files; tests use synthetic IDs and fixed timestamps.

## Amendments

**2026-12-14 — #88.** The window and timeout-ordering decisions here are
unchanged; only the scan bound and the partial-page contract moved.

- §2's "bounded additionally by `logSearchMaxScan = 5000`" is replaced by the
  adaptive fill budget `clamp(100*limit, 5000, 50000)` re-checked **before every
  Loki call**, plus a 5000-entry cap on counting past a full page (ADR-069).
  The flat cap could exhaust its budget on engine-internal lines at root focus
  before reaching a single match.
- §3's partial page is now returned as soon as **at least one raw entry was
  examined**, even with no match, carrying `scan.reason = timeout|upstream` and
  a resume cursor. Previously an empty partial page was indistinguishable from
  an exhausted window.
- `Scan.Complete` (ADR-069) is the discriminator between "the whole traced
  window was covered" and "the scan was interrupted": a `false` value means the
  returned entries and `counts` describe only the scanned portion, and the
  client should continue with `next` rather than conclude there are no matches.

## Cross-references

- ADR-038 — the search endpoint, cursor contract and scoping rule this amends.
- ADR-066 — the terminal-status invariant and duration backfill.
- ADR-067 — the span-set/verbose/encapsulate behaviour kept unchanged here.
- ADR-069 — the adaptive fill budget, `scan` verdict, and per-process scan
  concurrency bound this ADR's scan now defers to.
