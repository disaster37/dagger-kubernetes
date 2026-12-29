// workflow-dispatch-modal.mjs — headless-browser regression harness for the
// /workflows "Dispatch workflow" dialog.
//
// The bug: <UModal v-model:open="showDispatch"><UCard>…</UCard></UModal> put the
// form in UModal's DEFAULT slot, which Nuxt UI v4 uses for Reka's DialogTrigger
// (the element that opens the dialog). The dialog therefore opened EMPTY — only
// the built-in Close button — while the form rendered under the aria-hidden
// <main>. Content must live in #body / #footer.
//
// What this harness proves, against the REAL generated SPA (ui/.output/public)
// with every /api/v1 call intercepted by the test (never a real backend, never
// a real workflow):
//   1. clicking "Dispatch workflow" opens a dialog that itself contains the
//      Project select, the Workflow select, the ref input pre-filled with
//      refs/heads/main, and the Run/Cancel buttons;
//   2. Run is inert (disabled) until the form is valid, and no dispatch request
//      is issued before that;
//   3. Cancel dismisses the dialog without any dispatch request, and Escape
//      (Close) does the same;
//   4. filling the form and pressing Run issues exactly one POST
//      /api/v1/orgs/<org>/workflows/dispatch with the expected body.
//
// Run with:
//   npm run build && node --experimental-vm-modules tests/workflow-dispatch-modal.mjs
//
// The harness SKIPS (exit 0 with an explicit reason) when Playwright, a
// Chromium build or the generated SPA bundle is unavailable — matching the
// repo convention for optional local tooling.

import { execFileSync } from 'node:child_process'
import { createReadStream, existsSync, statSync } from 'node:fs'
import { createRequire } from 'node:module'
import { createServer } from 'node:http'
import { dirname, extname, join, normalize } from 'node:path'
import { fileURLToPath } from 'node:url'

const here = dirname(fileURLToPath(import.meta.url))
const uiDir = join(here, '..')
const publicDir = join(uiDir, '.output', 'public')

let failures = 0
function check(name, cond, detail = '') {
  if (cond) {
    console.log(`ok   - ${name}`)
  } else {
    failures++
    console.log(`FAIL - ${name}${detail ? `: ${detail}` : ''}`)
  }
}

function skip(reason) {
  console.log(`SKIP - ${reason}`)
  process.exit(0)
}

if (!existsSync(join(publicDir, 'index.html'))) {
  skip(`no generated SPA bundle at ${publicDir} — run "npm run build" first`)
}

// --- locate Playwright (project dep, else the global install) --------------
//
// Both the `playwright` and the `@playwright/test` packages expose `chromium`;
// neither is a project dependency, so the global install is accepted too.

function tryRequire(req, id) {
  try {
    return req(id)
  } catch {
    return null
  }
}

function loadPlaywright() {
  const local = createRequire(join(uiDir, 'noop.js'))
  let pw = tryRequire(local, 'playwright') ?? tryRequire(local, '@playwright/test')
  if (pw) return pw
  try {
    const root = execFileSync('npm', ['root', '-g'], { encoding: 'utf8' }).trim()
    const global = createRequire(join(root, 'noop.js'))
    pw = tryRequire(global, 'playwright') ?? tryRequire(global, '@playwright/test')
    if (pw) return pw
  } catch {
    // npm unavailable: report the skip below
  }
  return null
}

const playwright = loadPlaywright()
if (!playwright) skip('playwright is not installed (project or global)')

// --- static server for the generated SPA ----------------------------------

const MIME = {
  '.html': 'text/html; charset=utf-8',
  '.js': 'text/javascript; charset=utf-8',
  '.mjs': 'text/javascript; charset=utf-8',
  '.css': 'text/css; charset=utf-8',
  '.json': 'application/json; charset=utf-8',
  '.svg': 'image/svg+xml',
  '.png': 'image/png',
  '.ico': 'image/x-icon',
  '.woff2': 'font/woff2',
  '.txt': 'text/plain; charset=utf-8',
}

const server = createServer((req, res) => {
  const url = new URL(req.url ?? '/', 'http://127.0.0.1')
  let path = normalize(decodeURIComponent(url.pathname)).replace(/^(\.\.[/\\])+/, '')
  let file = join(publicDir, path)
  if (!existsSync(file) || statSync(file).isDirectory()) {
    const indexed = join(file, 'index.html')
    file = existsSync(indexed) ? indexed : join(publicDir, 'index.html')
  }
  res.writeHead(200, { 'content-type': MIME[extname(file)] ?? 'application/octet-stream' })
  createReadStream(file).pipe(res)
})

await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve))
const base = `http://127.0.0.1:${server.address().port}`

// --- fixtures --------------------------------------------------------------

const ADMIN = {
  id: 'u-admin',
  username: 'admin',
  role: 'admin',
  orgs: [{ id: 'default', name: 'default' }],
}

const WORKFLOW_DEF = {
  project_id: 'proj-a',
  workflow: {
    name: 'release.yml',
    inputs: { channel: { type: 'string', required: true } },
  },
}

const dispatchCalls = []
const otherApiCalls = []

const browser = await playwright.chromium.launch({ args: ['--no-sandbox'] })
try {
  const page = await browser.newPage()

  await page.route('**/api/v1/**', async (route) => {
    const req = route.request()
    const url = new URL(req.url())
    const path = url.pathname
    const method = req.method()

    if (method === 'POST' && path.endsWith('/workflows/dispatch')) {
      dispatchCalls.push({ path, body: JSON.parse(req.postData() ?? '{}') })
      return route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ id: 'run-1', workflow: 'release.yml', number: 1, sha: 'deadbeef', ref: 'refs/heads/main', status: 'queued', jobs: {} }),
      })
    }
    if (path === '/api/v1/auth/me') {
      return route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(ADMIN) })
    }
    if (path === '/api/v1/orgs') {
      return route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify([{ id: 'default', name: 'default' }]) })
    }
    if (path === '/api/v1/orgs/default/workflows') {
      return route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify([WORKFLOW_DEF]) })
    }
    if (path === '/api/v1/orgs/default/workflows/runs') {
      return route.fulfill({ status: 200, contentType: 'application/json', body: '[]' })
    }
    otherApiCalls.push(`${method} ${path}`)
    return route.fulfill({ status: 200, contentType: 'application/json', body: '[]' })
  })

  await page.goto(`${base}/workflows`, { waitUntil: 'domcontentloaded' })

  const dispatchButton = page.getByRole('button', { name: 'Dispatch workflow' })
  await dispatchButton.waitFor({ state: 'visible', timeout: 30_000 })

  const dialog = page.locator('[role="dialog"]')

  // --- 1. the dialog itself carries the whole form -------------------------
  await dispatchButton.click()
  await dialog.waitFor({ state: 'visible', timeout: 10_000 })
  check('dialog opens on Dispatch workflow', await dialog.isVisible())
  check('dialog is titled Dispatch workflow', (await dialog.getByText('Dispatch workflow').count()) > 0)

  // Fields live in Nuxt UI's data-slot="body" region, actions in "footer";
  // the trigger (default slot) renders nothing of the form.
  const body = dialog.locator('[data-slot="body"]')
  const footer = dialog.locator('[data-slot="footer"]')

  // USelect renders a Reka combobox button whose placeholder text carries the
  // field name (no aria-label), so match on the rendered placeholder text.
  const projectField = body.locator('[role="combobox"]').filter({ hasText: 'Project' })
  const workflowField = body.locator('[role="combobox"]').filter({ hasText: 'Workflow' })
  const refField = body.getByPlaceholder('refs/heads/main')
  check('dialog body contains the Project select', (await projectField.count()) === 1, String(await projectField.count()))
  check('dialog body contains the Workflow select', (await workflowField.count()) === 1, String(await workflowField.count()))
  check('dialog body contains the ref input', (await refField.count()) === 1, String(await refField.count()))
  check('ref input is pre-filled with refs/heads/main', (await refField.inputValue()) === 'refs/heads/main', await refField.inputValue())

  const runButton = footer.getByRole('button', { name: 'Run' })
  const cancelButton = footer.getByRole('button', { name: 'Cancel' })
  check('dialog footer contains the Run button', (await runButton.count()) === 1, String(await runButton.count()))
  check('dialog footer contains the Cancel button', (await cancelButton.count()) === 1, String(await cancelButton.count()))

  // The form must not be left behind in the page behind the dialog: the
  // pre-fix bug rendered the whole card under the aria-hidden <main> trigger.
  const mainCombos = page.locator('main [role="combobox"]')
  const mainProject = (await mainCombos.filter({ hasText: 'Project' }).count())
  const mainWorkflow = (await mainCombos.filter({ hasText: 'Workflow' }).count())
  check('the Project/Workflow pickers are not left behind in <main>', mainProject === 0 && mainWorkflow === 0, `project=${mainProject} workflow=${mainWorkflow}`)
  check('the dialog owns exactly one form region', (await dialog.locator('[data-slot="body"]').count()) === 1)

  // --- 2. Run is inert until the form is valid -----------------------------
  check('Run is disabled before a project/workflow is chosen', await runButton.isDisabled())
  check('the dialog explains why Run is disabled', (await body.getByText('Select a project.').count()) === 1)
  await runButton.click({ force: true }).catch(() => {})
  await page.waitForTimeout(200)
  check('clicking the inert Run issues no dispatch request', dispatchCalls.length === 0, JSON.stringify(dispatchCalls))

  // --- 3. Cancel dismisses without dispatching ----------------------------
  await cancelButton.click()
  await dialog.waitFor({ state: 'hidden', timeout: 10_000 })
  check('Cancel dismisses the dialog', !(await dialog.isVisible()))
  await page.waitForTimeout(200)
  check('Cancel issues no dispatch request', dispatchCalls.length === 0, JSON.stringify(dispatchCalls))

  // Escape / Close must behave the same way.
  await dispatchButton.click()
  await dialog.waitFor({ state: 'visible', timeout: 10_000 })
  await page.keyboard.press('Escape')
  await dialog.waitFor({ state: 'hidden', timeout: 10_000 })
  check('Escape (Close) dismisses the dialog', !(await dialog.isVisible()))
  await page.waitForTimeout(200)
  check('Escape issues no dispatch request', dispatchCalls.length === 0, JSON.stringify(dispatchCalls))

  // --- 4. a valid form dispatches exactly once ----------------------------
  await dispatchButton.click()
  await dialog.waitFor({ state: 'visible', timeout: 10_000 })

  await projectField.click()
  await page.getByRole('option', { name: 'proj-a' }).click()
  await workflowField.click()
  await page.getByRole('option', { name: 'release.yml' }).click()

  // The fixture workflow declares a required `channel` input; Run stays inert
  // until it is filled.
  const channelField = body.locator('input:not([placeholder="refs/heads/main"])')
  await channelField.waitFor({ state: 'visible', timeout: 5_000 })
  check('Run stays disabled while a required input is missing', await runButton.isDisabled())
  check(
    'the dialog names the missing required input',
    (await body.getByText(/Fill in the required input\(s\): channel\./).count()) === 1,
    await body.innerText(),
  )
  await channelField.fill('stable')

  check('Run becomes enabled once the form is valid', await runButton.isEnabled())
  await runButton.click()
  await dialog.waitFor({ state: 'hidden', timeout: 10_000 })

  check('Run issues exactly one dispatch request', dispatchCalls.length === 1, JSON.stringify(dispatchCalls))
  const sent = dispatchCalls[0]?.body ?? {}
  check('dispatch targets the selected project', sent.project_id === 'proj-a', JSON.stringify(sent))
  check('dispatch targets the selected workflow', sent.workflow === 'release.yml', JSON.stringify(sent))
  check('dispatch keeps the default ref', sent.ref === 'refs/heads/main', JSON.stringify(sent))
  check('dispatch carries the declared input', sent.inputs?.channel === 'stable', JSON.stringify(sent))
  check('no other API call was needed for the flow', !otherApiCalls.some((c) => c.includes('dispatch')), otherApiCalls.join(', '))
} finally {
  await browser.close()
  await new Promise((resolve) => server.close(resolve))
}

if (failures > 0) {
  console.error(`\n${failures} harness assertion(s) failed`)
  process.exit(1)
}
console.log('\nall workflow-dispatch-modal assertions passed')
