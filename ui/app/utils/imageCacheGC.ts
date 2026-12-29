import type { ImageCacheGCMirrorResult, ImageCacheGCRunRequest, ImageCacheGCRunSummary } from '~/api/types'

// GCDryRunOverride is the tri-state dry-run selector value: 'default' follows
// the configured image_cache.gc.dry_run, 'true'/'false' force the mode for
// this run only.
export type GCDryRunOverride = 'default' | 'true' | 'false'

// GCMirrorAll is the mirror selector sentinel for "all mirrors". Reka UI's
// SelectItem rejects an empty-string value ("A <SelectItem /> must have a value
// prop that is not an empty string"), so the panel cannot use the API's
// empty-mirror_id representation as an option value; it selects 'all' instead
// and gcMirrorId maps it back at the request boundary.
export const GCMirrorAll = 'all'

// GCMirrorOption is one entry of the mirror selector.
export interface GCMirrorOption {
  label: string
  value: string
}

// gcMirrorOptions builds the mirror selector items: the all-mirrors sentinel
// first, then one entry per configured mirror. No value is ever empty.
export function gcMirrorOptions(mirrors: { id: string }[]): GCMirrorOption[] {
  return [
    { label: 'All mirrors', value: GCMirrorAll },
    ...mirrors.map((m) => ({ label: m.id, value: m.id })),
  ]
}

// gcMirrorId maps a selector value to the API mirror_id: the 'all' sentinel
// becomes '' (the backend's all-mirrors representation, unchanged), any other
// value is a mirror ID and is forwarded as-is.
export function gcMirrorId(selection: string): string {
  return selection === GCMirrorAll ? '' : selection
}

// gcMirrorScopeText renders the selector value in the run confirmation copy.
export function gcMirrorScopeText(selection: string): string {
  return selection === GCMirrorAll ? 'all mirrors' : `mirror ${selection}`
}

// GCDryRunOption is one entry of the tri-state dry-run selector.
export interface GCDryRunOption {
  label: string
  value: GCDryRunOverride
}

// gcDryRunOptions builds the tri-state dry-run selector items, labelled with
// the configured mode the 'default' entry falls back to.
export function gcDryRunOptions(configDryRun: boolean): GCDryRunOption[] {
  return [
    { label: `Config default (dry-run: ${configDryRun ? 'on' : 'off'})`, value: 'default' },
    { label: 'Dry-run — no deletion', value: 'true' },
    { label: 'Real run — deletes manifests', value: 'false' },
  ]
}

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
// boolean. mirrorID is the API value (an empty string means "all mirrors"), so
// callers holding a selector value map it through gcMirrorId first.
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
