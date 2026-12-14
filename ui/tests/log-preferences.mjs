// log-preferences.mjs — Node stdlib harness for the verbose-logs preference.
//
// It transpiles and imports the ACTUAL ui/app/utils/logVerbosePreference.ts and
// ui/app/composables/useVerboseLogsPreference.ts (never copies). The pure
// helpers are pinned to the resolution contract — URL query > storage > off —
// and the composable's factory is driven through injected deps so the browser
// behaviour (init, toggle, back/forward sync) is exercised without Nuxt.
// Run with:
//   node --experimental-vm-modules tests/log-preferences.mjs

import { mkdirSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { fileURLToPath, pathToFileURL } from 'node:url'
import { dirname, join } from 'node:path'
import ts from 'typescript'

const here = dirname(fileURLToPath(import.meta.url))
const uiDir = join(here, '..')
const harnessDir = join(uiDir, 'node_modules', '.log-preferences-harness')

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

function transpile(src) {
  return ts.transpileModule(src, {
    compilerOptions: { module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2022 },
  }).outputText
}

const lpSrc = readFileSync(join(uiDir, 'app', 'utils', 'logVerbosePreference.ts'), 'utf8')
writeFileSync(join(harnessDir, 'logVerbosePreference.mjs'), transpile(lpSrc))

// The composable imports its helpers through the `~` Nuxt alias, which Node
// cannot resolve; point that import at the sibling transpiled module. Its `vue`
// import resolves from ui/node_modules because the harness lives inside it.
const prefSrc = readFileSync(join(uiDir, 'app', 'composables', 'useVerboseLogsPreference.ts'), 'utf8')
const prefJs = transpile(prefSrc).replaceAll('~/utils/logVerbosePreference', './logVerbosePreference.mjs')
writeFileSync(join(harnessDir, 'useVerboseLogsPreference.mjs'), prefJs)

const lp = await import(pathToFileURL(join(harnessDir, 'logVerbosePreference.mjs')).href)
const prefs = await import(pathToFileURL(join(harnessDir, 'useVerboseLogsPreference.mjs')).href)

// --- parseVerboseQuery ----------------------------------------------------

{
  const cases = [
    ['1', '1', true],
    ['0', '0', false],
    ['true', 'true', true],
    ['false', 'false', false],
    ['TRUE (case-insensitive)', 'TRUE', true],
    ['False (case-insensitive)', 'False', false],
    ['other word', 'yes', undefined],
    ['empty string', '', undefined],
    ['untrimmed value', ' 1', undefined],
    ['repeated param (array)', ['1'], undefined],
    ['empty array', [], undefined],
    ['object', { verbose: '1' }, undefined],
    ['number', 1, undefined],
    ['null', null, undefined],
    ['undefined', undefined, undefined],
  ]
  for (const [name, input, want] of cases) {
    const got = lp.parseVerboseQuery(input)
    check(`parseVerboseQuery(${name})`, got === want, String(got))
  }
}

// --- parseStoredVerbose ---------------------------------------------------

{
  const cases = [
    ['1', '1', true],
    ['0', '0', false],
    ['stored "true" is not a stored value', 'true', undefined],
    ['stored "false" is not a stored value', 'false', undefined],
    ['empty string', '', undefined],
    ['other value', '2', undefined],
    ['null (no stored preference)', null, undefined],
  ]
  for (const [name, input, want] of cases) {
    const got = lp.parseStoredVerbose(input)
    check(`parseStoredVerbose(${name})`, got === want, String(got))
  }
}

// --- resolveVerbosePreference --------------------------------------------

{
  const cases = [
    ['query 1 beats storage 0', '1', '0', true],
    ['query 0 beats storage 1', '0', '1', false],
    ['query true beats storage 0', 'true', '0', true],
    ['query false beats storage 1', 'false', '1', false],
    ['no query falls back to stored 1', undefined, '1', true],
    ['no query falls back to stored 0', undefined, '0', false],
    ['no query, no storage defaults off', undefined, null, false],
    ['invalid query falls back to stored 1', 'yes', '1', true],
    ['array query falls back to stored 0', ['1'], '0', false],
    ['object query falls back to stored 1', {}, '1', true],
    ['number query defaults off', 42, null, false],
  ]
  for (const [name, query, stored, want] of cases) {
    const got = lp.resolveVerbosePreference(query, stored)
    check(`resolveVerbosePreference(${name})`, got === want, String(got))
  }
}

// --- verboseQueryValue ----------------------------------------------------

check('verboseQueryValue(true) = "1"', lp.verboseQueryValue(true) === '1', lp.verboseQueryValue(true))
check('verboseQueryValue(false) = "0"', lp.verboseQueryValue(false) === '0', lp.verboseQueryValue(false))
check(
  'VERBOSE_STORAGE_KEY is the namespaced key',
  lp.VERBOSE_STORAGE_KEY === 'dagger_kubernetes_logs_verbose',
  lp.VERBOSE_STORAGE_KEY,
)

// --- createVerboseLogsPreference ------------------------------------------

// recordingDeps builds the browser surface the factory consumes, recording
// every storage write and router.replace so the harness can assert on them.
function recordingDeps({ query = {}, stored = null, readStorage } = {}) {
  const writes = []
  const replaces = []
  const deps = {
    query,
    getQuery: () => query,
    replace: (location) => {
      replaces.push(location)
    },
    readStorage: readStorage ?? (() => stored),
    writeStorage: (value) => {
      writes.push(value)
    },
  }
  return { deps, writes, replaces }
}

// Initialisation: URL query > storage > off, and construction never writes.
{
  const cases = [
    ['stored "1" turns verbose on', {}, '1', true],
    ['stored "0" keeps it off', {}, '0', false],
    ['no storage defaults off', {}, null, false],
    ['query 0 beats stored 1', { verbose: '0' }, '1', false],
    ['query 1 beats stored 0', { verbose: '1' }, '0', true],
    ['invalid query falls back to stored 1', { verbose: 'yes' }, '1', true],
  ]
  for (const [name, query, stored, want] of cases) {
    const { deps, writes, replaces } = recordingDeps({ query, stored })
    const pref = prefs.createVerboseLogsPreference(deps)
    check(`createVerboseLogsPreference: ${name}`, pref.verbose.value === want, String(pref.verbose.value))
    check(`createVerboseLogsPreference: ${name} writes nothing`, writes.length === 0, JSON.stringify(writes))
    check(`createVerboseLogsPreference: ${name} rewrites no URL`, replaces.length === 0, JSON.stringify(replaces))
  }
}

// A deep link (query set at construction) must never write the storage.
{
  const { deps, writes, replaces } = recordingDeps({ query: { verbose: '1' }, stored: null })
  prefs.createVerboseLogsPreference(deps)
  check('a deep link does not persist the default', writes.length === 0 && replaces.length === 0, JSON.stringify(writes))
}

// setVerbose: update the ref, persist the value, merge it into the URL query.
{
  const { deps, writes, replaces } = recordingDeps({ query: { page: '2', verbose: '0' }, stored: '0' })
  const pref = prefs.createVerboseLogsPreference(deps)
  pref.setVerbose(true)
  check('setVerbose(true) updates the ref', pref.verbose.value === true)
  check('setVerbose(true) writes "1" once', writes.length === 1 && writes[0] === '1', JSON.stringify(writes))
  check(
    'setVerbose(true) merges the query and keeps other params',
    replaces.length === 1 && JSON.stringify(replaces[0]) === JSON.stringify({ query: { page: '2', verbose: '1' } }),
    JSON.stringify(replaces),
  )
}
{
  const { deps, writes, replaces } = recordingDeps({ query: {}, stored: '1' })
  const pref = prefs.createVerboseLogsPreference(deps)
  pref.setVerbose(false)
  check('setVerbose(false) updates the ref', pref.verbose.value === false)
  check('setVerbose(false) writes "0" once', writes.length === 1 && writes[0] === '0', JSON.stringify(writes))
  check(
    'setVerbose(false) replaces the URL with verbose=0',
    replaces.length === 1 && JSON.stringify(replaces[0]) === JSON.stringify({ query: { verbose: '0' } }),
    JSON.stringify(replaces),
  )
}

// syncFromQuery: reports a change only when the resolved value differs, so a
// caller refetches once per real URL change and never for the replace echo.
{
  const { deps, writes, replaces } = recordingDeps({ query: {}, stored: null })
  const pref = prefs.createVerboseLogsPreference(deps)
  check('syncFromQuery("1") reports a change', pref.syncFromQuery('1') === true && pref.verbose.value === true)
  check('syncFromQuery("1") again reports no change', pref.syncFromQuery('1') === false && pref.verbose.value === true)
  check('syncFromQuery("0") reports a change', pref.syncFromQuery('0') === true && pref.verbose.value === false)
  check('syncFromQuery never writes storage or the URL', writes.length === 0 && replaces.length === 0, JSON.stringify({ writes, replaces }))
}

// The echo of our own setVerbose (router.replace) must resolve to the current
// value: one toggle therefore causes exactly one refetch, not two.
{
  const { deps, writes, replaces } = recordingDeps({ query: {}, stored: null })
  const pref = prefs.createVerboseLogsPreference(deps)
  pref.setVerbose(true)
  check('the replace echo is not a change', pref.syncFromQuery('1') === false && pref.verbose.value === true)
  check('the echo adds no write and no second replace', writes.length === 1 && replaces.length === 1, JSON.stringify({ writes, replaces }))
}

// An unavailable storage still constructs (the browser adapter swallows the
// error and returns null); the factory itself does not write at construction.
{
  const { deps, writes } = recordingDeps({ query: {}, readStorage: () => null })
  const pref = prefs.createVerboseLogsPreference(deps)
  check('an unavailable storage constructs off and writes nothing', pref.verbose.value === false && writes.length === 0)
  check('resolveVerbosePreference(undefined, null) defaults off', lp.resolveVerbosePreference(undefined, null) === false)
}

// The factory does not catch storage errors: the Nuxt adapter is the single
// catch point (readStoredVerbose/persistVerbose), so the factory stays pure.
{
  let threw = false
  try {
    prefs.createVerboseLogsPreference({
      getQuery: () => ({}),
      replace: () => undefined,
      readStorage: () => {
        throw new Error('storage denied')
      },
      writeStorage: () => undefined,
    })
  } catch {
    threw = true
  }
  check('a throwing storage read propagates to the adapter', threw)
}

rmSync(harnessDir, { recursive: true, force: true })

if (failures > 0) {
  console.error(`\n${failures} harness assertion(s) failed`)
  process.exit(1)
}
console.log('\nall log-preference assertions passed')
