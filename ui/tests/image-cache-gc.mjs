// image-cache-gc.mjs — Node stdlib harness for the image-cache GC helpers.
//
// It transpiles and imports the ACTUAL ui/app/utils/imageCacheGC.ts (never a
// copy) and pins the contracts the panel depends on: the tri-state dry-run
// override mapping (pointer semantics — 'default' must OMIT the dry_run key so
// the backend falls back to the configured value), and the headline renderings.
// Run with:
//   node --experimental-vm-modules tests/image-cache-gc.mjs

import { mkdirSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { fileURLToPath, pathToFileURL } from 'node:url'
import { dirname, join } from 'node:path'
import ts from 'typescript'

const here = dirname(fileURLToPath(import.meta.url))
const uiDir = join(here, '..')
const harnessDir = join(uiDir, 'node_modules', '.image-cache-gc-harness')

let failures = 0
function check(name, cond, detail = '') {
  if (cond) {
    console.log(`ok   - ${name}`)
  } else {
    failures++
    console.log(`FAIL - ${name}${detail ? `: ${detail}` : ''}`)
  }
}

rmSync(harnessDir, { recursive: true, force: true })
mkdirSync(harnessDir, { recursive: true })

const src = readFileSync(join(uiDir, 'app', 'utils', 'imageCacheGC.ts'), 'utf8')
// The `~/api/types` import is type-only (`import type`), so the transpiler
// erases it entirely — no module-loader rewrite is needed.
const js = ts.transpileModule(src, {
  compilerOptions: { module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2022 },
}).outputText
writeFileSync(join(harnessDir, 'imageCacheGC.mjs'), js)

const gc = await import(pathToFileURL(join(harnessDir, 'imageCacheGC.mjs')).href)

// --- effectiveDryRun (truth table: config × override) ---------------------

{
  const cases = [
    ['config true, override default', true, 'default', true],
    ['config true, override true', true, 'true', true],
    ['config true, override false', true, 'false', false],
    ['config false, override default', false, 'default', false],
    ['config false, override true', false, 'true', true],
    ['config false, override false', false, 'false', false],
  ]
  for (const [name, configDryRun, override, want] of cases) {
    const got = gc.effectiveDryRun(configDryRun, override)
    check(`effectiveDryRun(${name})`, got === want, String(got))
  }
}

// --- gcRunRequest (pointer semantics) -------------------------------------

{
  const def = gc.gcRunRequest('mirror-a', 'default')
  check('gcRunRequest(default) omits the dry_run key', !('dry_run' in def), JSON.stringify(def))
  check('gcRunRequest(default) carries mirror_id', def.mirror_id === 'mirror-a', JSON.stringify(def))

  const forcedTrue = gc.gcRunRequest('mirror-a', 'true')
  check('gcRunRequest(true) sends dry_run: true', forcedTrue.dry_run === true, JSON.stringify(forcedTrue))

  const forcedFalse = gc.gcRunRequest('mirror-a', 'false')
  check('gcRunRequest(false) sends dry_run: false', forcedFalse.dry_run === false, JSON.stringify(forcedFalse))

  const all = gc.gcRunRequest('', 'default')
  check("gcRunRequest('') sends mirror_id: '' (all mirrors)", all.mirror_id === '', JSON.stringify(all))
  check("gcRunRequest('') still omits dry_run for 'default'", !('dry_run' in all), JSON.stringify(all))
}

// --- gcSummaryHeadline -----------------------------------------------------

{
  const base = {
    started_at: '2026-12-23T10:00:00Z',
    finished_at: '2026-12-23T10:01:00Z',
    dry_run: true,
    mirrors: [],
    candidates: 12,
    pruned: 0,
    errors: 1,
    skipped_unknown: 3,
  }
  check(
    'gcSummaryHeadline(dry-run) says Dry-run with counts',
    gc.gcSummaryHeadline(base) === 'Dry-run: 12 candidate(s), 0 pruned, 1 error(s), 3 unknown-age',
    gc.gcSummaryHeadline(base),
  )
  check(
    'gcSummaryHeadline(real run) says Run',
    gc.gcSummaryHeadline({ ...base, dry_run: false, pruned: 12, errors: 0 }) === 'Run: 12 candidate(s), 12 pruned, 0 error(s), 3 unknown-age',
    gc.gcSummaryHeadline({ ...base, dry_run: false, pruned: 12, errors: 0 }),
  )
  check(
    'gcSummaryHeadline(zero candidates) renders zeros',
    gc.gcSummaryHeadline({ ...base, candidates: 0, errors: 0, skipped_unknown: 0 }) === 'Dry-run: 0 candidate(s), 0 pruned, 0 error(s), 0 unknown-age',
    gc.gcSummaryHeadline({ ...base, candidates: 0, errors: 0, skipped_unknown: 0 }),
  )
  check(
    'gcSummaryHeadline passes the backend message through',
    gc.gcSummaryHeadline({ ...base, message: 'image cache GC is disabled' }) ===
      'Dry-run: 12 candidate(s), 0 pruned, 1 error(s), 3 unknown-age — image cache GC is disabled',
    gc.gcSummaryHeadline({ ...base, message: 'image cache GC is disabled' }),
  )
  check(
    'gcSummaryHeadline surfaces skipped_unknown as unknown-age',
    gc.gcSummaryHeadline({ ...base, skipped_unknown: 7 }).includes('7 unknown-age'),
    gc.gcSummaryHeadline({ ...base, skipped_unknown: 7 }),
  )
}

// --- gcMirrorHeadline ------------------------------------------------------

{
  const mirror = {
    mirror_id: 'mirror-a',
    repositories: 4,
    tags_scanned: 40,
    candidates: 5,
    pruned: 0,
    errors: 1,
    skipped_unknown: 2,
  }
  check(
    'gcMirrorHeadline renders the per-mirror counts',
    gc.gcMirrorHeadline(mirror) === 'mirror-a: 4 repo(s), 40 tag(s) scanned, 5 candidate(s), 0 pruned, 1 error(s), 2 unknown-age',
    gc.gcMirrorHeadline(mirror),
  )
  check(
    'gcMirrorHeadline surfaces a whole-mirror error',
    gc.gcMirrorHeadline({ ...mirror, error: 'mirror unreachable' }) === 'mirror-a: error — mirror unreachable',
    gc.gcMirrorHeadline({ ...mirror, error: 'mirror unreachable' }),
  )
  check(
    'gcMirrorHeadline counts failed items',
    gc.gcMirrorHeadline({ ...mirror, failed: [{ repository: 'lib/alpine', tag: '3.18', pruned: false, error: 'boom' }] }).includes(', 1 failed item(s)'),
    gc.gcMirrorHeadline({ ...mirror, failed: [{ repository: 'lib/alpine', tag: '3.18', pruned: false, error: 'boom' }] }),
  )
  check(
    'gcMirrorHeadline passes the mirror message through',
    gc.gcMirrorHeadline({ ...mirror, message: 'truncated' }).endsWith(' — truncated'),
    gc.gcMirrorHeadline({ ...mirror, message: 'truncated' }),
  )
}

rmSync(harnessDir, { recursive: true, force: true })

if (failures > 0) {
  console.error(`\n${failures} harness assertion(s) failed`)
  process.exit(1)
}
console.log('\nall image-cache-gc assertions passed')
