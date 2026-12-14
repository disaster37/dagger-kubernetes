// log-preferences.mjs — Node stdlib harness for the verbose-logs preference.
//
// It transpiles and imports the ACTUAL ui/app/utils/logVerbosePreference.ts
// (never a copy) and pins the resolution contract: URL query > storage > off,
// with invalid/absent values falling through to the lower-precedence source.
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

const src = readFileSync(join(uiDir, 'app', 'utils', 'logVerbosePreference.ts'), 'utf8')
const js = ts.transpileModule(src, {
  compilerOptions: { module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2022 },
}).outputText
writeFileSync(join(harnessDir, 'logVerbosePreference.mjs'), js)

const lp = await import(pathToFileURL(join(harnessDir, 'logVerbosePreference.mjs')).href)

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

rmSync(harnessDir, { recursive: true, force: true })

if (failures > 0) {
  console.error(`\n${failures} harness assertion(s) failed`)
  process.exit(1)
}
console.log('\nall log-preference assertions passed')
