<template>
  <div>
    <h1 class="mb-6 text-2xl font-semibold">Pipelines</h1>

    <UCard v-if="auth.isAdmin" class="mb-4">
      <div class="flex flex-wrap items-center gap-3">
        <div class="flex items-center gap-2">
          <label class="text-sm">Filter by group:</label>
          <USelect v-model="groupFilter" :items="groupOptions" @change="onFilterChange" />
        </div>
        <div class="flex items-center gap-2">
          <label class="text-sm">All organizations</label>
          <USwitch v-model="allOrgs" @change="onFilterChange" />
        </div>
      </div>
    </UCard>

    <UCard class="mb-4">
      <div class="flex flex-wrap items-end gap-3">
        <div class="min-w-[220px] flex-1">
          <label class="mb-1 block text-sm">Repository</label>
          <UInput v-model="repoFilter" placeholder="e.g. github.com/org/repo" @change="onFilterChange" />
        </div>
        <div class="min-w-[180px] flex-1">
          <label class="mb-1 block text-sm">User</label>
          <UInput v-model="userFilter" placeholder="e.g. alice" @change="onFilterChange" />
        </div>
      </div>
    </UCard>

    <!-- Issue #91 D8: pipeline visibility filters. State syncs with the URL
         query (ADR-021 pattern) so filtered views are shareable. -->
    <UCard class="mb-4">
      <div class="flex flex-wrap items-center gap-x-6 gap-y-2">
        <UCheckbox v-model="mineChecked" label="My pipelines" @change="onFilterChange" />
        <UCheckbox v-model="daggerK8sChecked" label="Dagger Kubernetes" @change="onFilterChange" />
        <UCheckbox v-model="remoteCIChecked" label="Remote CI (GitHub runner etc.)" @change="onFilterChange" />
        <div class="flex items-center gap-2">
          <label class="text-sm">Run type:</label>
          <USelect v-model="runKindFilter" :items="runKindOptions" @change="onFilterChange" />
        </div>
      </div>
    </UCard>

    <UCard>
      <UTable :data="traces" :columns="columns" :empty="emptyText">
        <template #pipeline-cell="{ row }">
          <div class="pipeline-identity">{{ identity(row.original) }}</div>
          <code class="pipeline-trace-id">{{ row.original.trace_id }}</code>
        </template>
        <template #status-cell="{ row }">
          <UBadge :color="statusColor(row.original.status)" variant="soft">{{ row.original.status }}</UBadge>
        </template>
        <template #version-cell="{ row }">
          {{ row.original.version || '-' }}
        </template>
        <template #duration-cell="{ row }">
          {{ formatDuration(liveRowDuration(row.original)) }}
        </template>
        <template #date-cell="{ row }">
          {{ formatDate(row.original.started_at) }}
        </template>
        <template #ci-cell="{ row }">
          {{ ciLabel(row.original.ci_provider) }}
        </template>
        <template #origin-cell="{ row }">
          {{ originLabel(row.original.origin) }}
        </template>
        <template #group-cell="{ row }">
          {{ row.original.group_name || '-' }}
        </template>
        <template #actions-cell="{ row }">
          <UButton size="xs" :to="`/pipelines/${row.original.trace_id}`">View DAG</UButton>
        </template>
      </UTable>
    </UCard>
  </div>
</template>

<script setup lang="ts">
import { fetchTraces, listGroups, connectLivePipelines } from '~/api/client'
import { useAuthStore } from '~/stores/auth'
import type { TraceRow, Group } from '~/api/types'

const auth = useAuthStore()
const route = useRoute()
const router = useRouter()
const traces = ref<TraceRow[]>([])
const groups = ref<Group[]>([])
const groupFilter = ref('__all__')
const repoFilter = ref('')
const userFilter = ref('')
const allOrgs = ref(false)

// Issue #91 D8: pipeline visibility filters. Defaults mirror the server-side
// defaults (origins = ["user","dagger-kubernetes"], mine = true for
// non-admins). "user" origin (local manual runs) is always included — it has
// no checkbox; the three checkboxes control mine / dagger-kubernetes /
// remote-ci.
const mineChecked = ref(true)
const daggerK8sChecked = ref(true)
const remoteCIChecked = ref(false)
const runKindFilter = ref('__all__')

const runKindOptions = [
  { label: 'All', value: '__all__' },
  { label: 'Checks only', value: 'checks' },
  { label: 'Workflows only', value: 'workflow' },
]

const columns = [
  { id: 'pipeline', accessorKey: 'trace_id', header: 'Pipeline' },
  { id: 'status', accessorKey: 'status', header: 'Status' },
  { id: 'version', accessorKey: 'version', header: 'Version' },
  { id: 'duration', accessorKey: 'duration_ms', header: 'Duration' },
  { id: 'date', accessorKey: 'started_at', header: 'Date' },
  { id: 'ci', accessorKey: 'ci_provider', header: 'CI' },
  { id: 'origin', accessorKey: 'origin', header: 'Origin' },
  { id: 'group', accessorKey: 'group_name', header: 'Group' },
  { id: 'actions', header: '' },
]

const groupOptions = computed(() => [
  { label: 'All', value: '__all__' },
  { label: 'Unassigned', value: 'unassigned' },
  ...groups.value.map((g) => ({ label: g.name, value: g.id })),
])

// Distinct empty states: "no pipelines exist at all" vs "the current filters
// exclude everything" (issue #91 D8).
const filtersActive = computed(() => {
  return !mineChecked.value
    || !daggerK8sChecked.value
    || remoteCIChecked.value
    || runKindFilter.value !== '__all__'
    || repoFilter.value.trim() !== ''
    || userFilter.value.trim() !== ''
    || groupFilter.value !== '__all__'
})
const emptyText = computed(() => {
  if (filtersActive.value) {
    return 'No pipelines match the current filters. Adjust the checkboxes above.'
  }
  return 'No pipelines yet. Run dagger call with DAGGER_CLOUD_URL set to this server.'
})

// --- URL query sync (ADR-021 pattern): read initial state from route.query,
// write changes back via router.replace so filtered views are shareable. ---

// originsFromQuery reads the repeatable ?origin= params; absent = server
// default (["user","dagger-kubernetes"]).
function originsFromQuery(): string[] {
  const q = route.query.origin
  const list = Array.isArray(q) ? q : q ? [q] : []
  const origins = list.map((v) => String(v)).filter((v) => v !== '')
  return origins.length > 0 ? origins : ['user', 'dagger-kubernetes']
}

function applyQueryToFilters() {
  const origins = originsFromQuery()
  daggerK8sChecked.value = origins.includes('dagger-kubernetes')
  remoteCIChecked.value = origins.includes('remote-ci')
  const mine = route.query.mine
  mineChecked.value = mine === undefined ? true : String(mine) !== 'false'
  const rk = route.query.run_kind
  const rkList = Array.isArray(rk) ? rk : rk ? [rk] : []
  runKindFilter.value = rkList.length === 1 ? String(rkList[0]) : '__all__'
  repoFilter.value = String(route.query.ci_repo ?? '')
  userFilter.value = String(route.query.user ?? '')
  groupFilter.value = String(route.query.group_id ?? '__all__')
  allOrgs.value = String(route.query.org ?? '') === 'all'
}

// currentOrigins computes the origins array from the checkbox state. "user"
// is always included (local manual runs have no checkbox).
function currentOrigins(): string[] {
  const origins = ['user']
  if (daggerK8sChecked.value) origins.push('dagger-kubernetes')
  if (remoteCIChecked.value) origins.push('remote-ci')
  return origins
}

// syncQueryToURL writes the filter state back to the URL query. Default-valued
// params are omitted to keep URLs clean; non-default state is always explicit.
function syncQueryToURL() {
  const query: Record<string, string | string[]> = {}
  const origins = currentOrigins()
  // Only write origin params when they deviate from the server default
  // (["user","dagger-kubernetes"]) so default URLs stay clean.
  const isDefaultOrigins = origins.length === 2 && origins.includes('user') && origins.includes('dagger-kubernetes')
  if (!isDefaultOrigins) query.origin = origins
  if (!mineChecked.value) query.mine = 'false'
  if (runKindFilter.value !== '__all__') query.run_kind = runKindFilter.value
  if (repoFilter.value.trim()) query.ci_repo = repoFilter.value.trim()
  if (userFilter.value.trim()) query.user = userFilter.value.trim()
  if (groupFilter.value !== '__all__') query.group_id = groupFilter.value
  if (allOrgs.value) query.org = 'all'
  router.replace({ query })
}

function onFilterChange() {
  syncQueryToURL()
  void load()
}

// Live-ticking clock (1s cadence is enough for the list) used by
// liveRowDuration; a running row recomputes elapsed from now − started_at.
const now = ref<number>(Date.now())
let nowTimer: number | undefined
let pollTimer: number | undefined
let listDebounce: number | undefined
let listEventSource: EventSource | undefined
let disposed = false

onMounted(async () => {
  // Issue #91 D8: hydrate filter state from the URL query before the first
  // load so shared/filtered URLs render the right view.
  applyQueryToFilters()
  if (auth.isAdmin) {
    try {
      groups.value = await listGroups()
    } catch { /* ignore */ }
  }
  await load()

  // The component may have unmounted while load() was in flight; do not
  // register timers/listeners on a dead component.
  if (disposed) return

  nowTimer = window.setInterval(() => {
    now.value = Date.now()
  }, 1000)

  // While any row is running, re-fetch every 10s to detect status transitions
  // and pick up the final server duration_ms. Skipped when every row is done.
  pollTimer = window.setInterval(() => {
    if (traces.value.some((t) => t.status === 'running')) {
      void load()
    }
  }, 10000)

  // Live SSE updates: the supervisor broadcasts pipelines_update whenever the
  // list may have changed (OTLP trace ingest, disconnect/stale failure), so
  // new pipelines appear and status flips render without a manual reload.
  listEventSource = connectLivePipelines()
  listEventSource.onmessage = (event) => {
    try {
      const data = JSON.parse(event.data)
      if (data.type === 'pipelines_update') scheduleListRefetch()
    } catch {
      // Ignore malformed / non-JSON events (e.g. keepalives).
    }
  }

  document.addEventListener('visibilitychange', onVisibilityChange)
})

onUnmounted(() => {
  disposed = true
  if (nowTimer) window.clearInterval(nowTimer)
  if (pollTimer) window.clearInterval(pollTimer)
  if (listDebounce) window.clearTimeout(listDebounce)
  if (listEventSource) listEventSource.close()
  document.removeEventListener('visibilitychange', onVisibilityChange)
})

// Background tabs throttle setInterval to ≤1/s; recompute `now` from Date.now()
// the moment the tab becomes visible again so the display never shows a stale
// frozen elapsed after a long absence.
function onVisibilityChange() {
  if (document.visibilityState === 'visible') now.value = Date.now()
}

async function load() {
  try {
    traces.value = await fetchTraces({
      groupId: groupFilter.value === '__all__' ? undefined : groupFilter.value,
      ciRepo: repoFilter.value.trim() || undefined,
      user: userFilter.value.trim() || undefined,
      org: allOrgs.value ? 'all' : undefined,
      // Issue #91 D8: visibility filters.
      origins: currentOrigins(),
      runKinds: runKindFilter.value === '__all__' ? undefined : [runKindFilter.value],
      mine: mineChecked.value,
    })
  } catch (e) {
    console.error('Failed to fetch traces', e)
  }
}

// Debounce list-level SSE events so a burst collapses into one re-fetch
// (mirrors scheduleTraceRefetch in the pipeline detail view).
function scheduleListRefetch() {
  if (listDebounce) window.clearTimeout(listDebounce)
  listDebounce = window.setTimeout(() => {
    void load()
  }, 300)
}

function statusColor(status: string): 'success' | 'error' | 'info' | 'neutral' {
  if (status === 'success') return 'success'
  if (status === 'failed') return 'error'
  if (status === 'running') return 'info'
  return 'neutral'
}

// liveRowDuration ticks upward for a running trace (now − started_at) and
// freezes at the server duration_ms once finished. Returns ms.
function liveRowDuration(trace: TraceRow): number {
  if (trace.status !== 'running') return trace.duration_ms
  const start = Date.parse(trace.started_at)
  if (!Number.isFinite(start) || start <= 0) return trace.duration_ms
  return Math.max(0, now.value - start)
}

function formatDuration(ms: number): string {
  if (!ms) return '-'
  const s = ms / 1000
  if (s < 60) return `${s.toFixed(1)}s`
  const m = Math.floor(s / 60)
  return `${m}m ${(s % 60).toFixed(0)}s`
}

function formatDate(iso: string): string {
  if (!iso) return '-'
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return '-'
  const pad = (n: number) => String(n).padStart(2, '0')
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`
}

// Derive a short, human-friendly name from the repo/project identity:
//   https://github.com/org/repo.git -> org/repo
//   github.com/org/repo            -> org/repo
//   /path/to/folder                -> folder
//   nogit-proj                     -> nogit-proj
function shortDisplayName(v: string): string {
  let s = (v || '').trim()
  if (!s) return ''
  s = s.replace(/^[a-z][a-z0-9+.-]*:\/\//i, '') // strip scheme (https://, git://, ...)
  const scp = s.match(/^[^@\s]+@[^:\s]+:(.+)$/)  // scp-style git@host:org/repo
  if (scp) s = scp[1] ?? ''
  s = s.replace(/\.git$/, '')                    // strip .git suffix
  s = s.replace(/[@#].*$/, '')                   // strip @ref / #ref
  s = s.replace(/\/+$/, '')                      // strip trailing slashes
  const seg = s.split('/').filter(Boolean)
  if (seg.length === 0) return ''
  // host/org/repo -> org/repo
  if (seg.length >= 3 && seg[0]?.includes('.')) {
    return `${seg[seg.length - 2]}/${seg[seg.length - 1]}`
  }
  // filesystem path or bare name -> basename
  return seg[seg.length - 1] ?? ''
}

function identity(trace: TraceRow): string {
  const name = shortDisplayName(trace.ci_repo || trace.project_name)
  const user = trace.username ? `@${trace.username}` : ''
  if (user && name) return `${user} · ${name}`
  if (user) return user
  if (name) return name
  return '-'
}

// ciLabel maps the stored ci_provider value to a human-readable label. Local
// (manual) runs store "" or "false" (and the JSON field is omitted via
// omitempty, so it may also be undefined at runtime); a bare "true" is shown as
// "ci"; otherwise the provider name is shown verbatim. Mirrors PipelineView.vue.
function ciLabel(ci?: string): string {
  if (!ci || ci === 'false') return 'manual'
  if (ci === 'true') return 'ci'
  return ci
}

// originLabel maps the trace origin (issue #91 D9) to a display label.
// Absent/empty (legacy rows) renders as "user".
function originLabel(origin?: string): string {
  switch (origin) {
    case 'dagger-kubernetes':
      return 'dagger-k8s'
    case 'remote-ci':
      return 'remote-ci'
    default:
      return 'user'
  }
}
</script>
