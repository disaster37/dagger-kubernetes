// image-cache-gc.mjs — Node stdlib harness for the image-cache GC helpers.
//
// It transpiles and imports the ACTUAL ui/app/utils/imageCacheGC.ts (never a
// copy) and pins the contracts the panel depends on: the tri-state dry-run
// override mapping (pointer semantics — 'default' must OMIT the dry_run key so
// the backend falls back to the configured value), the mirror selector contract
// (USelect/Reka rejects empty item values, so 'all mirrors' is the 'all'
// sentinel mapped to the API's empty mirror_id only at request time), and the
// headline renderings.
// Run with:
//   node --experimental-vm-modules tests/image-cache-gc.mjs

import { mkdirSync, readFileSync, readdirSync, rmSync, statSync, writeFileSync } from 'node:fs'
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


// --- mirror selector: 'all' sentinel, no empty item value ------------------
//
// Regression: the panel used `{ label: 'All mirrors', value: '' }`, which Reka
// UI rejects at render time ("A <SelectItem /> must have a value prop that is
// not an empty string"), breaking the whole /image-cache page for admins.

{
  check('GCMirrorAll sentinel is the non-empty string all', gc.GCMirrorAll === 'all', String(gc.GCMirrorAll))

  const mirrors = [{ id: 'zot-a' }, { id: 'zot-b' }]
  const opts = gc.gcMirrorOptions(mirrors)
  check('gcMirrorOptions keeps All mirrors first', opts[0].label === 'All mirrors', JSON.stringify(opts[0]))
  check('gcMirrorOptions All mirrors value is the all sentinel', opts[0].value === gc.GCMirrorAll, JSON.stringify(opts[0]))
  check('gcMirrorOptions exposes one entry per mirror', opts.length === mirrors.length + 1, String(opts.length))
  check(
    'gcMirrorOptions no item has an empty value',
    opts.every((o) => o.value !== ''),
    JSON.stringify(opts),
  )
  check(
    'gcMirrorOptions mirror values are the mirror IDs unchanged',
    opts[1].value === 'zot-a' && opts[1].label === 'zot-a' && opts[2].value === 'zot-b',
    JSON.stringify(opts.slice(1)),
  )
  check(
    'gcMirrorOptions with no mirrors still offers only a non-empty All entry',
    gc.gcMirrorOptions([]).length === 1 && gc.gcMirrorOptions([])[0].value === gc.GCMirrorAll,
    JSON.stringify(gc.gcMirrorOptions([])),
  )
}

// --- gcMirrorId (selector value -> API mirror_id) --------------------------

{
  check("'all' maps to the API all-mirrors representation ''", gc.gcMirrorId(gc.GCMirrorAll) === '', gc.gcMirrorId(gc.GCMirrorAll) || '<empty>')
  check('a specific mirror ID is forwarded unchanged', gc.gcMirrorId('zot-a') === 'zot-a', gc.gcMirrorId('zot-a'))
  check('an unknown value is not silently rewritten', gc.gcMirrorId('weird id') === 'weird id', gc.gcMirrorId('weird id'))
}

// --- gcMirrorScopeText (confirmation copy) --------------------------------

{
  check("scope text for 'all' says all mirrors", gc.gcMirrorScopeText(gc.GCMirrorAll) === 'all mirrors', gc.gcMirrorScopeText(gc.GCMirrorAll))
  check('scope text names a specific mirror', gc.gcMirrorScopeText('zot-a') === 'mirror zot-a', gc.gcMirrorScopeText('zot-a'))
}

// --- dry-run selector options ---------------------------------------------

{
  for (const configDryRun of [true, false]) {
    const opts = gc.gcDryRunOptions(configDryRun)
    check(
      `gcDryRunOptions(config ${configDryRun}) offers default/true/false in order`,
      opts.map((o) => o.value).join(',') === 'default,true,false',
      JSON.stringify(opts.map((o) => o.value)),
    )
    check(
      `gcDryRunOptions(config ${configDryRun}) no item has an empty value`,
      opts.every((o) => o.value !== ''),
      JSON.stringify(opts),
    )
    check(
      `gcDryRunOptions(config ${configDryRun}) default label states the configured mode`,
      opts[0].label === `Config default (dry-run: ${configDryRun ? 'on' : 'off'})`,
      opts[0].label,
    )
  }
  check(
    'gcDryRunOptions keeps the destructive real-run label',
    gc.gcDryRunOptions(true)[2].label === 'Real run — deletes manifests',
    gc.gcDryRunOptions(true)[2].label,
  )
}

// --- end-to-end request mapping: All mirrors == the previous payload ------

{
  const allDefault = gc.gcRunRequest(gc.gcMirrorId(gc.GCMirrorAll), 'default')
  check(
    "All mirrors + default sends exactly the previous body {mirror_id: ''}",
    JSON.stringify(allDefault) === JSON.stringify({ mirror_id: '' }),
    JSON.stringify(allDefault),
  )

  const specificDefault = gc.gcRunRequest(gc.gcMirrorId('zot-a'), 'default')
  check(
    'specific mirror + default sends exactly the previous body',
    JSON.stringify(specificDefault) === JSON.stringify({ mirror_id: 'zot-a' }),
    JSON.stringify(specificDefault),
  )

  const allReal = gc.gcRunRequest(gc.gcMirrorId(gc.GCMirrorAll), 'false')
  check(
    "All mirrors + real run sends {mirror_id: '', dry_run: false}",
    JSON.stringify(allReal) === JSON.stringify({ mirror_id: '', dry_run: false }),
    JSON.stringify(allReal),
  )

  const specificDry = gc.gcRunRequest(gc.gcMirrorId('zot-a'), 'true')
  check(
    'specific mirror + dry-run override sends {mirror_id, dry_run: true}',
    JSON.stringify(specificDry) === JSON.stringify({ mirror_id: 'zot-a', dry_run: true }),
    JSON.stringify(specificDry),
  )

  check(
    "All mirrors + 'default' keeps the dry_run key absent (pointer semantics)",
    !('dry_run' in allDefault),
    JSON.stringify(allDefault),
  )
}

// --- static scan: no USelect item may carry an empty value ----------------
//
// Covers every option list in the SPA, not just the GC panel. Native
// <option value=""> placeholders are legal and deliberately not flagged: they
// are matched only when written as an items/options object property.

{
  const offenders = []
  let nativeEmptyOptions = 0
  const walk = (dir) => {
    for (const entry of readdirSync(dir)) {
      const path = join(dir, entry)
      const st = statSync(path)
      if (st.isDirectory()) {
        walk(path)
        continue
      }
      if (!path.endsWith('.vue') && !path.endsWith('.ts')) continue
      const text = readFileSync(path, 'utf8')
      const rel = path.slice(uiDir.length + 1)
      nativeEmptyOptions += (text.match(/<option value="">/g) || []).length
      const lines = text.split('\n')
      lines.forEach((line, i) => {
        if (/^\s*(\/\/|\*|\/\*)/.test(line)) return
        if (/value:\s*(''|""|``)\s*[,}]/.test(line)) offenders.push(`${rel}:${i + 1}: ${line.trim()}`)
        // <USelect> bound to an inline items array containing value: ''
        if (/<USelect[^>]*:items="\[/.test(line) && /value:\s*(''|"")/.test(line)) {
          offenders.push(`${rel}:${i + 1}: ${line.trim()}`)
        }
      })
    }
  }
  walk(join(uiDir, 'app'))
  check('no option object in ui/app has an empty value', offenders.length === 0, offenders.join(' | '))
  check('the GC panel ships no empty option value', !offenders.some((o) => o.includes('ImageCacheGCPanel')), offenders.join(' | '))
  // Sanity: the legal native form still exists, so the scan above is not
  // trivially green because it skipped the whole tree.
  check('static scan actually walked the app tree', readdirSync(join(uiDir, 'app')).length > 0, 'empty app dir')
  check('native <option value=""> placeholders were seen and left alone', nativeEmptyOptions >= 1, String(nativeEmptyOptions))
}

// --- the GC panel wires the shared selector helpers -----------------------

{
  const panel = readFileSync(join(uiDir, 'app', 'components', 'ImageCacheGCPanel.vue'), 'utf8')
  check(
    'panel seeds the selector with the GCMirrorAll sentinel',
    panel.includes('ref<string>(GCMirrorAll)'),
    'mirrorSel initialiser',
  )
  check(
    'panel builds the selector items through gcMirrorOptions',
    panel.includes('gcMirrorOptions(props.mirrors)'),
    'mirrorOptions',
  )
  check(
    'panel maps the selection through gcMirrorId before the request',
    panel.includes('gcMirrorId(mirrorSel.value)'),
    'executeRun mapping',
  )
  check(
    'panel scope copy goes through gcMirrorScopeText',
    panel.includes('gcMirrorScopeText(mirrorSel.value)'),
    'askRun scope',
  )
  check(
    "panel no longer compares the selection against ''",
    !panel.includes("mirrorSel.value === ''"),
    'stale empty-string comparison',
  )
}

rmSync(harnessDir, { recursive: true, force: true })

if (failures > 0) {
  console.error(`\n${failures} harness assertion(s) failed`)
  process.exit(1)
}
console.log('\nall image-cache-gc assertions passed')
