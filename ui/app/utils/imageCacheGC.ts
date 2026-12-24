import type { ImageCacheGCMirrorResult, ImageCacheGCRunRequest, ImageCacheGCRunSummary } from '~/api/types'

// GCDryRunOverride is the tri-state dry-run selector value: 'default' follows
// the configured image_cache.gc.dry_run, 'true'/'false' force the mode for
// this run only.
export type GCDryRunOverride = 'default' | 'true' | 'false'

// effectiveDryRun resolves the tri-state override against the configured
// dry_run: 'default' follows the config, anything else forces the run mode.
export function effectiveDryRun(configDryRun: boolean, override: GCDryRunOverride): boolean {
  if (override === 'true') return true
  if (override === 'false') return false
  return configDryRun
}

// gcRunRequest builds the POST /api/v1/image-cache/gc/run body. The backend
// dry_run field is a pointer: 'default' omits the key entirely so the server
// falls back to the configured dry_run; an explicit override sends the
// boolean. An empty mirrorID means "all mirrors".
export function gcRunRequest(mirrorID: string, override: GCDryRunOverride): ImageCacheGCRunRequest {
  const req: ImageCacheGCRunRequest = { mirror_id: mirrorID }
  if (override === 'true') req.dry_run = true
  else if (override === 'false') req.dry_run = false
  return req
}

// gcSummaryHeadline renders the one-line overall result of a GC run, passing
// through the backend message (e.g. "image cache GC is disabled") when present.
// skipped_unknown counts tags whose age could not be resolved (no parseable
// created even after multi-arch index resolution): they are tracked with
// first-seen grace, not skipped permanently, so the label says "unknown-age".
export function gcSummaryHeadline(s: ImageCacheGCRunSummary): string {
  const mode = s.dry_run ? 'Dry-run' : 'Run'
  let headline = `${mode}: ${s.candidates} candidate(s), ${s.pruned} pruned, ${s.errors} error(s), ${s.skipped_unknown} unknown-age`
  if (s.message) headline += ` — ${s.message}`
  return headline
}

// gcMirrorHeadline renders the one-line per-mirror result of a GC run.
export function gcMirrorHeadline(m: ImageCacheGCMirrorResult): string {
  if (m.error) return `${m.mirror_id}: error — ${m.error}`
  let headline = `${m.mirror_id}: ${m.repositories} repo(s), ${m.tags_scanned} tag(s) scanned, ${m.candidates} candidate(s), ${m.pruned} pruned, ${m.errors} error(s), ${m.skipped_unknown} unknown-age`
  const failed = m.failed?.length ?? 0
  if (failed > 0) headline += `, ${failed} failed item(s)`
  if (m.message) headline += ` — ${m.message}`
  return headline
}
