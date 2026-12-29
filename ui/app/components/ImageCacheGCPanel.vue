<template>
  <UCard class="mb-4">
    <div class="flex flex-wrap items-start justify-between gap-3">
      <h3 class="font-semibold">Garbage collector (TTL GC)</h3>
      <UButton
        color="neutral"
        variant="outline"
        size="sm"
        :loading="refreshing"
        :disabled="running"
        @click="loadStatus"
      >
        Refresh
      </UButton>
    </div>

    <div v-if="loading" class="py-12 text-center text-muted">
      <UIcon name="i-lucide-loader-circle" class="mx-auto size-7 animate-spin text-primary" />
      <p class="mt-3">Loading GC status...</p>
    </div>

    <UAlert
      v-else-if="notConfigured"
      class="mt-2"
      color="neutral"
      variant="soft"
      description="Image-cache GC is not configured — no image-cache mirrors are deployed. Enable imageCache.enabled in the Helm chart."
    />

    <UAlert v-else-if="loadError && !status" class="mt-2" color="error" variant="soft" :description="loadError">
      <template #actions>
        <UButton color="error" variant="soft" @click="loadStatus">Retry</UButton>
      </template>
    </UAlert>

    <template v-else-if="status">
      <UAlert v-if="loadError" class="mt-2" color="warning" variant="soft" :description="loadError" />

      <p class="mt-2 text-[13px] text-muted">
        Automatic TTL prune is
        <UBadge :color="status.gc.enabled ? 'success' : 'error'" variant="soft">
          {{ status.gc.enabled ? 'ON' : 'OFF' }}
        </UBadge>
        · dry-run
        <UBadge :color="status.gc.dry_run ? 'warning' : 'neutral'" variant="soft">
          {{ status.gc.dry_run ? 'ON' : 'OFF' }}
        </UBadge>
        <template v-if="!status.gc.enabled">— a manual run answers "image cache GC is disabled".</template>
      </p>

      <UTable class="mt-3" :data="gcRows" :columns="gcColumns" />

      <div v-if="summary" class="mt-3">
        <p class="text-[13px] font-medium">
          {{ summaryKind }}
          <UBadge v-if="summary.dry_run" color="warning" variant="soft">dry-run</UBadge>
        </p>
        <UAlert class="mt-1" :color="summary.errors > 0 ? 'warning' : 'neutral'" variant="soft">
          <template #description>
            <p>{{ gcSummaryHeadline(summary) }}</p>
            <div v-for="m in summaryMirrors" :key="m.mirrorID" class="mt-2">
              <p class="text-[13px]">{{ m.headline }}</p>
              <ul v-if="m.failed.length" class="mt-1 ml-4 list-disc text-[13px]">
                <li v-for="(item, i) in m.failed" :key="i">
                  <code>{{ item.repository }}{{ item.tag ? ':' + item.tag : '' }}</code>: {{ item.error }}
                </li>
                <li v-if="m.hiddenFailed > 0">…and {{ m.hiddenFailed }} more</li>
              </ul>
            </div>
          </template>
        </UAlert>
      </div>

      <div class="mt-3 flex flex-wrap items-end gap-3">
        <UFormField label="Mirror">
          <USelect v-model="mirrorSel" :items="mirrorOptions" :disabled="running || refreshing" class="min-w-[180px]" />
        </UFormField>
        <UFormField label="Mode">
          <USelect v-model="dryRunOverride" :items="dryRunOptions" :disabled="running || refreshing" class="min-w-[260px]" />
        </UFormField>
        <UButton
          :color="effectiveDryRunValue ? 'primary' : 'error'"
          :loading="running"
          :disabled="running || refreshing"
          @click="askRun"
        >
          Run GC now
        </UButton>
      </div>

      <UAlert v-if="runError" class="mt-3" :color="runErrorColor" variant="soft" :description="runError" />
    </template>
  </UCard>

  <UModal v-model:open="confirmOpen" :title="confirmTitle">
    <template #body>
      <p>{{ confirmMessage }}</p>
    </template>
    <template #footer>
      <div class="flex justify-end gap-2">
        <UButton color="neutral" variant="outline" @click="confirmOpen = false">Cancel</UButton>
        <UButton :color="confirmDestructive ? 'error' : 'primary'" @click="runConfirmed">Confirm</UButton>
      </div>
    </template>
  </UModal>
</template>

<script setup lang="ts">
import { fetchImageCacheGCStatus, runImageCacheGC } from '~/api/client'
import type { ImageCacheGCStatus, ImageCacheGCRunSummary, ImageCachePruneAllItem } from '~/api/types'
import {
  GCMirrorAll,
  effectiveDryRun,
  gcDryRunOptions,
  gcMirrorHeadline,
  gcMirrorId,
  gcMirrorOptions,
  gcMirrorScopeText,
  gcRunRequest,
  gcSummaryHeadline,
  type GCDryRunOverride,
} from '~/utils/imageCacheGC'

const props = defineProps<{
  mirrors: { id: string }[]
}>()

const POLL_MS = 30_000
// Failed-item lists are capped so a large catalog cannot stall the render.
const FAILED_CAP = 100

const status = ref<ImageCacheGCStatus | null>(null)
const loading = ref(true)
const refreshing = ref(false)
const notConfigured = ref(false)
const loadError = ref<string | null>(null)

const running = ref(false)
const runResult = ref<ImageCacheGCRunSummary | null>(null)
const runError = ref<string | null>(null)
const runErrorColor = ref<'error' | 'warning'>('error')

// USelect rejects an empty item value, so the selector uses the GCMirrorAll
// sentinel; gcMirrorId maps it to the API's empty mirror_id at request time.
const mirrorSel = ref<string>(GCMirrorAll)
const dryRunOverride = ref<GCDryRunOverride>('default')

const confirmOpen = ref(false)
const confirmTitle = ref('')
const confirmMessage = ref('')
const confirmDestructive = ref(false)

let pollTimer: number | undefined
let inFlight = false

const gcColumns = [
  { id: 'label', accessorKey: 'label', header: '' },
  { id: 'value', accessorKey: 'value', header: '' },
]

const gcRows = computed(() => {
  const s = status.value
  if (!s) return []
  return [
    { label: 'Max age', value: s.gc.max_age },
    { label: 'Schedule', value: s.gc.schedule },
    { label: 'Last run', value: s.gc.last_run_at ? formatTime(s.gc.last_run_at) : 'never' },
    { label: 'Next run (est.)', value: s.gc.enabled && s.gc.next_run_at ? formatTime(s.gc.next_run_at) : '—' },
    { label: 'Tracked tags', value: String(s.tracked_tags) },
    { label: 'Oldest activity', value: s.oldest_activity ? formatTime(s.oldest_activity) : '—' },
    { label: 'Collected at', value: formatTime(s.collected_at) },
  ]
})

const configDryRun = computed(() => status.value?.gc.dry_run ?? false)
const effectiveDryRunValue = computed(() => effectiveDryRun(configDryRun.value, dryRunOverride.value))

const mirrorOptions = computed(() => gcMirrorOptions(props.mirrors))

const dryRunOptions = computed(() => gcDryRunOptions(configDryRun.value))

// The manual run response is itself the new last_run_summary; until the next
// run it is rendered in place of the status-carried one.
const summary = computed(() => runResult.value ?? status.value?.gc.last_run_summary ?? null)
const summaryKind = computed(() => (runResult.value ? 'Run result' : 'Last run'))

interface MirrorSummaryView {
  mirrorID: string
  headline: string
  failed: ImageCachePruneAllItem[]
  hiddenFailed: number
}

const summaryMirrors = computed<MirrorSummaryView[]>(() => {
  const s = summary.value
  if (!s) return []
  return s.mirrors.map((m) => {
    const failed = m.failed ?? []
    return {
      mirrorID: m.mirror_id,
      headline: gcMirrorHeadline(m),
      failed: failed.slice(0, FAILED_CAP),
      hiddenFailed: Math.max(0, failed.length - FAILED_CAP),
    }
  })
})

onMounted(() => {
  void loadStatus()
  pollTimer = window.setInterval(() => void loadStatus(), POLL_MS)
})

onUnmounted(() => {
  if (pollTimer !== undefined) window.clearInterval(pollTimer)
})

async function loadStatus(): Promise<void> {
  if (inFlight) return
  inFlight = true
  refreshing.value = true
  try {
    status.value = await fetchImageCacheGCStatus()
    notConfigured.value = false
    loadError.value = null
  } catch (e) {
    if (errorStatus(e) === 404) {
      // No mirrors configured: GET /image-cache answers 200 with mirrors: [],
      // but GET /image-cache/gc answers 404 — distinguish via the status code.
      notConfigured.value = true
      status.value = null
      loadError.value = null
    } else {
      loadError.value = errorMessage(e, 'Failed to load image-cache GC status')
    }
  } finally {
    inFlight = false
    refreshing.value = false
    loading.value = false
  }
}

function askRun(): void {
  const destructive = !effectiveDryRunValue.value
  confirmDestructive.value = destructive
  const scope = gcMirrorScopeText(mirrorSel.value)
  if (destructive) {
    confirmTitle.value = 'Run GC now (deletes manifests)'
    confirmMessage.value = `Run the TTL garbage collector on ${scope}? Tags with no activity for ${status.value?.gc.max_age ?? ''} are unlinked immediately; blob bytes are reclaimed by Zot GC after gcDelay.`
  } else {
    confirmTitle.value = 'Run GC dry-run now (no deletion)'
    confirmMessage.value = `Run a dry-run sweep on ${scope}? Candidates are reported only — no manifests are deleted.`
  }
  confirmOpen.value = true
}

async function runConfirmed(): Promise<void> {
  confirmOpen.value = false
  await executeRun()
}

async function executeRun(): Promise<void> {
  running.value = true
  runError.value = null
  runResult.value = null
  try {
    const mirrorId = gcMirrorId(mirrorSel.value)
    runResult.value = await runImageCacheGC(gcRunRequest(mirrorId, dryRunOverride.value))
    // The run response is the new last_run_summary; a status refresh updates
    // last_run_at / next_run_at / tracked_tags alongside it.
    await loadStatus()
  } catch (e) {
    if (errorStatus(e) === 409) {
      runErrorColor.value = 'warning'
      runError.value = 'GC already in progress — a sweep is running (sweeper or another admin).'
      await loadStatus()
    } else {
      runErrorColor.value = 'error'
      runError.value = errorMessage(e, 'GC run failed')
    }
  } finally {
    running.value = false
  }
}

function errorStatus(e: unknown): number | undefined {
  return (e as { response?: { status?: number } }).response?.status
}

function errorMessage(e: unknown, fallback: string): string {
  const err = e as { response?: { data?: { message?: string } }; message?: string }
  return err.response?.data?.message || err.message || fallback
}

function formatTime(t: string): string {
  if (!t) return '-'
  const d = new Date(t)
  if (isNaN(d.getTime())) return '-'
  return d.toLocaleString()
}
</script>
