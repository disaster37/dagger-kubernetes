<template>
  <div>
    <h1 class="mb-6 text-2xl font-semibold">Image cache</h1>
    <p class="mb-4 max-w-[760px] text-[13px] text-muted">
      The local Zot mirrors cache upstream images on demand. Repositories are listed from the
      registry catalog; tags and sizes are resolved only when a repository is expanded.
      Pruning unlinks a manifest immediately; unreferenced blob bytes are reclaimed
      automatically by Zot's online GC after <code>gcDelay</code> on the next
      <code>gcInterval</code> cycle.
    </p>

    <ImageCacheGCPanel :mirrors="info?.mirrors ?? []" />

    <div class="mb-4 max-w-[320px]">
      <UInput
        v-model="query"
        icon="i-lucide-search"
        placeholder="Filter repositories…"
        :loading="loading"
        @keyup.enter="load"
      />
    </div>

    <div v-if="loading" class="py-12 text-center text-muted">
      <UIcon name="i-lucide-loader-circle" class="mx-auto size-7 animate-spin text-primary" />
      <p class="mt-3">Loading mirrors...</p>
    </div>

    <UAlert v-else-if="error" color="error" variant="soft" :description="error">
      <template #actions>
        <UButton color="error" variant="soft" @click="load">Retry</UButton>
      </template>
    </UAlert>

    <UEmpty
      v-else-if="!info || info.mirrors.length === 0"
      icon="i-lucide-package-x"
      title="No image-cache mirrors configured"
      description="Enable imageCache.enabled in the Helm chart."
    />

    <div v-else>
      <UCard v-for="mirror in info.mirrors" :key="mirror.id" class="mb-4">
        <div class="flex flex-wrap items-start justify-between gap-3">
          <div>
            <h3 class="font-semibold">{{ mirror.id }}</h3>
            <p class="mt-1 text-[13px] text-muted">
              <code>{{ mirror.host }}</code> &rarr; <code>{{ mirror.upstream }}</code>
              <UBadge :color="mirror.reachable ? 'success' : 'error'" variant="soft">
                {{ mirror.reachable ? 'reachable' : 'unreachable' }}
              </UBadge>
              <UBadge color="neutral" variant="soft">backend: {{ mirror.backend }}</UBadge>
              <UBadge color="neutral" variant="soft">{{ mirror.repository_count }} repositories</UBadge>
            </p>
          </div>
          <div class="flex gap-2">
            <UButton color="neutral" variant="outline" :loading="busy[mirror.id]" @click="askPruneSelected(mirror)">
              {{ busy[mirror.id] ? 'Working…' : `Prune selected (${selectedCount(mirror)})` }}
            </UButton>
            <UButton color="error" variant="soft" :loading="busy[mirror.id]" @click="askPruneAll(mirror)">
              Prune all
            </UButton>
          </div>
        </div>

        <UAlert
          v-if="mirror.error"
          class="mt-2"
          color="warning"
          variant="soft"
          :description="mirror.error"
        />

        <div v-if="mirror.repositories.length" class="mt-3 divide-y divide-default">
          <div v-for="repo in mirror.repositories" :key="repo" class="py-2">
            <div class="flex flex-wrap items-center justify-between gap-2">
              <UButton
                color="neutral"
                variant="ghost"
                :icon="isExpanded(mirror.id, repo) ? 'i-lucide-chevron-down' : 'i-lucide-chevron-right'"
                :loading="loadingRepo[detailKey(mirror.id, repo)]"
                @click="toggleRepo(mirror.id, repo)"
              >
                <code>{{ repo }}</code>
              </UButton>
              <span v-if="isExpanded(mirror.id, repo)" class="text-[13px] text-muted">
                {{ tagCountLabel(mirror.id, repo) }}
              </span>
            </div>

            <div v-if="isExpanded(mirror.id, repo)" class="mt-2">
              <UAlert
                v-if="details[detailKey(mirror.id, repo)]?.error"
                class="mb-2"
                color="warning"
                variant="soft"
                :description="details[detailKey(mirror.id, repo)]!.error"
              />
              <UTable
                v-if="(details[detailKey(mirror.id, repo)]?.tags.length ?? 0) > 0"
                :data="tagRows(mirror.id, repo)"
                :columns="tagColumns"
              >
                <template #select-cell="{ row }">
                  <UCheckbox
                    :model-value="isSelected(mirror.id, repo, row.original.tag)"
                    @update:model-value="toggle(mirror.id, repo, row.original.tag)"
                  />
                </template>
                <template #tag-cell="{ row }">
                  <code>{{ row.original.tag }}</code>
                </template>
                <template #digest-cell="{ row }">
                  <code>{{ row.original.digest }}</code>
                </template>
                <template #size_bytes-cell="{ row }">
                  {{ formatBytes(row.original.size_bytes) }}
                </template>
                <template #layer_count-cell="{ row }">
                  {{ formatLayers(row.original.layer_count) }}
                </template>
              </UTable>
              <p v-else-if="!loadingRepo[detailKey(mirror.id, repo)]" class="text-[13px] text-muted">
                No cached tags in this repository.
              </p>
            </div>
          </div>
        </div>
        <p v-else-if="mirror.reachable" class="mt-2 text-[13px] text-muted">
          No cached images{{ query ? ' matching this filter' : '' }}.
        </p>

        <UAlert
          v-if="pruneResults[mirror.id]"
          class="mt-2"
          color="neutral"
          variant="soft"
          :description="pruneSummary(pruneResults[mirror.id]!)"
        >
          <template v-if="failedPruneItems(pruneResults[mirror.id]!).length" #description>
            <p>{{ pruneSummary(pruneResults[mirror.id]!) }}</p>
            <ul class="mt-1 ml-4 list-disc">
              <li v-for="(item, i) in failedPruneItems(pruneResults[mirror.id]!)" :key="i">
                <code>{{ item.repository }}{{ item.tag ? ':' + item.tag : '' }}</code>: {{ item.error }}
              </li>
            </ul>
          </template>
        </UAlert>

        <UAlert
          v-if="pruneAllResults[mirror.id]"
          class="mt-2"
          color="neutral"
          variant="soft"
          :description="pruneAllSummary(pruneAllResults[mirror.id]!)"
        >
          <template #description>
            <p>{{ pruneAllSummary(pruneAllResults[mirror.id]!) }}</p>
            <p v-if="pruneAllResults[mirror.id]!.error" class="text-error">{{ pruneAllResults[mirror.id]!.error }}</p>
            <ul v-if="(pruneAllResults[mirror.id]!.failed || []).length" class="mt-1 ml-4 list-disc">
              <li v-for="(item, i) in pruneAllResults[mirror.id]!.failed" :key="i">
                <code>{{ item.repository }}{{ item.tag ? ':' + item.tag : '' }}</code>: {{ item.error }}
              </li>
            </ul>
          </template>
        </UAlert>

        <UAlert
          v-if="pruneErrors[mirror.id]"
          class="mt-2"
          color="error"
          variant="soft"
          :description="pruneErrors[mirror.id]"
        />
      </UCard>
    </div>

    <UModal v-model:open="confirmOpen" :title="confirmTitle">
      <template #body>
        <p>{{ confirmMessage }}</p>
      </template>
      <template #footer>
        <div class="flex justify-end gap-2">
          <UButton color="neutral" variant="outline" @click="confirmOpen = false">Cancel</UButton>
          <UButton color="error" @click="runConfirmed">Confirm</UButton>
        </div>
      </template>
    </UModal>
  </div>
</template>

<script setup lang="ts">
import { fetchImageCacheInfo, fetchImageCacheRepository, pruneAllImageCache, pruneImageCache } from '~/api/client'
import type {
  ImageCacheInfo,
  ImageCacheMirrorInfo,
  ImageCachePruneAllResult,
  ImageCachePruneRef,
  ImageCachePruneResult,
  ImageCacheRepositoryDetail,
} from '~/api/types'

definePageMeta({ admin: true })

const info = ref<ImageCacheInfo | null>(null)
const loading = ref(true)
const error = ref<string | null>(null)
const query = ref('')
const selected = ref<Record<string, boolean>>({})
const busy = ref<Record<string, boolean>>({})
const pruneResults = ref<Record<string, ImageCachePruneResult>>({})
const pruneAllResults = ref<Record<string, ImageCachePruneAllResult['mirrors'][number]>>({})
const pruneErrors = ref<Record<string, string>>({})

// Lazily loaded per-repository details, keyed by mirror + repository. Only
// expanded repositories are fetched, so the page never walks every tag.
const details = ref<Record<string, ImageCacheRepositoryDetail>>({})
const loadingRepo = ref<Record<string, boolean>>({})

const confirmOpen = ref(false)
const confirmTitle = ref('')
const confirmMessage = ref('')
let confirmAction: (() => void) | null = null
let queryTimer: ReturnType<typeof setTimeout> | null = null

const tagColumns = [
  { id: 'select', header: '' },
  { id: 'tag', accessorKey: 'tag', header: 'Tag' },
  { id: 'digest', accessorKey: 'digest', header: 'Digest' },
  { id: 'size_bytes', accessorKey: 'size_bytes', header: 'Size' },
  { id: 'layer_count', accessorKey: 'layer_count', header: 'Layers' },
]

interface TagRow {
  tag: string
  digest: string
  size_bytes: number
  layer_count: number
}

function detailKey(mirrorId: string, repo: string): string {
  return `${mirrorId}\u0000${repo}`
}

function tagRows(mirrorId: string, repo: string): TagRow[] {
  const detail = details.value[detailKey(mirrorId, repo)]
  if (!detail) return []
  return detail.tags.map((tag) => ({
    tag: tag.tag,
    digest: tag.digest,
    size_bytes: tag.size_bytes,
    layer_count: tag.layer_count,
  }))
}

function tagCountLabel(mirrorId: string, repo: string): string {
  const detail = details.value[detailKey(mirrorId, repo)]
  if (!detail) return ''
  return `${detail.tags.length} tag(s)`
}

function isExpanded(mirrorId: string, repo: string): boolean {
  return Boolean(details.value[detailKey(mirrorId, repo)])
}

onMounted(load)

watch(query, () => {
  if (queryTimer) clearTimeout(queryTimer)
  queryTimer = setTimeout(() => load(), 300)
})

async function load(): Promise<void> {
  try {
    info.value = await fetchImageCacheInfo(query.value.trim() || undefined)
    error.value = null
    // Repository names may have changed (prune/filter): drop stale details.
    const live = new Set<string>()
    for (const mirror of info.value.mirrors) {
      for (const repo of mirror.repositories) live.add(detailKey(mirror.id, repo))
    }
    const next: Record<string, ImageCacheRepositoryDetail> = {}
    for (const [key, detail] of Object.entries(details.value)) {
      if (live.has(key)) next[key] = detail
    }
    details.value = next
  } catch (e) {
    error.value = errorMessage(e, 'Failed to load image cache')
  } finally {
    loading.value = false
  }
}

async function toggleRepo(mirrorId: string, repo: string): Promise<void> {
  const key = detailKey(mirrorId, repo)
  if (details.value[key]) {
    const next = { ...details.value }
    delete next[key]
    details.value = next
    return
  }
  await loadRepo(mirrorId, repo)
}

async function loadRepo(mirrorId: string, repo: string): Promise<void> {
  const key = detailKey(mirrorId, repo)
  loadingRepo.value = { ...loadingRepo.value, [key]: true }
  try {
    const detail = await fetchImageCacheRepository(mirrorId, repo)
    details.value = { ...details.value, [key]: detail }
  } catch (e) {
    error.value = errorMessage(e, `Failed to load ${repo}`)
  } finally {
    loadingRepo.value = { ...loadingRepo.value, [key]: false }
  }
}

function selKey(mirrorId: string, repo: string, tag: string): string {
  return `${mirrorId}\u0000${repo}\u0000${tag}`
}

function isSelected(mirrorId: string, repo: string, tag: string): boolean {
  return selected.value[selKey(mirrorId, repo, tag)] === true
}

function toggle(mirrorId: string, repo: string, tag: string): void {
  selected.value = { ...selected.value, [selKey(mirrorId, repo, tag)]: !isSelected(mirrorId, repo, tag) }
}

// Only loaded (expanded) repositories can contribute prune refs: the page never
// holds tags it did not fetch.
function selectedRefs(mirror: ImageCacheMirrorInfo): ImageCachePruneRef[] {
  const refs: ImageCachePruneRef[] = []
  for (const repo of mirror.repositories) {
    const detail = details.value[detailKey(mirror.id, repo)]
    if (!detail) continue
    for (const tag of detail.tags) {
      if (isSelected(mirror.id, repo, tag.tag)) {
        refs.push({ repository: repo, tag: tag.tag })
      }
    }
  }
  return refs
}

// selectedCount matches what "Prune selected" will actually send: only tags of
// currently listed (and expanded) repositories.
function selectedCount(mirror: ImageCacheMirrorInfo): number {
  return selectedRefs(mirror).length
}

function askPruneSelected(mirror: ImageCacheMirrorInfo): void {
  const refs = selectedRefs(mirror)
  if (refs.length === 0) {
    confirmTitle.value = 'Prune selected'
    confirmMessage.value = 'Expand a repository and select at least one image to prune.'
    confirmAction = null
    confirmOpen.value = true
    return
  }
  confirmTitle.value = 'Prune selected'
  confirmMessage.value = `Prune ${refs.length} image(s) from ${mirror.id}? The manifest is unlinked now; blob bytes are reclaimed by Zot GC after gcDelay.`
  confirmAction = () => pruneSelected(mirror, refs)
  confirmOpen.value = true
}

function askPruneAll(mirror: ImageCacheMirrorInfo): void {
  confirmTitle.value = 'Prune all'
  confirmMessage.value = `Prune every cached image from ${mirror.id}? The manifests are unlinked now; blob bytes are reclaimed by Zot GC after gcDelay.`
  confirmAction = () => pruneAll(mirror)
  confirmOpen.value = true
}

function runConfirmed() {
  confirmOpen.value = false
  confirmAction?.()
  confirmAction = null
}

async function pruneSelected(mirror: ImageCacheMirrorInfo, refs: ImageCachePruneRef[]): Promise<void> {
  await run(mirror.id, async () => {
    const result = await pruneImageCache(mirror.id, refs)
    pruneResults.value = { ...pruneResults.value, [mirror.id]: result }
    if (result.message) pruneErrors.value = { ...pruneErrors.value, [mirror.id]: result.message }
    // Drop the pruned refs from the selection.
    const next = { ...selected.value }
    for (const ref of refs) delete next[selKey(mirror.id, ref.repository, ref.tag ?? '')]
    selected.value = next
  })
}

async function pruneAll(mirror: ImageCacheMirrorInfo): Promise<void> {
  await run(mirror.id, async () => {
    const result = await pruneAllImageCache(mirror.id)
    const out = result.mirrors.find((m) => m.mirror_id === mirror.id) ?? result.mirrors[0]
    if (out) pruneAllResults.value = { ...pruneAllResults.value, [mirror.id]: out }
    if (result.message) pruneErrors.value = { ...pruneErrors.value, [mirror.id]: result.message }
  })
}

async function run(mirrorId: string, action: () => Promise<unknown>): Promise<void> {
  busy.value = { ...busy.value, [mirrorId]: true }
  pruneErrors.value = { ...pruneErrors.value, [mirrorId]: '' }
  try {
    await action()
    await refreshExpanded(mirrorId)
  } catch (e) {
    pruneErrors.value = { ...pruneErrors.value, [mirrorId]: errorMessage(e, 'Prune failed') }
  } finally {
    busy.value = { ...busy.value, [mirrorId]: false }
  }
}

// After a prune, re-list the catalog and re-resolve every repository the user
// still has expanded so the tags table reflects the deletion.
async function refreshExpanded(mirrorId: string): Promise<void> {
  const expanded = Object.keys(details.value)
    .filter((key) => key.startsWith(`${mirrorId}\u0000`))
    .map((key) => key.slice(mirrorId.length + 1))
  await load()
  await Promise.all(expanded.map((repo) => loadRepo(mirrorId, repo)))
}

function pruneSummary(result: ImageCachePruneResult): string {
  if (result.errors > 0) return `Pruned ${result.pruned}/${result.items.length} refs; ${result.errors} failed`
  return `Pruned ${result.pruned} ref(s).`
}

function failedPruneItems(result: ImageCachePruneResult) {
  return result.items.filter((i) => i.error)
}

function pruneAllSummary(result: ImageCachePruneAllResult['mirrors'][number]): string {
  return `Pruned ${result.manifests_pruned} manifest(s) across ${result.repositories_processed} repo(s), ${result.errors} error(s).`
}

function formatLayers(n: number): string {
  return n < 0 ? 'unknown' : String(n)
}

function formatBytes(n: number): string {
  if (n < 0) return 'unknown'
  if (n === 0) return '0 B'
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB']
  let value = n
  let i = 0
  while (value >= 1024 && i < units.length - 1) {
    value /= 1024
    i++
  }
  return `${value.toFixed(i === 0 ? 0 : 1)} ${units[i]}`
}

function errorMessage(e: unknown, fallback: string): string {
  const err = e as { response?: { data?: { message?: string } }; message?: string }
  return err.response?.data?.message || err.message || fallback
}
</script>
