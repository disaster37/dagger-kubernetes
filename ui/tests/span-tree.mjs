// span-tree.mjs — Node stdlib harness for the pipeline span-tree helpers.
//
// It transpiles and imports the ACTUAL ui/app/utils/spanTree.ts (never a copy)
// and drives it with fixtures taken from issue #87. Run with:
//   node --experimental-vm-modules tests/span-tree.mjs
//
// Covered contracts: dagger.io/ui.encapsulate hides children (never promotes
// them), start-only spans contribute no synthetic duration, and a terminal
// trace's root row renders trace.duration_ms.

import { mkdirSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { fileURLToPath, pathToFileURL } from 'node:url'
import { dirname, join } from 'node:path'
import ts from 'typescript'

const here = dirname(fileURLToPath(import.meta.url))
const uiDir = join(here, '..')
const harnessDir = join(uiDir, 'node_modules', '.span-tree-harness')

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

const src = readFileSync(join(uiDir, 'app', 'utils', 'spanTree.ts'), 'utf8')
const js = ts.transpileModule(src, {
  compilerOptions: { module: ts.ModuleKind.ESNext, target: ts.ScriptTarget.ES2022 },
}).outputText
writeFileSync(join(harnessDir, 'spanTree.mjs'), js)

const st = await import(pathToFileURL(join(harnessDir, 'spanTree.mjs')).href)

// --- Fixtures -------------------------------------------------------------

// A span node with a start time (ISO), a duration in ms and optional children.
function node(id, name, startTime, durationMS, attrs = {}, children = []) {
  return {
    span_id: id,
    parent_span_id: '',
    trace_id: 'trace-1',
    name,
    status: durationMS > 0 ? 'success' : 'running',
    start_time: startTime,
    duration_ns: durationMS * 1e6,
    duration_ms: durationMS,
    attributes: attrs,
    children,
  }
}

const T0 = '2026-12-10T12:32:30.250Z'

// The issue-#87 v0.21.12 tree (times taken from the trace): the root span is
// START-ONLY (Tempo lost its finish record), `parsing command line arguments`
// is name-internal AND encapsulated, and the filesync span plus its whole
// subtree are start-only.
const filesync = node('filesync', 'filesync', '2026-12-10T12:35:19.739Z', 0, {}, [
  node('fs-deep', 'Host.directory', '2026-12-10T12:35:41.834Z', 0),
])
const parsing = node(
  'parsing',
  'parsing command line arguments',
  '2026-12-10T12:35:19.736Z',
  0,
  { 'dagger.io/ui.encapsulate': 'true' },
  [filesync],
)
const load = node('load', 'load workspace: .', T0, 140542)
const connect = node('connect', 'connect', '2026-12-10T12:32:30.251Z', 168943)
const root = node('root', 'dagger call ci', T0, 0, {}, [load, connect, parsing])

// --- spanEndMs ------------------------------------------------------------

check('spanEndMs(start-only span) = 0', st.spanEndMs(filesync) === 0, String(st.spanEndMs(filesync)))
{
  const start = Date.parse(T0)
  check(
    'spanEndMs(span with duration_ms) = start + duration',
    st.spanEndMs(load) === start + 140542,
    String(st.spanEndMs(load)),
  )
}

// --- subtreeDuration ------------------------------------------------------

// The visible window is the trace window Tempo can prove (168944 ms). Before
// the fix the start-only filesync subtree contributed a phantom end
// (12:35:41.834) and inflated this to ~191039 ms.
const rootDur = st.subtreeDuration(root)
check('subtreeDuration(root) ignores start-only spans', rootDur === 168944, String(rootDur))
check('subtreeDuration(filesync) = 0 (start-only subtree)', st.subtreeDuration(filesync) === 0, String(st.subtreeDuration(filesync)))
check('subtreeDuration(parsing) = 0 (encapsulated subtree skipped)', st.subtreeDuration(parsing) === 0, String(st.subtreeDuration(parsing)))
{
  // An encapsulated subtree holding a real (ended) descendant must not widen the
  // parent's window.
  const hidden = node('hidden', 'hidden-op', '2026-12-10T12:40:00.000Z', 60000)
  const encap = node('encap', 'moduleCall', '2026-12-10T12:32:30.250Z', 0, { 'dagger.io/ui.encapsulate': 'true' }, [hidden])
  const parent = node('p', 'parent', T0, 0, {}, [encap])
  const got = st.subtreeDuration(parent)
  check('subtreeDuration skips an encapsulate subtree with an ended descendant', got === 0, String(got))
}

// --- visibleChildren ------------------------------------------------------

check('visibleChildren([internal+encapsulate]) = []', st.visibleChildren([parsing]).length === 0)
{
  const moduleCall = node('mc', 'moduleCall', T0, 0, { 'dagger.io/ui.encapsulate': 'true' }, [filesync])
  const out = st.visibleChildren([moduleCall])
  check('visibleChildren([encapsulate]) keeps the node', out.length === 1 && out[0].span_id === 'mc')
  check('visibleChildren([encapsulate]) does not promote children', !out.some((c) => c.span_id === 'filesync'))
}
{
  const lint = node('lint', 'lint', T0, 10)
  const pass = node('pass', 'passthrough', T0, 0, { 'dagger.io/ui.passthrough': 'true' }, [lint])
  const out = st.visibleChildren([pass])
  check('visibleChildren still promotes passthrough children', out.length === 1 && out[0].span_id === 'lint')
}

// --- flattenVisible -------------------------------------------------------

{
  const childA = node('a', 'childA', T0, 0, {}, [node('a1', 'childA1', T0, 0)])
  const childB = node('b', 'childB', T0, 0)
  const moduleCall = node('mc', 'moduleCall', T0, 0, { 'dagger.io/ui.encapsulate': 'true' }, [childA, childB])
  const flat = st.flattenVisible(moduleCall, 0)
  check('flattenVisible(encapsulate) emits the node as a leaf', flat.spans.length === 1 && flat.spans[0].node.span_id === 'mc')
  check('flattenVisible(encapsulate) counts the subtree hidden', flat.hidden === 3, String(flat.hidden))
}
{
  const flat = st.flattenVisible(parsing, 0)
  check('flattenVisible(internal+encapsulate) emits nothing', flat.spans.length === 0)
  check('flattenVisible(internal+encapsulate) counts the subtree + self', flat.hidden === 3, String(flat.hidden))
}

// --- computeRowOwners -----------------------------------------------------

// everyDescendant returns every node below n (depth-first).
function everyDescendant(n, out = []) {
  for (const c of n.children ?? []) {
    out.push(c)
    everyDescendant(c, out)
  }
  return out
}

{
  // The live issue-#87 shape: one collapsed row wrapping a deep subtree that
  // itself nests another collapsed span, plus an engine-internal span that the
  // server never returns logs for.
  const leaf = node('leaf', 'Container.withExec go build', T0, 1200)
  const innerLeaf = node('inner-leaf', 'deeper-op', T0, 10)
  const innerChild = node('inner-child', 'deep-op', T0, 20, {}, [innerLeaf])
  const inner = node('inner', 'moduleCall', T0, 30, { 'dagger.io/ui.encapsulate': 'true' }, [innerChild])
  const httpChild = node('http-child', 'kept-op', T0, 5)
  const internal = node('http', 'POST /query', T0, 6, { 'dagger.io/ui.internal': 'true' }, [httpChild])
  const collapsed = node('load', 'load workspace: .', T0, 140542, { 'dagger.io/ui.encapsulate': 'true' }, [
    leaf,
    inner,
    internal,
  ])
  const otherRow = node('other', 'Container.from golang', T0, 900)
  const focus = node('focus', 'dagger call ci', T0, 0, {}, [collapsed, otherRow])

  const owners = st.computeRowOwners(focus)

  check('computeRowOwners maps the collapsed row itself', owners.get('load') === 'load', String(owners.get('load')))
  check('computeRowOwners maps other visible rows', owners.get('other') === 'other', String(owners.get('other')))

  // (a) every log line inside a collapsed subtree resolves to that row's owner.
  const collapsedDescendants = everyDescendant(collapsed)
    .map((n) => n.span_id)
    .filter((id) => id !== 'http' && id !== 'http-child')
  const misowner = collapsedDescendants.filter((id) => owners.get(id) !== 'load')
  check(
    'computeRowOwners gives every collapsed descendant the collapsed row owner',
    collapsedDescendants.length === 4 && misowner.length === 0,
    `${collapsedDescendants.length} descendants, wrong owners: ${misowner.join(',')}`,
  )
  check(
    'computeRowOwners rolls a nested collapsed span up to the outer row',
    owners.get('inner') === 'load' && owners.get('inner-leaf') === 'load',
    `${owners.get('inner')} ${owners.get('inner-leaf')}`,
  )

  // (b) no log line in a visible row's subtree is left without an owner, i.e.
  // no line renders the muted "unattributed" badge (issue #87's symptom).
  const visibleSpanIDs = everyDescendant(focus)
    .map((n) => n.span_id)
    .filter((id) => id !== 'http' && id !== 'http-child')
  const unowned = visibleSpanIDs.filter((id) => !owners.get(id))
  check(
    'computeRowOwners leaves no line unowned inside a visible row subtree',
    visibleSpanIDs.length === 6 && unowned.length === 0,
    `${visibleSpanIDs.length} spans, unowned: ${unowned.join(',')}`,
  )

  // An internal span gets no entry of its own (the server does not return its
  // logs); its non-internal descendant keeps rolling up to the surrounding row.
  check(
    'computeRowOwners omits an internal span but keeps its visible descendant',
    !owners.has('http') && owners.get('http-child') === 'load',
    `${owners.has('http')} ${owners.get('http-child')}`,
  )

  // End-to-end badge resolution, as LogPanel/StepTree compute it: every log line
  // on a collapsed descendant must show the collapsed row's label, never null.
  const names = new Map([[focus.span_id, focus.name]])
  for (const r of st.visibleChildren(focus.children)) names.set(r.span_id, r.name)
  const attribution = new Map(
    [...owners].map(([sid, owner]) => [sid, { label: names.get(owner) ?? owner, ownerSpanID: owner }]),
  )
  const badges = collapsedDescendants.map((sid) => attribution.get(sid) ?? null)
  check(
    'every log line inside a collapsed subtree shows the collapsed row badge',
    badges.length > 0 && badges.every((b) => b !== null && b.ownerSpanID === 'load' && b.label === 'load workspace: .'),
    badges.map((b) => (b ? `${b.ownerSpanID}/${b.label}` : 'null')).join(' '),
  )
}

// --- traceDurationMs ------------------------------------------------------

check(
  'traceDurationMs(terminal) = trace.duration_ms',
  st.traceDurationMs({ status: 'success', start_time: T0, duration_ms: 214056 }, Date.parse('2026-12-10T12:40:00Z')) === 214056,
)
check(
  'traceDurationMs(failed) = trace.duration_ms',
  st.traceDurationMs({ status: 'failed', start_time: T0, duration_ms: 123004 }, 0) === 123004,
)
{
  const start = Date.parse(T0)
  const now = start + 5000
  check(
    'traceDurationMs(running) ticks from start_time',
    st.traceDurationMs({ status: 'running', start_time: T0, duration_ms: 0 }, now) === 5000,
    String(st.traceDurationMs({ status: 'running', start_time: T0, duration_ms: 0 }, now)),
  )
}

// --- trace log window (ADR-068) ------------------------------------------

{
  const start = Date.parse(T0)
  const now = start + 5_000

  // The window start is a function of the TRACE, never of wall-clock time. A
  // terminal trace sends `start` only: `end` is left to the server
  // (service.TraceLogWindow), whose nanosecond trace start resolves the exact
  // tail the millisecond-precision UI would otherwise clip.
  const terminal = st.traceWindowNanos({ status: 'success', start_time: T0, duration_ms: 214056 }, now)
  check('traceWindowNanos(terminal) carries start, omits end', terminal.start === start * 1e6 && terminal.end === undefined, JSON.stringify(terminal))

  const failed = st.traceWindowNanos({ status: 'failed', start_time: T0, duration_ms: 123004 }, now)
  check('traceWindowNanos(failed) carries start, omits end', failed.start === start * 1e6 && failed.end === undefined, JSON.stringify(failed))

  // Terminal with no recorded duration: same shape, the server's observed-end
  // fallback applies instead of "now".
  const noDuration = st.traceWindowNanos({ status: 'success', start_time: T0, duration_ms: 0 }, now)
  check('traceWindowNanos(terminal, duration 0) omits end', noDuration.start === start * 1e6 && noDuration.end === undefined, JSON.stringify(noDuration))

  const running = st.traceWindowNanos({ status: 'running', start_time: T0, duration_ms: 0 }, now)
  check('traceWindowNanos(running) ends at now', running.start === start * 1e6 && running.end === now * 1e6, JSON.stringify(running))

  const noStart = st.traceWindowNanos({ status: 'success', start_time: '', duration_ms: 1000 }, now)
  check('traceWindowNanos(missing start_time) omits both', noStart.start === undefined && noStart.end === undefined, JSON.stringify(noStart))
}

{
  const start = Date.parse(T0)
  const params = st.buildLogSearchParams(
    { status: 'success', start_time: T0, duration_ms: 5000 },
    { spanID: 'span-1', q: 'boom', mode: 'contains', limit: 500, cursor: 42, verbose: true },
    start,
  )
  // A terminal trace carries start only; the server resolves the end.
  check('buildLogSearchParams carries the trace window', params.start === start * 1e6 && params.end === undefined, JSON.stringify(params))
  check(
    'buildLogSearchParams carries the search options',
    params.span_id === 'span-1' && params.q === 'boom' && params.mode === 'contains' && params.limit === 500 && params.cursor === 42 && params.verbose === true,
    JSON.stringify(params),
  )
  const bare = st.buildLogSearchParams({ status: 'running', start_time: T0, duration_ms: 0 }, { mode: 'regex', limit: 10 }, start + 1000)
  check('buildLogSearchParams leaves undefined options unset', bare.q === undefined && bare.cursor === undefined && bare.end === (start + 1000) * 1e6, JSON.stringify(bare))
}

{
  const cases = [
    ['504 server message', { response: { status: 504, data: { message: 'log query timed out; narrow the window with start/end and retry' } } }, 'log query timed out; narrow the window with start/end and retry'],
    ['502 server message', { response: { status: 502, data: { message: 'log storage unavailable; retry shortly' } } }, 'log storage unavailable; retry shortly'],
    ['400 server message', { response: { status: 400, data: { message: 'invalid regex' } } }, 'invalid regex'],
    ['ECONNABORTED', { code: 'ECONNABORTED', response: undefined }, 'Log search timed out; narrow the window with start/end and retry.'],
    ['ETIMEDOUT', { code: 'ETIMEDOUT' }, 'Log search timed out; narrow the window with start/end and retry.'],
    ['empty message falls back', { response: { status: 500, data: { message: '' } } }, 'Failed to search logs'],
    ['unknown error', new Error('boom'), 'Failed to search logs'],
    ['null', null, 'Failed to search logs'],
  ]
  for (const [name, err, want] of cases) {
    const got = st.logSearchErrorMessage(err)
    check(`logSearchErrorMessage(${name})`, got === want, got)
  }
}

// --- match-count badges / empty hints (partial scan) ----------------------

{
  const cases = [
    ['complete small count', [12, true], '12'],
    ['partial small count', [12, false], '12+'],
    ['complete large count', [1500, true], '1.5k'],
    ['partial large count', [1500, false], '1.5k+'],
    ['complete zero', [0, true], '0'],
    ['partial zero', [0, false], '0+'],
  ]
  for (const [name, args, want] of cases) {
    const got = st.formatMatchCount(...args)
    check(`formatMatchCount(${name})`, got === want, got)
  }
}

{
  const cases = [
    ['partial + more wins over the query', ['boom', true, false], 'No matches in the scanned portion — load more to continue'],
    ['partial + more without a query', ['', true, false], 'No matches in the scanned portion — load more to continue'],
    ['query, complete', ['boom', false, true], 'No matching logs'],
    ['query, complete with more pages', ['boom', true, true], 'No matching logs'],
    ['query, partial and exhausted', ['boom', false, false], 'No matching logs'],
    ['no query, partial and exhausted', ['', false, false], 'No logs found in the scanned portion'],
    ['no query, complete', ['', false, true], 'No logs for this level'],
  ]
  for (const [name, args, want] of cases) {
    const got = st.logSearchEmptyHint(...args)
    check(`logSearchEmptyHint(${name})`, got === want, got)
  }
}

// --- hasMeaningfulExec (Go/TS parity with internal/service HasMeaningfulExec) --

// The vectors mirror internal/service/telemetry_search_test.go
// TestLevelSpanIDsKeepsInternalUserSignal: the Go helper and this one must agree
// one-for-one, otherwise the log scope and the rendered tree drift apart.
{
  const span = (exec, status = 'success') => ({ span_id: 's', parent_span_id: '', trace_id: 't', name: 'exec', status, attributes: {}, children: [], exec })
  const cases = [
    ['no exec view-model', span(null), false],
    ['args', span({ command: 'go', args: ['go', 'build'] }), true],
    ['entrypoint only', span({ command: '', kind: 'entrypoint', entrypoint: ['/runtime'] }), true],
    ['mount only', span({ command: '', kind: 'other', mounts: [{ path: '/cache' }] }), false],
    ['env only', span({ command: 'exec', env: [{ name: 'FOO', value: 'bar', is_secret: false }] }), true],
    ['cwd only', span({ command: 'exec', cwd: '/src' }), true],
    ['user only', span({ command: 'exec', user: 'root' }), true],
    ['internal cwd only (withWorkdir config)', { span_id: 's', parent_span_id: '', trace_id: 't', name: 'Container.withWorkdir', status: 'success', attributes: { 'dagger.io/ui.internal': 'true' }, children: [], exec: { command: '', kind: 'config', cwd: '/scratch' } }, false],
    ['internal user only (withUser config)', { span_id: 's', parent_span_id: '', trace_id: 't', name: 'Container.withUser', status: 'success', attributes: { 'dagger.io/ui.internal': 'true' }, children: [], exec: { command: '', kind: 'config', user: 'root' } }, false],
    ['zero exit on a successful span', span({ command: 'exec', exit_code: 0 }), false],
    ['zero exit on a failed span', span({ command: 'exec', exit_code: 0 }, 'failed'), true],
    ['non-zero exit', span({ command: 'exec', exit_code: 1 }), true],
  ]
  for (const [name, node, want] of cases) {
    const got = st.hasMeaningfulExec(node)
    check(`hasMeaningfulExec(${name})`, got === want, String(got))
  }
}

// --- exec.run -> Container.withExec log pairing ---------------------------

{
  const withExec = {
    span_id: 'with', parent_span_id: '', trace_id: 't', name: 'Container.withExec', status: 'success',
    attributes: { 'dagger.io/dag.digest': 'xxh3:same' }, children: [],
    exec: { command: 'golangci-lint', args: ['golangci-lint', 'run'] },
  }
  const execRun = {
    span_id: 'run', parent_span_id: 'with', trace_id: 't', name: 'exec.run', status: 'failed',
    attributes: { 'dagger.io/dag.digest': 'xxh3:same', 'dagger.io/ui.passthrough': 'true' }, children: [],
    exec: { command: 'golangci-lint', args: ['golangci-lint', 'run'], exit_code: 1 },
  }
  const otherParent = { ...withExec, span_id: 'other', attributes: { 'dagger.io/dag.digest': 'xxh3:other' } }
  check('execLogPairParent matches digest', st.execLogPairParent(execRun, withExec)?.span_id === 'with')
  check('execLogPairParent rejects differing digest', st.execLogPairParent(execRun, otherParent) === null)
  check('execLogPairParent ignores non-exec.run focus', st.execLogPairParent(withExec, otherParent) === null)

  const owners = st.computeRowOwners(execRun, withExec)
  check('computeRowOwners maps paired parent span to exec.run focus', owners.get('with') === 'run', [...owners.entries()].join(','))
  check('computeRowOwners keeps focus owned by itself', owners.get('run') === 'run', String(owners.get('run')))
  const noPair = st.computeRowOwners(execRun, otherParent)
  check('computeRowOwners omits unpaired parent', !noPair.has('other'), [...noPair.keys()].join(','))
}

// --- logText rendering (binary payloads, ANSI, empty records) -------------

{
  const protoBody = 'ChV4eGgzOjJlYTcyOTA3NDQ2N2UxMGYSDQoJQ29udGFpbmVyGAEaDHdpdGhvdXRNb3VudCIVCgRwYXRoEg06Cy9nby9wa2cvbW9kShV4eGgzOmRkN2YzNDJjMDIyNjg2ZTY='
  const cases = [
    ['empty body is skipped', JSON.stringify({ body: '' }), null],
    [
      'real stderr keeps text and strips ANSI',
      JSON.stringify({ body: '\u001b[31merror:\u001b[0m unparam line', attributes: { 'stdio.stream': 1 } }),
      'error: unparam line',
    ],
    [
      'Stdout/Stderr prefix is stripped',
      JSON.stringify({ body: 'Stderr: tests/foo.go:1: boom' }),
      'tests/foo.go:1: boom',
    ],
    [
      'base64 protobuf bytes become binary placeholder',
      JSON.stringify({ body: protoBody, attributes: { 'dagger.io/content.type': 'application/vnd.dagger.call+proto' } }),
      '[binary log data]',
    ],
    [
      'JSON-quoted base64 protobuf becomes binary placeholder',
      JSON.stringify({ body: JSON.stringify(protoBody) }),
      '[binary log data]',
    ],
    [
      'base64 of printable text still decodes',
      JSON.stringify({ body: 'aGVsbG8gd29ybGQ=' }),
      'hello world',
    ],
    ['non-JSON raw line passes through', 'plain log line', 'plain log line'],
  ]
  for (const [name, line, want] of cases) {
    const got = st.logText(line)
    check(`logText(${name})`, got === want, JSON.stringify(got))
  }
}

// --- entrypoint display (withEntrypoint) ---------------------------------

// formatEntrypoint renders the declared entrypoint argv, quoting like formatArgv
// so a multi-word entrypoint stays readable. The values come straight from the
// dagql call (canary capture: ["/runtime"]).
{
  const cases = [
    ['single arg', ['/runtime'], '/runtime'],
    ['shell script', ['/bin/sh', '-c', 'echo hi'], "/bin/sh -c 'echo hi'"],
    ['empty', [], ''],
  ]
  for (const [name, entrypoint, want] of cases) {
    const got = st.formatEntrypoint(entrypoint)
    check(`formatEntrypoint(${name})`, got === want, got)
  }
}

// --- cache mounts (withMountedCache) -------------------------------------

// A withMountedCache span exposes the mount point (a dagql literal) but not the
// cache name (an object reference with no literal in beta.30), so the label must
// stay honest instead of rendering an empty name.
{
  const cases = [
    ['named cache', { name: 'go-mod', path: '/go/pkg/mod', sharing: 'shared' }, 'go-mod → /go/pkg/mod [shared]'],
    ['unnamed cache', { path: '/go/pkg/mod' }, '<unnamed cache> → /go/pkg/mod'],
    ['unnamed with sharing', { path: '/go/pkg/mod', sharing: 'locked' }, '<unnamed cache> → /go/pkg/mod [locked]'],
    ['empty name', { name: '', path: '/cache' }, '<unnamed cache> → /cache'],
  ]
  for (const [name, mount, want] of cases) {
    const got = st.cacheMountLabel(mount)
    check(`cacheMountLabel(${name})`, got === want, got)
  }
}

// --- hidden cache mounts (folded sub-spans) -------------------------------

// A mount-only span (Container.withMountedCache) has no meaningful exec, so it
// never renders as a row: its mount must still be reachable from the parent
// row's detail. These vectors mirror the live shape where a hidden mount-only
// span hangs below a visible `load SDK for helm: go` row.
{
  // mountSpan builds a span carrying cache mounts in its exec view-model.
  const mountSpan = (id, mounts, attrs = {}, children = []) => ({
    ...node(id, id, T0, 10, attrs, children),
    exec: { command: 'Container.withMountedCache', mounts },
  })

  // (a) an internal mount-only child is collected under its visible parent.
  {
    const hidden = mountSpan('hidden-cache', [{ path: '/go/pkg/mod', sharing: 'SHARED' }], { 'dagger.io/ui.internal': 'true' })
    const row = node('load', 'load SDK for helm: go', T0, 10, {}, [hidden])
    check('hasMeaningfulExec(mount-only) stays false (the span stays folded)', st.hasMeaningfulExec(hidden) === false)
    check('flattenVisibleChildren(row) renders no sub-span', st.flattenVisibleChildren(row).spans.length === 0)
    const got = st.collectHiddenCacheMounts(row)
    check(
      'collectHiddenCacheMounts(internal mount-only child) yields its label',
      got.labels.length === 1 && got.labels[0] === '<unnamed cache> → /go/pkg/mod [SHARED]',
      JSON.stringify(got),
    )
    check('collectHiddenCacheMounts counts the hidden labels', got.total === 1 && got.truncated === false, JSON.stringify(got))
  }

  // (b) a mount already visible on a rendered child is never duplicated.
  {
    const visibleChild = mountSpan('visible-cache', [{ path: '/root/.cache/go-build' }])
    const hiddenSame = mountSpan('hidden-same', [{ path: '/root/.cache/go-build' }], { 'dagger.io/ui.internal': 'true' })
    const row = node('row', 'Container.withExec', T0, 10, {}, [visibleChild, hiddenSame])
    const rendered = st.flattenVisibleChildren(row).spans.map((s) => s.node.span_id)
    check('flattenVisibleChildren(row) renders the mount-bearing child', rendered.length === 1 && rendered[0] === 'visible-cache', rendered.join(','))
    const got = st.collectHiddenCacheMounts(row)
    check('collectHiddenCacheMounts drops a label already visible on a rendered span', got.total === 0 && got.labels.length === 0, JSON.stringify(got))
  }

  // (c) identical labels on several hidden spans are deduplicated.
  {
    const row = node('row', 'load module', T0, 10, {}, [
      mountSpan('h1', [{ path: '/cache', sharing: 'SHARED' }], { 'dagger.io/ui.internal': 'true' }),
      mountSpan('h2', [{ path: '/cache', sharing: 'SHARED' }], { 'dagger.io/ui.passthrough': 'true' }),
      mountSpan('h3', [{ path: '/go/bin' }], { 'dagger.io/ui.internal': 'true' }),
    ])
    const got = st.collectHiddenCacheMounts(row)
    check('collectHiddenCacheMounts deduplicates identical labels', got.total === 2 && got.labels.length === 2, JSON.stringify(got))
    check(
      'collectHiddenCacheMounts keeps the first-seen order',
      got.labels[0] === '<unnamed cache> → /cache [SHARED]' && got.labels[1] === '<unnamed cache> → /go/bin',
      got.labels.join(' | '),
    )
  }

  // (d) the display is capped, the overflow is only counted.
  {
    const kids = []
    for (let i = 0; i < st.hiddenCacheMountLimit + 5; i++) {
      kids.push(mountSpan(`h${i}`, [{ path: `/cache/${i}` }], { 'dagger.io/ui.internal': 'true' }))
    }
    const row = node('row', 'huge', T0, 10, {}, kids)
    const got = st.collectHiddenCacheMounts(row)
    check('collectHiddenCacheMounts caps the rendered labels', got.labels.length === st.hiddenCacheMountLimit, String(got.labels.length))
    check('collectHiddenCacheMounts counts the overflow', got.total === st.hiddenCacheMountLimit + 5, String(got.total))
  }

  // (e) a tree without mounts yields nothing (no block is rendered).
  {
    const row = node('row', 'plain', T0, 10, {}, [node('c', 'child', T0, 5), node('i', 'POST /query', T0, 5, { 'dagger.io/ui.internal': 'true' })])
    const got = st.collectHiddenCacheMounts(row)
    check('collectHiddenCacheMounts(no mounts) is empty', got.total === 0 && got.labels.length === 0 && got.truncated === false, JSON.stringify(got))
  }

  // (f) an encapsulate span hides its subtree from the rows above it, so the
  // mounts of that subtree are only reachable through the visible row's detail.
  {
    const inner = mountSpan('inner', [{ path: '/cache' }])
    const encap = node('encap', 'Directory.dockerBuild', T0, 10, { 'dagger.io/ui.encapsulate': 'true' }, [inner])
    const row = node('row', 'moduleCall', T0, 10, {}, [encap])
    check('flattenVisibleChildren(row) keeps only the encapsulate span', st.flattenVisibleChildren(row).spans.length === 1)
    const fromRow = st.collectHiddenCacheMounts(row)
    check(
      'collectHiddenCacheMounts collects a collapsed child mount under the visible encapsulate row',
      fromRow.total === 1 && fromRow.labels[0] === '<unnamed cache> → /cache',
      JSON.stringify(fromRow),
    )
    // An encapsulate span used AS a row follows the same flattenVisibleChildren
    // rule the row detail uses (its children are listed as sub-spans there), so
    // their mounts stay "visible" and are never duplicated into the block.
    const ownEncap = st.collectHiddenCacheMounts(encap)
    check(
      'collectHiddenCacheMounts(encapsulate root) does not duplicate a sub-span mount',
      ownEncap.total === 0 && ownEncap.labels.length === 0 && st.flattenVisibleChildren(encap).spans.length === 1,
      JSON.stringify(ownEncap),
    )
  }

  // (g) the traversal is capped so a pathological tree cannot stall a render.
  {
    const kids = []
    for (let i = 0; i < st.hiddenCacheMountScanCap + 25; i++) {
      kids.push(node(`n${i}`, `op${i}`, T0, 1, { 'dagger.io/ui.internal': 'true' }))
    }
    const row = node('huge', 'huge', T0, 10, {}, kids)
    const got = st.collectHiddenCacheMounts(row)
    check('collectHiddenCacheMounts reports a capped walk', got.truncated === true, String(got.truncated))
    check('collectHiddenCacheMounts still returns a bounded label list', got.labels.length === 0 && got.total === 0, JSON.stringify(got))
  }

  // (h) the deep transport chain observed in a real eof-run artifact:
  //   ci export → passthrough `load workspace: .` → internal `POST /query` →
  //   row `load module: ./dagger` → internal `Query.moduleSource` → row
  //   `load SDK for helm: go` (no exec) → internal mount-only
  //   `Container.withMountedCache` holding /go/pkg/mod [SHARED].
  // The mount must surface in the load-SDK row's detail block without ever
  // adding a row, at every focus level of the chain, and without touching the
  // log-scope rules.
  {
    const mountOnly = mountSpan('m-cache', [{ path: '/go/pkg/mod', sharing: 'SHARED' }], { 'dagger.io/ui.internal': 'true' })
    const loadSDK = node('sdk', 'load SDK for helm: go', T0, 50, {}, [mountOnly])
    const querySrc = node('qsrc', 'Query.moduleSource', T0, 60, {}, [loadSDK])
    const loadModule = node('mod', 'load module: ./dagger', T0, 70, {}, [querySrc])
    const postQuery = node('pq', 'POST /query', T0, 80, {}, [loadModule])
    const loadWorkspace = node('lw', 'load workspace: .', T0, 90, { 'dagger.io/ui.passthrough': 'true' }, [postQuery])
    const ciExport = node('ci', 'ci export --path out', T0, 100, {}, [loadWorkspace])

    // Passthrough and internal promotion collapse the transport chain: the
    // root focus renders the module row, the module focus the SDK row.
    const rootRows = st.visibleChildren(ciExport.children).map((n) => n.name)
    check(
      'deep chain: root focus renders the load-module row through passthrough+internal promotion',
      rootRows.length === 1 && rootRows[0] === 'load module: ./dagger',
      rootRows.join(' | '),
    )
    const modRows = st.visibleChildren(loadModule.children).map((n) => n.name)
    check(
      'deep chain: module focus renders the load-SDK row through Query.-internal promotion',
      modRows.length === 1 && modRows[0] === 'load SDK for helm: go',
      modRows.join(' | '),
    )

    // The mount-only span never becomes a row and the SDK row (itself without
    // a meaningful exec) renders no sub-span: the mount is only reachable
    // through the hidden block.
    check('deep chain: hasMeaningfulExec stays false for the mount-only span', st.hasMeaningfulExec(mountOnly) === false)
    check('deep chain: the exec-less SDK row still renders no sub-span', st.flattenVisibleChildren(loadSDK).spans.length === 0)

    const got = st.collectHiddenCacheMounts(loadSDK)
    check(
      'deep chain: the SDK row detail exposes the hidden SHARED cache mount',
      got.total === 1 && got.truncated === false && got.labels[0] === '<unnamed cache> → /go/pkg/mod [SHARED]',
      JSON.stringify(got),
    )

    // The log scope is untouched: the internal mount span gets no owner entry of
    // its own and the SDK row keeps owning its subtree.
    const owners = st.computeRowOwners(loadModule)
    check('deep chain: computeRowOwners omits the internal mount span', !owners.has('m-cache'), [...owners.keys()].join(','))
    check('deep chain: computeRowOwners maps the SDK row to itself', owners.get('sdk') === 'sdk', String(owners.get('sdk')))
  }
}

rmSync(harnessDir, { recursive: true, force: true })

if (failures > 0) {
  console.error(`\n${failures} harness assertion(s) failed`)
  process.exit(1)
}
console.log('\nall span-tree assertions passed')
