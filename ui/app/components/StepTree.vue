<template>
  <div class="step-tree">
    <div v-if="!root" class="empty">
      {{ emptyMessage }}
    </div>
    <template v-else>
      <UBreadcrumb :items="breadcrumbItems" separator-icon="i-lucide-chevron-right" class="border-b border-default py-2">
        <template #item="{ item, index }">
          <UButton
            variant="link"
            color="neutral"
            :class="{ 'font-semibold': index === focusPath.length - 1 }"
            @click="zoomTo(index)"
          >
            {{ item.label }}
          </UButton>
        </template>
      </UBreadcrumb>

      <div class="flex items-center gap-2.5 px-2 pt-2.5 pb-1">
        <span :class="['dot', `dot-${focusStatus}`]"></span>
        <span class="focus-name">{{ focus?.name || focus?.span_id }}</span>
        <span class="focus-duration">{{ focus ? formatDuration(focusDuration) : '' }}</span>
        <span class="focus-sub">logs for this step and its descendants</span>
        <UButton
          variant="ghost"
          color="neutral"
          size="xs"
          square
          :icon="panelOpen ? 'i-lucide-chevron-down' : 'i-lucide-chevron-right'"
          @click="panelOpen = !panelOpen"
        />
      </div>

      <div v-if="focusExec" class="exec-block">
        <div v-if="focusCommand" class="exec-command" title="Click to copy" @click="copyCommand">
          <code>{{ focusCommand }}</code>
        </div>
        <div v-if="focusEntrypoint" class="exec-entrypoint" title="Click to copy" @click="copyEntrypoint">
          <span class="exec-entrypoint-label">entrypoint</span>
          <code>{{ focusEntrypoint }}</code>
        </div>
        <div class="exec-badges">
          <UBadge v-if="focusExec.cwd" color="neutral" variant="soft">cwd: {{ focusExec.cwd }}</UBadge>
          <UBadge v-if="focusExec.user" color="neutral" variant="soft">user: {{ focusExec.user }}</UBadge>
          <UBadge
            v-if="focusExec.exit_code !== null && focusExec.exit_code !== undefined"
            :color="exitBadgeColor(focusExec.exit_code)"
            variant="soft"
          >
            exit {{ focusExec.exit_code }}
          </UBadge>
          <UBadge
            v-else-if="focusStatus === 'running'"
            color="neutral"
            variant="soft"
          >
            running
          </UBadge>
          <UBadge v-if="focusExec.kind" color="neutral" variant="soft">{{ focusExec.kind }}</UBadge>
        </div>
        <details v-if="focusExec.env && focusExec.env.length" class="exec-env">
          <summary>Environment ({{ focusExec.env.length }})</summary>
          <div v-for="e in focusExec.env" :key="e.name" class="exec-env-row">
            <span class="exec-env-name">{{ e.name }}</span>
            <span class="exec-env-value">{{ e.is_secret ? '<secret>' : (e.value ?? '') }}</span>
          </div>
        </details>
        <details v-if="focusExec.mounts && focusExec.mounts.length" class="exec-mounts">
          <summary>Cache mounts ({{ focusExec.mounts.length }})</summary>
          <div v-for="m in focusExec.mounts" :key="m.path + (m.name ?? '')" class="exec-mount-row">
            <span class="exec-mount-name">{{ cacheMountName(m) }}</span>
            <span class="exec-mount-path">{{ m.path }}</span>
            <span v-if="m.sharing" class="exec-mount-sharing">{{ m.sharing }}</span>
          </div>
        </details>
      </div>

      <details v-if="focusHiddenMounts.total > 0" class="exec-mounts hidden-mounts">
        <summary :title="hiddenMountsTitle(focusHiddenMounts)">Hidden cache mounts ({{ focusHiddenMounts.total }})</summary>
        <div v-for="label in focusHiddenMounts.labels" :key="label" class="exec-mount-row">
          <code>{{ label }}</code>
        </div>
        <div v-if="focusHiddenMounts.total > focusHiddenMounts.labels.length" class="hidden-mounts-more">
          +{{ focusHiddenMounts.total - focusHiddenMounts.labels.length }} more
        </div>
      </details>

      <LogPanel
        v-if="panelOpen"
        :key="focus?.span_id ?? 'none'"
        :entries="entries"
        :query="query"
        :mode="mode"
        :loading="loading"
        :error="error"
        :has-more="nextCursor !== null"
        :total-shown="entries.length"
        :attribution="attribution"
        :new-count="newCount"
        :verbose="verbose"
        :scan-complete="scan.complete"
        @update:query="onQueryChange"
        @update:mode="onModeChange"
        @update:verbose="onVerboseChange"
        @load-more="loadMore"
        @retry="resetAndLoad"
        @select-span="selectSpan"
        @pinned-change="onPinnedChange"
        @resume="onResume"
      />

      <div v-if="rows.length === 0" class="empty">No steps for this level</div>
      <div
        v-for="row in rows"
        :key="row.node.span_id"
        class="step"
        :class="{ 'step-highlight': highlightedSpanID === row.node.span_id }"
        :ref="(el) => setRowRef(row.node.span_id, el as HTMLElement | null)"
      >
        <div class="step-row">
          <UButton
            v-if="row.hasChildren"
            variant="ghost"
            color="neutral"
            size="xs"
            square
            :icon="expanded.has(row.node.span_id) ? 'i-lucide-chevron-down' : 'i-lucide-chevron-right'"
            @click.stop="toggleExpanded(row.node.span_id)"
          />
          <span v-else class="w-3.5"></span>
          <span :class="['dot', `dot-${displayStatus(row.node, trace.status)}`]"></span>
          <UButton variant="link" color="neutral" class="step-name" @click="zoomIn(row.node)">
            {{ row.node.name || row.node.span_id }}
          </UButton>
          <span v-if="inlineDetail(row.node)" class="step-exec" :title="inlineDetailTitle(row.node)">
            <code>{{ inlineDetail(row.node) }}</code>
          </span>
          <UBadge
            v-if="exitLabel(row.node)"
            :color="exitBadgeColor(row.node.exec?.exit_code)"
            variant="soft"
            class="step-exit"
          >{{ exitLabel(row.node) }}</UBadge>
          <span class="step-duration">{{ formatDuration(liveSpanDuration(row.node, now, trace.status)) }}</span>
          <UBadge
            v-if="rowCounts.get(row.node.span_id)"
            color="info"
            variant="soft"
            class="cursor-pointer"
            :title="
              scan.complete
                ? `${rowCounts.get(row.node.span_id)} matching logs — click to zoom in`
                : `at least ${rowCounts.get(row.node.span_id)} matching logs — click to zoom in`
            "
            @click.stop="zoomIn(row.node)"
          >{{ formatMatchCount(rowCounts.get(row.node.span_id)!, scan.complete) }}</UBadge>
          <UBadge v-if="row.hiddenCount > 0" color="neutral" variant="soft">{{ row.hiddenCount }} hidden</UBadge>
        </div>
        <div v-if="expanded.has(row.node.span_id)" class="step-detail">
          <div v-if="row.children.length === 0 && row.hiddenMounts.total === 0" class="empty">No sub-spans</div>
          <div
            v-for="child in row.children"
            :key="child.node.span_id"
            class="subspan subspan-clickable"
            :style="{ paddingLeft: (12 + child.depth * 16) + 'px' }"
            :title="`Zoom into ${child.node.name || child.node.span_id}`"
            @click="zoomInSubspan(row.node, child.node)"
          >
            <span :class="['dot', `dot-${displayStatus(child.node, trace.status)}`]"></span>
            <span class="subspan-name">{{ child.node.name || child.node.span_id }}</span>
            <span v-if="inlineDetail(child.node)" class="subspan-exec" :title="inlineDetailTitle(child.node)">
              <code>{{ inlineDetail(child.node) }}</code>
            </span>
            <UBadge
              v-if="exitLabel(child.node)"
              :color="exitBadgeColor(child.node.exec?.exit_code)"
              variant="soft"
            >{{ exitLabel(child.node) }}</UBadge>
            <span class="subspan-duration">{{ formatDuration(liveSpanDuration(child.node, now, trace.status)) }}</span>
          </div>
          <details v-if="row.hiddenMounts.total > 0" class="exec-mounts hidden-mounts">
            <summary :title="hiddenMountsTitle(row.hiddenMounts)">Hidden cache mounts ({{ row.hiddenMounts.total }})</summary>
            <div v-for="label in row.hiddenMounts.labels" :key="label" class="exec-mount-row">
              <code>{{ label }}</code>
            </div>
            <div v-if="row.hiddenMounts.total > row.hiddenMounts.labels.length" class="hidden-mounts-more">
              +{{ row.hiddenMounts.total - row.hiddenMounts.labels.length }} more
            </div>
          </details>
        </div>
      </div>
    </template>
  </div>
</template>

<script setup lang="ts">
import { fetchTraceSearch } from '~/api/client'
import type { HiddenCacheMounts } from '~/utils/spanTree'
import type { LogSearchMode, LogSearchPage, LogSearchScan, SpanNode, TraceDetail, TraceLogEntry } from '~/api/types'
import { useVerboseLogsPreference } from '~/composables/useVerboseLogsPreference'
import {
  buildLogSearchParams,
  cacheMountName,
  collectHiddenCacheMounts,
  computeRowOwners,
  displayStatus,
  entryKey,
  exitCodeTone,
  findSpanByID,
  findSpanPathByID,
  flattenVisibleChildren,
  formatArgv,
  formatDuration,
  formatEntrypoint,
  formatEnvInline,
  formatMatchCount,
  hasMeaningfulExec,
  liveSpanDuration,
  logSearchErrorMessage,
  maxEntryTimestampNanos,
  traceDurationMs,
  visibleChildren,
} from '~/utils/spanTree'

const props = defineProps<{
  traceId: string
  trace: TraceDetail
  refreshKey: number
  // loadError is set when the trace detail fetch failed (upstream trace
  // storage error): the empty state must say so instead of claiming the
  // pipeline simply has no spans yet.
  loadError?: string | null
}>()

const emptyMessage = computed(() => {
  if (props.loadError) return 'Steps unavailable — the trace backend could not be reached (see the warning above).'
  return props.trace.status === 'running' ? 'No steps yet — waiting for spans...' : 'No steps for this pipeline'
})

const PAGE_SIZE = 500

// EMPTY_HIDDEN_MOUNTS is the shared empty result (no allocation per render).
const EMPTY_HIDDEN_MOUNTS: HiddenCacheMounts = { labels: [], total: 0, truncated: false }

const root = computed<SpanNode | null>(() => props.trace.root_span)
const focusPath = ref<SpanNode[]>([])
const expanded = ref<Set<string>>(new Set())
// Spans the user explicitly collapsed: auto-expand must never re-open these
// across live refreshes.
const userCollapsed = ref<Set<string>>(new Set())

const query = ref('')
const mode = ref<LogSearchMode>('contains')
// Persistent verbose toggle: URL ?verbose= overrides the stored preference.
const { verbose, setVerbose } = useVerboseLogsPreference()
const entries = ref<TraceLogEntry[]>([])
const nextCursor = ref<number | null>(null)
const loading = ref(false)
const error = ref<string | null>(null)

// Dedicated focused-step panel state.
const panelOpen = ref(true)
const pinned = ref(true)
const newCount = ref(0)
const seen = new Set<string>() // entryKey dedupe set for merge/append

// Monotonic request generation. resetAndLoad() bumps it; every in-flight
// fetch/refresh captures the value it started under and discards its response
// when the generation moved on (focus/query/mode changed mid-flight), so a
// stale response can never append another step's logs into the current panel.
let loadSeq = 0

const searchActive = computed(() => query.value !== '')
const paused = computed(() => !pinned.value || searchActive.value)

// Per-span matching-log counts from the first search page, rolled up to the
// visible rows for the count badges.
const counts = ref<Record<string, number>>({})
// How much of the window the server examined for the current query. A partial
// scan means counts and the empty state can only be read as lower bounds.
const scan = ref<LogSearchScan>({ scanned: 0, complete: true })
const highlightedSpanID = ref<string | null>(null)
let highlightTimer: number | undefined
const rowEls: Record<string, HTMLElement> = {}

// Live-ticking clock so running durations increase (mirrors PipelineView).
const now = ref<number>(Date.now())
let nowTimer: number | undefined

const focus = computed<SpanNode | null>(() => focusPath.value[focusPath.value.length - 1] ?? null)
// focusParent is the breadcrumb span directly above the focus, when any: used
// to attribute the paired Container.withExec logs of an exec.run focus.
const focusParent = computed<SpanNode | null>(() => {
  const path = focusPath.value
  return path.length >= 2 ? path[path.length - 2] ?? null : null
})
// focusStatus is the focus's rendered status: a finished trace never shows a
// stale "running" step (the CLI exports no finish record for in-flight spans).
const focusStatus = computed(() => (focus.value ? displayStatus(focus.value, props.trace.status) : 'unset'))
const focusExec = computed(() => focus.value?.exec ?? null)
// focusCommand is the formatted command line; empty for exec-like spans that
// carry no argv (e.g. a publish operation), which hides the copy affordance.
const focusCommand = computed(() => (focusExec.value ? formatArgv(focusExec.value) : ''))
// focusEntrypoint is the entrypoint argv a withEntrypoint span declares (empty
// when the span declares none), rendered next to the command line.
const focusEntrypoint = computed(() => {
  const entrypoint = focusExec.value?.entrypoint
  return entrypoint && entrypoint.length > 0 ? formatEntrypoint(entrypoint) : ''
})

// The root row of a terminal trace renders the authoritative trace duration
// (matches the header and the pipeline list), not a subtree maximum.
const focusDuration = computed(() => {
  if (!focus.value) return 0
  if (root.value && focus.value.span_id === root.value.span_id) {
    return traceDurationMs(props.trace, now.value)
  }
  return liveSpanDuration(focus.value, now.value, props.trace.status)
})

// exitBadgeColor maps the exec exit-code tone to a UBadge color.
function exitBadgeColor(code: number | null | undefined): 'success' | 'error' | 'neutral' {
  const tone = exitCodeTone(code)
  return tone === 'muted' ? 'neutral' : tone
}

// exitLabel renders the exit badge text for a span: an "running" label only
// when the span is genuinely still running with no exit code; a finished span
// with no exit code shows nothing (the badge is hidden by the caller).
function exitLabel(node: SpanNode): string {
  const code = node.exec?.exit_code
  if (code === null || code === undefined) return displayStatus(node, props.trace.status) === 'running' ? 'running' : ''
  return `exit ${code}`
}

// inlineDetail renders the one-line call summary for a row/sub-span: the
// command line when present, else an env summary, else a cwd/user hint. Returns
// '' when the span has nothing worth surfacing inline.
function inlineDetail(node: SpanNode): string {
  const exec = node.exec
  if (!exec) return ''
  if (exec.args && exec.args.length > 0) return formatArgv(exec)
  if (exec.command) return formatArgv(exec)
  if (exec.env && exec.env.length > 0) return formatEnvInline(exec.env)
  if (exec.cwd) return `cwd: ${exec.cwd}`
  if (exec.user) return `user: ${exec.user}`
  return ''
}

// inlineDetailTitle is the full (untruncated) tooltip for an inline summary.
function inlineDetailTitle(node: SpanNode): string {
  const exec = node.exec
  if (!exec) return ''
  const parts: string[] = []
  const cmd = inlineDetail(node)
  if (cmd) parts.push(cmd)
  if (exec.cwd) parts.push(`cwd: ${exec.cwd}`)
  if (exec.user) parts.push(`user: ${exec.user}`)
  if (exec.env && exec.env.length > 0 && !(exec.args && exec.args.length > 0)) {
    parts.push(formatEnvInline(exec.env))
  }
  return parts.join('  ')
}

// hiddenMountsTitle explains the block and marks a capped walk as a lower bound.
function hiddenMountsTitle(m: HiddenCacheMounts): string {
  const base = 'Cache mounts of folded sub-spans (internal or collapsed), shown without revealing those spans'
  return m.truncated ? `${base} — the scan stopped at the traversal cap, so the count is a lower bound` : base
}

// copyCommand copies the focused step's command line to the clipboard.
async function copyCommand() {
  await copyText(focusCommand.value)
}

// copyEntrypoint copies the focused step's declared entrypoint.
async function copyEntrypoint() {
  await copyText(focusEntrypoint.value)
}

// copyText writes text to the clipboard, ignoring an unavailable clipboard
// (insecure context or a denied permission).
async function copyText(text: string) {
  if (!text) return
  try {
    await navigator.clipboard.writeText(text)
  } catch {
    // Clipboard unavailable (insecure context / denied); ignore.
  }
}

const breadcrumbItems = computed(() =>
  focusPath.value.map((crumb) => ({ label: crumb.name || crumb.span_id }))
)

interface Row {
  node: SpanNode
  children: { node: SpanNode; depth: number }[]
  hiddenCount: number
  hiddenMounts: HiddenCacheMounts
  hasChildren: boolean
}

const rows = computed<Row[]>(() => {
  const f = focus.value
  if (!f) return []
  return visibleChildren(f.children).map((node) => {
    const flat = flattenVisibleChildren(node)
    const hiddenMounts = collectHiddenCacheMounts(node)
    return {
      node,
      children: flat.spans,
      hiddenCount: flat.hidden,
      hiddenMounts,
      // A row with no visible child but hidden mounts stays expandable: the
      // detail is the only way to reach those mounts (the spans never render).
      hasChildren: flat.spans.length > 0 || hiddenMounts.total > 0,
    }
  })
})

// focusHiddenMounts exposes the cache mounts of the focused step's folded
// descendants (internal/passthrough/encapsulated/collapsed), so a mount-only
// span stays invisible while its mount remains reachable from its parent.
const focusHiddenMounts = computed<HiddenCacheMounts>(() =>
  focus.value ? collectHiddenCacheMounts(focus.value) : EMPTY_HIDDEN_MOUNTS
)

// rowOwners maps every span in the focus subtree to the visible row that owns
// its logs (see computeRowOwners), including the paired withExec parent of an
// exec.run focus.
const rowOwners = computed(() =>
  focus.value ? computeRowOwners(focus.value, focusParent.value) : new Map<string, string>()
)

// rowCounts rolls the raw per-span counts up to the visible rows.
const rowCounts = computed<Map<string, number>>(() => {
  const m = new Map<string, number>()
  for (const [spanID, n] of Object.entries(counts.value)) {
    const owner = rowOwners.value.get(spanID)
    if (owner !== undefined) m.set(owner, (m.get(owner) ?? 0) + n)
  }
  return m
})

// attribution maps every span in the focus subtree to the step badge shown on
// its log lines (label + the row to scroll to on click).
const attribution = computed<Map<string, { label: string; ownerSpanID: string }>>(() => {
  const name = new Map<string, string>()
  if (focus.value) name.set(focus.value.span_id, focus.value.name || focus.value.span_id)
  for (const r of rows.value) name.set(r.node.span_id, r.node.name || r.node.span_id)
  const out = new Map<string, { label: string; ownerSpanID: string }>()
  for (const [spanID, ownerID] of rowOwners.value) {
    out.set(spanID, { label: name.get(ownerID) ?? ownerID, ownerSpanID: ownerID })
  }
  return out
})

// Re-resolve the breadcrumb whenever the trace root changes (e.g. first load
// or a live refresh). The tree is rebuilt on every poll/SSE update, so the
// nodes held in focusPath become stale; map each crumb back to the refreshed
// tree by span_id to preserve the user's focus while showing new spans.
watch(
  root,
  (r) => {
    if (!r) return
    if (focusPath.value.length === 0) {
      focusPath.value = [r]
      return
    }
    const resolved: SpanNode[] = []
    let scope: SpanNode | null = r
    for (const crumb of focusPath.value) {
      const match = findSpanByID(scope, crumb.span_id)
      if (!match) break
      resolved.push(match)
      scope = match
    }
    focusPath.value = resolved.length > 0 ? resolved : [r]
  },
  { immediate: true }
)

// Auto-expand rows that carry a meaningful exec whenever the focused level
// changes (navigation, first load, live refresh). Preserves manual collapse via
// userCollapsed.
watch(
  () => focus.value?.span_id,
  () => {
    void nextTick(autoExpandExecRows)
  }
)
watch(
  () => rows.value,
  () => {
    autoExpandExecRows()
  }
)

// Live refresh: the parent bumps refreshKey on logs_update / the 5s poll.
// Debounce so a burst of events collapses into a single non-disruptive refresh,
// preserving the current focus + query and the user's scroll position.
let refreshDebounce: number | undefined
watch(
  () => props.refreshKey,
  () => {
    if (refreshDebounce) window.clearTimeout(refreshDebounce)
    refreshDebounce = window.setTimeout(() => {
      void refresh()
    }, 300)
  }
)

// One refetch per verbose change, whatever its source: the toggle (setVerbose),
// back/forward or an in-app link (the composable's query sync). router.replace
// echoes our own toggle, but the composable's equality guard leaves the ref
// untouched then, so no second fetch runs. Not immediate: onMounted loads the
// first page.
watch(verbose, () => {
  void resetAndLoad()
})

onMounted(() => {
  nowTimer = window.setInterval(() => {
    now.value = Date.now()
  }, 250)
  void resetAndLoad()
})

// Clear the live-duration timer when the view unmounts.
onUnmounted(() => {
  if (nowTimer) window.clearInterval(nowTimer)
  if (refreshDebounce) window.clearTimeout(refreshDebounce)
  if (highlightTimer) window.clearTimeout(highlightTimer)
})

function zoomIn(node: SpanNode) {
  focusPath.value = [...focusPath.value, node]
  expanded.value = new Set()
  userCollapsed.value = new Set()
  panelOpen.value = true
  void resetAndLoad()
}

function zoomTo(index: number) {
  focusPath.value = focusPath.value.slice(0, index + 1)
  expanded.value = new Set()
  userCollapsed.value = new Set()
  panelOpen.value = true
  void resetAndLoad()
}

// zoomInSubspan focuses a sub-span (e.g. Container.withExec under E2E.envVar)
// by setting the breadcrumb to its full ancestor path.
function zoomInSubspan(parent: SpanNode, child: SpanNode) {
  const base = focusPath.value[focusPath.value.length - 1] === parent
    ? focusPath.value
    : [...focusPath.value, parent]
  const pathToChild = findSpanPathByID(parent, child.span_id)
  focusPath.value = pathToChild ? [...base, ...pathToChild.slice(1)] : [...base, child]
  expanded.value = new Set()
  userCollapsed.value = new Set()
  panelOpen.value = true
  void resetAndLoad()
}

function toggleExpanded(spanID: string) {
  const next = new Set(expanded.value)
  const collapsed = new Set(userCollapsed.value)
  if (next.has(spanID)) {
    next.delete(spanID)
    collapsed.add(spanID)
  } else {
    next.add(spanID)
    collapsed.delete(spanID)
  }
  expanded.value = next
  userCollapsed.value = collapsed
}

// autoExpandExecRows opens top-level rows that contain a meaningful exec
// sub-span (so `Container.withExec sh -c …` shows without a click), leaving
// rows the user has manually collapsed closed. Rows with more than 20 children
// stay closed to avoid a wall of sub-spans.
function autoExpandExecRows() {
  const next = new Set(expanded.value)
  for (const row of rows.value) {
    if (userCollapsed.value.has(row.node.span_id)) continue
    if (!row.hasChildren || row.children.length > 20) continue
    if (next.has(row.node.span_id)) continue
    if (row.children.some((c) => hasMeaningfulExec(c.node))) {
      next.add(row.node.span_id)
    }
  }
  expanded.value = next
}

function setRowRef(spanID: string, el: HTMLElement | null) {
  if (el) rowEls[spanID] = el
  else delete rowEls[spanID]
}

// selectSpan scrolls to and briefly flashes the row that owns a clicked log
// line's span. The row is always visible at the current focus level.
function selectSpan(ownerSpanID: string) {
  highlightedSpanID.value = ownerSpanID
  void nextTick(() => {
    rowEls[ownerSpanID]?.scrollIntoView({ block: 'center', behavior: 'smooth' })
  })
  if (highlightTimer) window.clearTimeout(highlightTimer)
  highlightTimer = window.setTimeout(() => {
    highlightedSpanID.value = null
  }, 1500)
}

function onQueryChange(value: string) {
  query.value = value
  void resetAndLoad()
}

function onModeChange(value: LogSearchMode) {
  mode.value = value
  void resetAndLoad()
}

function onVerboseChange(value: boolean) {
  setVerbose(value)
}

function onPinnedChange(p: boolean) {
  pinned.value = p
  if (p && !searchActive.value) newCount.value = 0
}

function onResume() {
  pinned.value = true
  newCount.value = 0
}

// resetAndLoad — full reset + page-1 fetch (navigation / retry only).
async function resetAndLoad() {
  const seq = ++loadSeq
  // Pre-validate a regex client-side so an invalid pattern shows an inline
  // error without a round-trip (the server would 400 anyway). The server stays
  // authoritative; this is a UX shortcut.
  entries.value = []
  nextCursor.value = null
  counts.value = {}
  scan.value = { scanned: 0, complete: true }
  seen.clear()
  newCount.value = 0
  if (mode.value === 'regex' && query.value && !isValidRegex(query.value)) {
    error.value = 'Invalid regex'
    loading.value = false
    return
  }
  await fetchPage(undefined, seq)
}

// refresh — non-disruptive live update on refreshKey bump. Fetches only the
// strictly-newer tail (forward cursor) and appends it, so the list is never
// cleared and the scroll position never jumps.
// In-flight guard: a failing or slow poll (5 s poll / debounced SSE logs_update)
// must never stack requests, so an overlapping refresh is skipped.
let refreshInFlight = false

async function refresh() {
  if (refreshInFlight) return
  refreshInFlight = true
  try {
    await refreshPage()
  } finally {
    refreshInFlight = false
  }
}

async function refreshPage() {
  const seq = loadSeq
  if (entries.value.length === 0) {
    // Nothing loaded yet: resume from the existing cursor when there is one (a
    // first page can return no entries yet still advertise a next cursor),
    // otherwise this is the first load.
    await fetchPage(nextCursor.value ?? undefined, seq)
    return
  }
  const cursor = maxEntryTimestampNanos(entries.value) + 1
  loading.value = true
  error.value = null
  try {
    const page = await searchPage(cursor)
    if (seq !== loadSeq) return // focus/query changed mid-flight; discard
    const appended = mergeEntries(page.entries)
    applyScan(page)
    // refresh() continues from the max loaded timestamp, so the returned page is
    // the next contiguous page and page.next is the correct forward continuation
    // (it can only advance, never point backwards). Keep it in sync so "Load
    // more" does not re-fetch an already-merged page.
    nextCursor.value = page.next ?? null
    if (paused.value && appended > 0) newCount.value += appended
  } catch (e) {
    if (seq !== loadSeq) return
    // Non-disruptive: keep the current list on a failed background refresh.
    console.error('Failed to refresh logs', e)
  } finally {
    if (seq === loadSeq) loading.value = false
  }
}

// mergeEntries appends + dedupes, returning the number of entries actually added.
function mergeEntries(newEntries: TraceLogEntry[]): number {
  let added = 0
  for (const e of newEntries) {
    const k = entryKey(e)
    if (seen.has(k)) continue
    seen.add(k)
    entries.value.push(e)
    added++
  }
  return added
}

// applyScan keeps the partial-scan state in sync with the latest page; a page
// without scan info never discards what we already know.
function applyScan(page: LogSearchPage) {
  if (page.scan) scan.value = page.scan
}

function isValidRegex(pattern: string): boolean {
  try {
    new RegExp(pattern)
    return true
  } catch {
    return false
  }
}

async function loadMore() {
  if (nextCursor.value === null) return
  await fetchPage(nextCursor.value)
}

// searchPage issues the subtree-scoped search for the current focus/query/mode.
function searchPage(cursor: number | undefined) {
  return fetchTraceSearch(
    props.traceId,
    buildLogSearchParams(
      props.trace,
      {
        spanID: focus.value?.span_id,
        q: query.value || undefined,
        mode: mode.value,
        limit: PAGE_SIZE,
        cursor,
        verbose: verbose.value || undefined,
      },
      now.value,
    ),
  )
}

async function fetchPage(cursor: number | undefined, seq: number = loadSeq) {
  loading.value = true
  error.value = null
  try {
    const page = await searchPage(cursor)
    if (seq !== loadSeq) return // superseded by a newer navigation/query
    if (cursor === undefined) {
      entries.value = page.entries
      seen.clear()
      for (const e of page.entries) seen.add(entryKey(e))
      counts.value = page.counts ?? {}
      scan.value = page.scan ?? { scanned: 0, complete: true }
    } else {
      mergeEntries(page.entries)
      applyScan(page)
    }
    nextCursor.value = page.next ?? null
  } catch (e) {
    if (seq !== loadSeq) return
    error.value = logSearchErrorMessage(e)
    console.error('Failed to search trace logs', e)
  } finally {
    if (seq === loadSeq) loading.value = false
  }
}
</script>
