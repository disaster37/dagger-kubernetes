import type { ExecEnvVar, ExecInfo, LogSearchMode, LogSearchRequest, MountInfo, SpanNode, TraceLogEntry } from '~/api/types'

// Internal-span name rules, ported from internal/service/ci_steps.go
// (internalSpanPrefixes/internalSpanExact) so the pipeline UI folds the same
// engine transport spans the CI step builder does. Kept in sync manually.
export const INTERNAL_SPAN_PREFIXES = [
  'GET ', 'POST ', 'PUT ', 'DELETE ', 'PATCH ', 'HEAD ', 'OPTIONS ',
  'Read ', 'Write ', 'Query.', 'Address.', 'parsing ',
] as const
export const INTERNAL_SPAN_EXACT = new Set<string>(['connect'])

export function isInternalSpanName(name: string): boolean {
  return INTERNAL_SPAN_PREFIXES.some((p) => name.startsWith(p)) || INTERNAL_SPAN_EXACT.has(name)
}

export function attrBool(n: SpanNode, key: string): boolean {
  return n.attributes?.[key] === 'true'
}

// A span is internal noise (its logs are dropped) when Dagger marks it
// internal or its name matches the CI internal-span rules.
export function isInternalSpan(n: SpanNode): boolean {
  return attrBool(n, 'dagger.io/ui.internal') || isInternalSpanName(n.name)
}

// A span is hidden from the tree when it is internal noise or encapsulated.
export function isHiddenSpan(n: SpanNode): boolean {
  return isInternalSpan(n) || attrBool(n, 'dagger.io/ui.encapsulated')
}

// A transparent span is hidden but its logs belong to the nearest visible
// ancestor (passthrough promotes children; encapsulated hides the node).
export function isTransparentSpan(n: SpanNode): boolean {
  return attrBool(n, 'dagger.io/ui.passthrough') || attrBool(n, 'dagger.io/ui.encapsulated')
}

// A span carrying dagger.io/ui.encapsulate hides its CHILDREN by default:
// they are never promoted to this level (contrast ui.encapsulated, which
// hides the span itself but still promotes its children, and
// ui.passthrough, which promotes them).
export function isEncapsulateSpan(n: SpanNode): boolean {
  return attrBool(n, 'dagger.io/ui.encapsulate')
}

export interface DisplaySpan {
  node: SpanNode
  depth: number
}

// visibleChildren returns the direct children of nodes after passthrough
// promotion and internal-span folding (port of the old topLevelSpans).
//
// A passthrough/internal node that carries a meaningful exec is kept visible in
// place (its exec details — notably the exit code — would otherwise be erased),
// and any promoted child whose exec command equals the node's is deduplicated
// away so the command is not shown twice.
export function visibleChildren(nodes: SpanNode[]): SpanNode[] {
  const out: SpanNode[] = []
  for (const n of nodes) {
    if (isEncapsulateSpan(n)) {
      // Children of an encapsulate span are hidden by default and must never be
      // promoted to this level (a filesync child must not become a top-level row).
      if (!isHiddenSpan(n)) out.push(n)
      continue
    }
    if (attrBool(n, 'dagger.io/ui.passthrough') || isInternalSpan(n)) {
      const promoted = visibleChildren(n.children)
      if (hasMeaningfulExec(n)) {
        out.push(n)
        out.push(...promoted.filter((c) => !sameCommand(c.exec, n.exec)))
      } else {
        out.push(...promoted)
      }
    } else {
      out.push(n)
    }
  }
  return out
}

// hasMeaningfulExec reports whether a span carries an exec view-model worth
// showing (a command, a declared entrypoint, env, workdir/user on a
// non-internal span, or a non-zero/failed exit code). The entrypoint case
// keeps an internal Container.withEntrypoint span visible so its content is not
// hidden, while an internal config-only span (Container.withWorkdir/withUser)
// stays folded; it mirrors service.HasMeaningfulExec one-for-one (parity test:
// span-tree.mjs).
export function hasMeaningfulExec(n: SpanNode): boolean {
  const exec = n.exec
  if (!exec) return false
  if (exec.args && exec.args.length > 0) return true
  if (exec.entrypoint && exec.entrypoint.length > 0) return true
  if (exec.env && exec.env.length > 0) return true
  // cwd/user alone only make a NON-internal span meaningful: a hidden config
  // span (internal Container.withWorkdir/withUser) is not a user step and must
  // stay folded (mirrors service.HasMeaningfulExec one-for-one).
  if (!isInternalSpan(n) && (exec.cwd || exec.user)) return true
  if (exec.exit_code !== null && exec.exit_code !== undefined) {
    return exec.exit_code !== 0 || n.status === 'failed'
  }
  return false
}

// execLogPairParent returns the parent span whose logs belong to focus when the
// 1.0-beta engine splits an exec into a Container.withExec definition span and
// an inner exec.run span: stdout/stderr are logged on the parent withExec, not
// on exec.run. Pairing requires the same non-empty dagger.io/dag.digest (or
// the same derived command when no digest is present). Mirrors
// service.execLogPairParent one-for-one.
export function execLogPairParent(focus: SpanNode | null | undefined, parent: SpanNode | null | undefined): SpanNode | null {
  if (!focus || !parent) return null
  if (focus.name.trim().toLowerCase() !== 'exec.run') return null
  const parentName = parent.name.toLowerCase()
  if (!parentName.includes('withexec') || parentName.includes('resume')) return null
  const da = (focus.attributes?.['dagger.io/dag.digest'] ?? '').trim()
  const db = (parent.attributes?.['dagger.io/dag.digest'] ?? '').trim()
  if (da || db) return da.length > 0 && da === db ? parent : null
  return sameCommand(focus.exec, parent.exec) ? parent : null
}

// sameCommand reports whether two exec view-models describe the same command
// line (used to deduplicate a passthrough leaf against its visible child).
function sameCommand(a: ExecInfo | null | undefined, b: ExecInfo | null | undefined): boolean {
  const aa = a?.args ?? (a?.command ? [a.command] : [])
  const bb = b?.args ?? (b?.command ? [b.command] : [])
  if (aa.length === 0 || bb.length === 0) return false
  if (aa.length !== bb.length) return false
  for (let i = 0; i < aa.length; i++) {
    if (aa[i] !== bb[i]) return false
  }
  return true
}

// computeRowOwners maps every span in focus's subtree to the span_id of the
// visible row (a direct visible child of focus) that owns its logs. Spans that
// roll up to focus itself map to focus.span_id. Internal spans are omitted
// (their logs are "unattributed"). When focus is an exec.run paired with its
// Container.withExec parent (execLogPairParent), the parent span is mapped to
// focus too because the engine logs that exec's stdout/stderr on the parent.
// Mirrors the old ownerBySpanID/passthrough rules (internal first, then
// transparent), except that a non-transparent span which is not itself a
// visible row (a deeper descendant) rolls its logs up to the nearest visible
// row instead of owning them: the row is the only thing on screen, so its
// badge/count must cover the whole subtree. A collapsed
// (dagger.io/ui.encapsulate) row participates as a normal row, so its hidden
// descendants inherit its owner rather than rendering "unattributed".
export function computeRowOwners(focus: SpanNode, parent?: SpanNode | null): Map<string, string> {
  const map = new Map<string, string>()
  map.set(focus.span_id, focus.span_id)
  if (execLogPairParent(focus, parent)) {
    map.set(parent!.span_id, focus.span_id)
  }
  const rowIDs = new Set(visibleChildren(focus.children).map((r) => r.span_id))
  const assign = (n: SpanNode, rowOwner: string) => {
    if (isInternalSpan(n)) {
      // Internal noise: no ownership entry of its own, its subtree rolls up.
      for (const c of n.children) assign(c, rowOwner)
      return
    }
    if (isTransparentSpan(n)) {
      map.set(n.span_id, rowOwner)
      for (const c of n.children) assign(c, rowOwner)
      return
    }
    // A non-transparent span owns its row when it is one (visibleChildren keeps
    // an encapsulate span visible and collapses only its children), so the whole
    // subtree inherits this owner. Attribution deliberately ignores
    // dagger.io/ui.encapsulate: collapsing hides rows, never log lines, so a
    // descendant of a collapsed span still shows that row's badge instead of
    // "unattributed" (issue #87).
    const owner = rowIDs.has(n.span_id) ? n.span_id : rowOwner
    map.set(n.span_id, owner)
    for (const c of n.children) assign(c, owner)
  }
  for (const c of focus.children) assign(c, focus.span_id)
  return map
}

// formatCount renders a badge count compactly for large values.
export function formatCount(n: number): string {
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(1)}m`
  if (n >= 1000) return `${(n / 1000).toFixed(1)}k`
  return String(n)
}

// formatMatchCount renders a match badge; a partial scan can only prove a
// lower bound on the real count, so it is marked with a trailing "+".
export function formatMatchCount(count: number, complete: boolean): string {
  return complete ? formatCount(count) : `${formatCount(count)}+`
}

// logSearchEmptyHint explains an empty result set. A partial scan may still
// hide matches, so it points at "Load more" instead of claiming there are none.
export function logSearchEmptyHint(query: string, hasMore: boolean, complete: boolean): string {
  if (!complete && hasMore) return 'No matches in the scanned portion — load more to continue'
  if (query) return 'No matching logs'
  if (!complete) return 'No logs found in the scanned portion'
  return 'No logs for this level'
}

// --- Log entry helpers ----------------------------------------------------

// entryKey returns a stable dedupe key for a log entry. Timestamp alone is not
// unique enough (same-nanosecond lines, the refresh cursor re-sending a boundary
// line), so key on the full identity: timestamp + span_id + raw line.
export function entryKey(e: TraceLogEntry): string {
  return `${e.timestamp}\u0000${e.span_id ?? ''}\u0000${e.line}`
}

// maxEntryTimestampNanos returns the max timestamp among entries as unix nanos
// (0 when empty). JS Date.parse has millisecond precision, so the caller adds
// +1ns and relies on entryKey dedupe to drop any boundary re-fetch.
export function maxEntryTimestampNanos(entries: TraceLogEntry[]): number {
  let max = 0
  for (const e of entries) {
    const t = Date.parse(e.timestamp)
    if (!Number.isNaN(t)) max = Math.max(max, t * 1_000_000)
  }
  return max
}

// flattenVisibleChildren walks a node's direct children, promoting passthrough
// spans and hiding internal/encapsulated spans (counting the latter as hidden).
// Unlike flattenVisible it does not include the node itself, so it is the right
// helper for an in-place "expand this row" view.
export function flattenVisibleChildren(node: SpanNode): { spans: DisplaySpan[]; hidden: number } {
  const result = { spans: [] as DisplaySpan[], hidden: 0 }
  for (const child of node.children) {
    const r = flattenVisible(child, 0)
    result.spans.push(...r.spans)
    result.hidden += r.hidden
  }
  return result
}

// findSpanByID returns the first node with the given span ID in the subtree
// rooted at node (depth-first), or null when absent. Used to re-resolve the
// breadcrumb against a refreshed tree so live updates keep the user's focus.
export function findSpanByID(node: SpanNode | null, spanID: string): SpanNode | null {
  if (!node) return null
  if (node.span_id === spanID) return node
  for (const child of node.children) {
    const found = findSpanByID(child, spanID)
    if (found) return found
  }
  return null
}

// flattenVisible walks a node's subtree, promoting passthrough spans and
// hiding internal/encapsulated spans (counting the latter as hidden). A
// passthrough/internal node carrying a meaningful exec is kept visible in place
// (so the failed command + exit code survive), and promoted children whose exec
// command duplicates the node's are filtered out.
export function flattenVisible(node: SpanNode, depth: number): { spans: DisplaySpan[]; hidden: number } {
  if (isEncapsulateSpan(node)) {
    // Children hidden/collapsed, never promoted; count the whole subtree hidden.
    const hidden = countSubtree(node.children ?? [])
    if (isHiddenSpan(node) || attrBool(node, 'dagger.io/ui.passthrough')) {
      if (hasMeaningfulExec(node)) {
        const hiddenSelf = isHiddenSpan(node) && !attrBool(node, 'dagger.io/ui.passthrough') ? 1 : 0
        return { spans: [{ node, depth } as DisplaySpan], hidden: hidden + hiddenSelf }
      }
      return { spans: [], hidden: hidden + (isHiddenSpan(node) ? 1 : 0) }
    }
    return { spans: [{ node, depth } as DisplaySpan], hidden }
  }
  if (attrBool(node, 'dagger.io/ui.passthrough') || isHiddenSpan(node)) {
    const promoted: DisplaySpan[] = []
    let hidden = 0
    for (const child of node.children) {
      const r = flattenVisible(child, depth)
      promoted.push(...r.spans)
      hidden += r.hidden
    }
    if (hasMeaningfulExec(node)) {
      // Non-passthrough hidden nodes count as hidden even when kept for their
      // exec detail (their name is a hidden transport span).
      const hiddenSelf = !attrBool(node, 'dagger.io/ui.passthrough') && isHiddenSpan(node) ? 1 : 0
      const deduped = promoted.filter((s) => !sameCommand(s.node.exec, node.exec))
      return { spans: [{ node, depth } as DisplaySpan, ...deduped], hidden: hidden + hiddenSelf }
    }
    if (!attrBool(node, 'dagger.io/ui.passthrough') && isHiddenSpan(node)) hidden += 1
    return { spans: promoted, hidden }
  }
  const result = { spans: [{ node, depth } as DisplaySpan], hidden: 0 }
  for (const child of node.children) {
    const r = flattenVisible(child, depth + 1)
    result.spans.push(...r.spans)
    result.hidden += r.hidden
  }
  return result
}

// countSubtree returns the number of spans in a subtree (used to count the
// hidden children of an encapsulate span).
function countSubtree(nodes: SpanNode[]): number {
  let n = 0
  const walk = (list: SpanNode[]) => {
    for (const c of list) {
      n++
      walk(c.children ?? [])
    }
  }
  walk(nodes)
  return n
}

// --- Exec view-model helpers ----------------------------------------------

// formatArgv renders an exec's full command line (program + args) for display,
// shell-quoting any argument that contains whitespace or shell metacharacters
// so multi-word `-c` scripts stay readable and copy-pasteable.
export function formatArgv(exec: ExecInfo): string {
  const parts = exec.args && exec.args.length > 0 ? exec.args : exec.command ? [exec.command] : []
  return parts.map(quoteArg).join(' ')
}

// formatEntrypoint renders a declared withEntrypoint argv for display, quoting
// like formatArgv so a multi-word entrypoint stays readable and copy-pasteable.
export function formatEntrypoint(entrypoint: string[]): string {
  return entrypoint.map(quoteArg).join(' ')
}

// shellMeta matches characters that need quoting in a POSIX shell word.
const SHELL_META = /[\s"'`$&|;<>()*?{}[\]!#~=\\]/

function quoteArg(arg: string): string {
  if (arg === '') return "''"
  if (!SHELL_META.test(arg)) return arg
  // Prefer single quotes; escape an embedded single quote as '\''.
  return `'${arg.replace(/'/g, "'\\''")}'`
}

// formatEnvInline renders an exec's env vars as a one-line summary, e.g.
// `FOO=bar-value BAZ=<secret>`.
export function formatEnvInline(env: ExecEnvVar[]): string {
  return env.map((e) => `${e.name}=${e.is_secret ? '<secret>' : (e.value ?? '')}`).join(' ')
}

// cacheMountName is the display name of a withMountedCache mount: the cache's
// name when the engine exposes one, otherwise an explicit placeholder. The beta
// engine names the cache with an object reference that carries no dagql literal,
// so the name is empty today — the placeholder makes that absence visible
// instead of rendering a blank cell (see ADR-074 "upstream follow-ups").
export function cacheMountName(m: MountInfo): string {
  return m.name && m.name.length > 0 ? m.name : '<unnamed cache>'
}

// cacheMountLabel renders one mount as `name → path [sharing]`, the single-line
// form used by the step tree.
export function cacheMountLabel(m: MountInfo): string {
  const sharing = m.sharing ? ` [${m.sharing}]` : ''
  return `${cacheMountName(m)} → ${m.path}${sharing}`
}

// hiddenCacheMountLimit caps the mount labels rendered for one row; a
// pathological trace can mount hundreds of caches and the detail must stay
// readable. The remainder is only counted.
export const hiddenCacheMountLimit = 20

// hiddenCacheMountScanCap bounds the subtree walk, so a tree with tens of
// thousands of hidden spans cannot stall a render.
export const hiddenCacheMountScanCap = 2000

// HiddenCacheMounts is the outcome of collectHiddenCacheMounts: the distinct
// mount labels hidden below a row (capped for display), the real total and
// whether the walk stopped at the scan cap instead of covering the subtree.
export interface HiddenCacheMounts {
  labels: string[]
  total: number
  truncated: boolean
}

// collectHiddenCacheMounts gathers the cache mounts of the spans that are NOT
// rendered below root — internal, passthrough, encapsulated, or inside a
// collapsed row — so a row's detail can show them WITHOUT making those spans
// visible and without touching the folding rules. This is the case of a
// mount-only `withMountedCache` span: it stays folded (hasMeaningfulExec is
// false for a mount-only exec) yet its mount is real data the user asked for.
//
// A label already carried by a rendered span is dropped, so the block never
// duplicates what zooming into the row shows. Purely presentational: it changes
// neither visibleChildren/flattenVisible nor hasMeaningfulExec/LevelSpanIDs,
// and therefore no log scope.
export function collectHiddenCacheMounts(root: SpanNode): HiddenCacheMounts {
  const rendered = new Set<string>([root.span_id])
  for (const entry of flattenVisibleChildren(root).spans) rendered.add(entry.node.span_id)

  const visible = new Set<string>()
  const hidden = new Set<string>()
  let scanned = 0
  let truncated = false
  const walk = (n: SpanNode): void => {
    if (scanned >= hiddenCacheMountScanCap) {
      truncated = true
      return
    }
    scanned++
    const target = rendered.has(n.span_id) ? visible : hidden
    for (const m of n.exec?.mounts ?? []) target.add(cacheMountLabel(m))
    for (const c of n.children ?? []) walk(c)
  }
  walk(root)

  const labels = [...hidden].filter((label) => !visible.has(label))
  return { labels: labels.slice(0, hiddenCacheMountLimit), total: labels.length, truncated }
}

// findSpanPathByID returns the breadcrumb path (root → node) to the span with
// the given id, or null when absent. Used to zoom a sub-span into focus.
export function findSpanPathByID(node: SpanNode | null, spanID: string): SpanNode[] | null {
  if (!node) return null
  if (node.span_id === spanID) return [node]
  for (const child of node.children) {
    const sub = findSpanPathByID(child, spanID)
    if (sub) return [node, ...sub]
  }
  return null
}

// exitCodeTone maps an exit code to a badge tone: 0 = success, non-zero =
// error, null/undefined (still running or unknown) = muted.
export function exitCodeTone(code: number | null | undefined): 'success' | 'error' | 'muted' {
  if (code === null || code === undefined) return 'muted'
  return code === 0 ? 'success' : 'error'
}

// --- Duration helpers -----------------------------------------------------

export function spanStartMs(n: SpanNode): number {
  const t = Date.parse(n.start_time)
  return Number.isNaN(t) ? 0 : t
}

export function spanEndMs(n: SpanNode): number {
  const start = spanStartMs(n)
  const duration = n.duration_ms || (n.duration_ns ? n.duration_ns / 1e6 : 0)
  if (!start || duration <= 0) return 0 // start-only span: no synthetic end
  return start + duration
}

// subtreeDuration measures the wall-clock time spanned by a node and all of
// its descendants (some Dagger spans, e.g. "connect", have no end time but
// their children do). Start-only spans contribute no window at all, and the
// children of an encapsulate span are excluded (they are hidden).
export function subtreeDuration(node: SpanNode): number {
  let minStart = Infinity
  let maxEnd = 0
  const walk = (n: SpanNode) => {
    const e = spanEndMs(n)
    if (e) {
      // Start-only spans contribute no window (no synthetic end).
      const s = spanStartMs(n)
      if (s) minStart = Math.min(minStart, s)
      maxEnd = Math.max(maxEnd, e)
    }
    const kids = isEncapsulateSpan(n) ? [] : (n.children ?? [])
    for (const c of kids) walk(c)
  }
  walk(node)
  if (minStart === Infinity || maxEnd <= minStart) return node.duration_ms || 0
  return Math.round(maxEnd - minStart)
}

// traceDurationMs is the duration to render for a trace's ROOT row: the
// authoritative trace duration for a finished trace (never a subtree max, which
// can include late hidden spans), ticking live while running.
export function traceDurationMs(
  trace: { status: string; start_time: string; duration_ms: number },
  now: number,
): number {
  if (trace.status !== 'running') return trace.duration_ms || 0
  const start = Date.parse(trace.start_time)
  if (Number.isNaN(start)) return trace.duration_ms || 0
  return Math.max(0, now - start)
}

// isTerminalTraceStatus reports whether a trace status means the run finished.
// Mirrors internal/service isTerminalStatus (success|failed): a terminal trace
// has no span left in flight, whatever an individual span record claims.
export function isTerminalTraceStatus(status: string | null | undefined): status is 'success' | 'failed' {
  return status === 'success' || status === 'failed'
}

// displayStatus is the status to render for a span. A span still marked
// "running" in a terminal trace shows the trace status, because the Dagger CLI
// never exported its finish record (see liveSpanDuration).
export function displayStatus(node: SpanNode, traceStatus?: string): string {
  if (node.status === 'running' && isTerminalTraceStatus(traceStatus)) return traceStatus
  return node.status
}

// liveSpanDuration ticks upward for a running span (now − start_time) and
// freezes at the stored subtree wall-clock once finished. A span still marked
// "running" in a terminal trace is frozen too: its finish record never arrived,
// so there is nothing to animate. traceStatus is optional; omitting it keeps the
// live behaviour for callers that have no trace at hand. Returns ms.
export function liveSpanDuration(node: SpanNode, now: number, traceStatus?: string): number {
  if (node.status !== 'running' || isTerminalTraceStatus(traceStatus)) return subtreeDuration(node)
  const start = spanStartMs(node)
  if (!start) return node.duration_ms || 0
  return Math.max(0, now - start)
}

export function formatDuration(ms: number | null | undefined): string {
  if (!ms || ms <= 0) return '-'
  const s = ms / 1000
  if (s < 60) return `${s.toFixed(1)}s`
  const m = Math.floor(s / 60)
  return `${m}m ${(s % 60).toFixed(0)}s`
}

// --- Log search helpers ---------------------------------------------------

// TraceWindowLike is the subset of a trace view-model the log window needs.
export interface TraceWindowLike {
  status: string
  start_time: string
  duration_ms: number
}

// traceWindowNanos is the [start, end] log window (unix nanos) the panel sends:
// the trace's OWN window, never a wall-clock lookback, so a pipeline opened days
// later behaves exactly like one opened now. A terminal trace sends its start
// only and lets the server resolve the end (`service.TraceLogWindow`): the
// browser only knows start_time and duration_ms at millisecond precision, so
// computing start + duration here would clip up to 1 ms of the real tail the
// server derives from the nanosecond trace start. A running trace ends at now; a
// missing start_time omits both and lets the server fall back to its own
// resolution.
export function traceWindowNanos(trace: TraceWindowLike, now: number): { start?: number; end?: number } {
  const start = Date.parse(trace.start_time)
  if (Number.isNaN(start)) return {}
  const startNs = start * 1_000_000
  if (!isTerminalTraceStatus(trace.status)) return { start: startNs, end: now * 1_000_000 }
  return { start: startNs }
}

// buildLogSearchParams assembles the /search request, carrying the trace window.
export function buildLogSearchParams(
  trace: TraceWindowLike,
  opts: { spanID?: string; q?: string; mode: LogSearchMode; limit: number; cursor?: number; verbose?: boolean },
  now: number,
): LogSearchRequest {
  return {
    ...traceWindowNanos(trace, now),
    span_id: opts.spanID,
    q: opts.q,
    mode: opts.mode,
    limit: opts.limit,
    cursor: opts.cursor,
    verbose: opts.verbose,
  }
}

// logSearchErrorMessage reduces an axios failure to the actionable cause: the
// server's own message when present (504/502/400…), a timeout line for
// ECONNABORTED, else the generic 'Failed to search logs'.
export function logSearchErrorMessage(err: unknown): string {
  const e = err as
    | { code?: string; response?: { status?: number; data?: { message?: string } } }
    | null
    | undefined
  const message = e?.response?.data?.message
  if (typeof message === 'string' && message !== '') return message
  if (e?.code === 'ECONNABORTED' || e?.code === 'ETIMEDOUT') {
    return 'Log search timed out; narrow the window with start/end and retry.'
  }
  return 'Failed to search logs'
}

// --- Log text rendering ---------------------------------------------------

interface LogJSON {
  body?: unknown
  attributes?: { stdio?: { stream?: number; eof?: boolean } }
}

// Loki stores each log record as a JSON object; extract the human-readable
// `body` field when present, strip ANSI colour escapes and a leading
// "Stdout:"/"Stderr:" stream prefix, and keep the payload. Returns null only
// for empty/whitespace-only records (including stdio.eof markers) so the
// renderer can skip them without hiding content-bearing exec/RUN output.
export function logText(line: string): string | null {
  let text = line
  try {
    const obj = JSON.parse(line) as LogJSON
    if (obj && typeof obj.body === 'string') text = obj.body
  } catch {
    // not JSON; render the raw line
  }

  text = text.replace(/\u001b\[[0-9;]*m/g, '')
  text = text.replace(/^(Stdout|Stderr):\s*\n?/, '')

  if (text.trim() === '') return null

  text = text.replace(/\n+$/, '')

  // The Dagger engine serialises verbose progress payloads (module schemas,
  // telemetry graphs) as JSON-quoted base64 protobufs in the log body. Those
  // are binary, not human-readable, so decode base64 that is valid UTF-8 text
  // and collapse binary payloads to a placeholder instead of rendering base64.
  let candidate = text.trim()
  if (candidate.length > 2 && candidate.startsWith('"') && candidate.endsWith('"')) {
    try {
      const inner = JSON.parse(candidate)
      if (typeof inner === 'string') candidate = inner
    } catch {
      // keep the quoted candidate as-is
    }
  }
  if (isBase64(candidate)) {
    const decoded = decodeBase64UTF8(candidate)
    if (decoded === null || hasBinaryControlChars(decoded)) return '[binary log data]'
    return decoded
  }
  return text
}

// hasBinaryControlChars reports whether decoded text contains control
// characters that a human log line never uses (NUL, ESC, other C0 controls
// except tab/newline/CR, DEL). Protobuf payloads base64-encoded in the log
// body often stay valid UTF-8 while carrying these bytes; without this check
// they would render as raw `xxh3:… Container.withExec` garbage instead of the
// binary placeholder.
function hasBinaryControlChars(s: string): boolean {
  return /[\u0000-\u0008\u000B\u000C\u000E-\u001F\u007F]/.test(s)
}

function isBase64(s: string): boolean {
  if (s.length < 8 || s.length % 4 !== 0) return false
  return /^[A-Za-z0-9+/]+={0,2}$/.test(s)
}

function decodeBase64UTF8(s: string): string | null {
  try {
    const bin = atob(s)
    const bytes = new Uint8Array(bin.length)
    for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i)
    return new TextDecoder('utf-8', { fatal: true }).decode(bytes)
  } catch {
    return null
  }
}

export interface HighlightSegment {
  text: string
  match: boolean
}

// highlightSegments splits text into alternating non-match/match segments for
// the given query. Contains mode is a case-sensitive literal split; regex mode
// uses the (already server-validated) pattern. Returns a single non-match
// segment when the query is empty or does not match. Never returns HTML: the
// caller renders segments with interpolation + <mark> (no v-html).
export function highlightSegments(text: string, query: string, mode: LogSearchMode): HighlightSegment[] {
  if (!query) return [{ text, match: false }]

  if (mode === 'regex') {
    let re: RegExp
    try {
      re = new RegExp(query, 'g')
    } catch {
      return [{ text, match: false }]
    }
    return splitByRegex(text, re)
  }

  const segments: HighlightSegment[] = []
  let index = 0
  while (index < text.length) {
    const found = text.indexOf(query, index)
    if (found === -1) {
      segments.push({ text: text.slice(index), match: false })
      break
    }
    if (found > index) segments.push({ text: text.slice(index, found), match: false })
    segments.push({ text: text.slice(found, found + query.length), match: true })
    index = found + query.length
  }
  return segments.length > 0 ? segments : [{ text, match: false }]
}

function splitByRegex(text: string, re: RegExp): HighlightSegment[] {
  const segments: HighlightSegment[] = []
  let last = 0
  let m: RegExpExecArray | null
  while ((m = re.exec(text)) !== null) {
    if (m[0] === '') {
      // Zero-width match: advance to avoid an infinite loop.
      re.lastIndex++
      continue
    }
    if (m.index > last) segments.push({ text: text.slice(last, m.index), match: false })
    segments.push({ text: m[0], match: true })
    last = m.index + m[0].length
  }
  if (last < text.length) segments.push({ text: text.slice(last), match: false })
  return segments.length > 0 ? segments : [{ text, match: false }]
}