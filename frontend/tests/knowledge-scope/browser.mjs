import { chromium, expect } from '@playwright/test'
import { spawn, spawnSync } from 'node:child_process'
import { existsSync, mkdirSync, writeFileSync } from 'node:fs'
import path from 'node:path'

const evidenceDirectory = path.resolve(
  process.env.KNOWLEDGE_SCOPE_UI_EVIDENCE_DIR || '../docs/qa/cross-workspace/ui-component',
)
mkdirSync(evidenceDirectory, { recursive: true })

const vite = spawn(process.execPath, ['tests/knowledge-scope/server.mjs'], {
  env: process.env,
  stdio: 'pipe',
  // Own process tree so cleanup can terminate only the fixture's Vite/esbuild
  // children, never the shell or Playwright browser process.
  detached: process.platform !== 'win32',
})
let browser
const logs = []
const pendingRequests = new Set()
vite.stderr.on('data', (chunk) => logs.push(chunk.toString()))
vite.stdout.on('data', (chunk) => logs.push(chunk.toString()))

function stopVite() {
  if (vite.exitCode !== null || vite.pid === undefined) return
  if (process.platform === 'win32') {
    // Kill only the tree rooted at the fixture-owned server PID (node + esbuild).
    spawnSync('taskkill', ['/pid', String(vite.pid), '/T', '/F'], { stdio: 'ignore' })
    return
  }
  try {
    process.kill(-vite.pid, 'SIGTERM')
  } catch {
    vite.kill('SIGTERM')
  }
}

async function launchBrowser() {
  const candidates = [
    process.env.CHROME_PATH,
    '/usr/bin/google-chrome',
    'C:/Program Files (x86)/Microsoft/Edge/Application/msedge.exe',
  ].filter(Boolean)
  const executablePath = candidates.find((p) => existsSync(p))
  return chromium.launch({
    ...(executablePath ? { executablePath } : {}),
    headless: true,
    // Headless Edge/Chromium on this Windows host stalls requestAnimationFrame
    // for ~13s at a time when GPU compositing is enabled, which makes
    // Playwright actionability checks time out. Software rendering is stable.
    args: ['--no-sandbox', '--disable-dev-shm-usage', '--disable-gpu'],
  })
}

const timings = {}
const runStarted = Date.now()
try {
  const deadline = Date.now() + 30000
  for (;;) {
    try {
      if ((await fetch('http://127.0.0.1:18965/tests/knowledge-scope/index.html')).ok) break
    } catch {}
    if (Date.now() > deadline || vite.exitCode !== null) {
      throw new Error(`Vite unavailable: ${logs.join('')}`)
    }
    await new Promise((resolve) => setTimeout(resolve, 200))
  }
  timings.server_ready_ms = Date.now() - runStarted

  browser = await launchBrowser()
  timings.browser_launch_ms = Date.now() - runStarted
  const page = await browser.newPage({ viewport: { width: 1280, height: 800 } })
  page.on('request', (request) => pendingRequests.add(request.url()))
  page.on('requestfinished', (request) => pendingRequests.delete(request.url()))
  page.on('requestfailed', (request) => pendingRequests.delete(request.url()))
  const pageErrors = []
  page.on('pageerror', (err) => pageErrors.push(err.message))

  let catalogFail = false
  await page.route('**/api/v1/sessions/knowledge-scope/catalog', async (route) => {
    const mode = await page.evaluate(() => (window).__fixtureCatalogMode || 'ok')
    if (catalogFail || mode === 'error') {
      await route.fulfill({ status: 503, contentType: 'application/json', body: JSON.stringify({ success: false, message: 'catalog down' }) })
      return
    }
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        success: true,
        data: {
          workspaces: [
            { tenant_id: 1, tenant_name: 'Workspace A', knowledge_bases: [{ id: 'kb-a1', name: 'Docs A1', type: 'document', tenant_id: 1 }] },
            { tenant_id: 2, tenant_name: 'Workspace B', knowledge_bases: [{ id: 'kb-b1', name: 'Wiki B1', type: 'document', tenant_id: 2 }] },
          ],
        },
      }),
    })
  })
  await page.route('**/api/v1/auth/me', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({
        success: true,
        data: {
          user: { id: 'user-1', username: 'alice', email: 'alice@example.com', tenant_id: 1 },
          tenant: { id: 1, name: 'Workspace A', status: 'active' },
          memberships: [
            { tenant_id: 1, tenant_name: 'Workspace A', role: 'admin' },
            { tenant_id: 2, tenant_name: 'Workspace B', role: 'viewer' },
          ],
        },
      }),
    })
  })

  await page.goto('http://127.0.0.1:18965/tests/knowledge-scope/index.html', { waitUntil: 'domcontentloaded' })
  timings.page_domcontentloaded_ms = Date.now() - runStarted

  const trigger = page.locator('button.scope-selector-trigger')
  await expect(trigger).toBeVisible()
  await expect(page.getByTestId('scope-state')).toHaveText('{"mode":"all_accessible_workspaces"}')

  // Open popover and verify catalog KBs render for Workspace A & B.
  await trigger.click()
  const popover = page.locator('.scope-popover')
  await expect(popover).toBeVisible()
  await expect(popover).toContainText('Docs A1')
  await expect(popover).toContainText('Wiki B1')
  await popover.screenshot({ animations: 'disabled', path: path.join(evidenceDirectory, 'all-authorized-popup.png') })

  // Switch to selected mode (pre-selects current workspace A), then uncheck A to verify empty-selected fail-closed error.
  await popover.getByRole('radio', { name: /指定工作空间/ }).click()
  await expect(page.getByTestId('scope-state')).toHaveText('{"mode":"selected","tenant_ids":[1]}')
  await popover.locator('label.scope-check-item', { hasText: 'Workspace A' }).click()
  await expect(trigger).toHaveClass(/is-error/)
  await expect(popover.locator('[role="alert"]').first()).toContainText('请至少选择一个工作空间后再发送')
  await popover.screenshot({ animations: 'disabled', path: path.join(evidenceDirectory, 'empty-selected-popup.png') })

  // Selecting Workspace B clears empty error and reflects scope state without writing localStorage.
  await popover.locator('label.scope-check-item', { hasText: 'Workspace B' }).click()
  await expect(page.getByTestId('scope-state')).toHaveText('{"mode":"selected","tenant_ids":[2]}')
  await expect(trigger).not.toHaveClass(/is-error/)
  const lsKeys = await page.evaluate(() => Object.keys(localStorage).filter((k) => k.includes('knowledgeScope') || (localStorage.getItem(k) || '').includes('knowledge_scope')))
  expect(lsKeys).toEqual([])

  // Stale non-member workspace ID triggers fail-closed error alert (clicking outside closes TDesign popup, so reopen to inspect).
  await page.getByTestId('inject-stale').click()
  await expect(trigger).toHaveClass(/is-error/)
  await trigger.click()
  await expect(popover).toBeVisible()
  await expect(popover.locator('[role="alert"]')).toContainText('失效或无权限')
  await popover.screenshot({ animations: 'disabled', path: path.join(evidenceDirectory, 'stale-member-popup.png') })

  // Reset to a valid scope before testing catalog failure + retry in isolation.
  await popover.getByRole('radio', { name: /全部可访问工作空间/ }).click()
  await expect(page.getByTestId('scope-state')).toHaveText('{"mode":"all_accessible_workspaces"}')
  await expect(trigger).not.toHaveClass(/is-error/)

  // Catalog failure triggers visible error alert + retry; fixing backend and retrying recovers.
  await page.getByTestId('trigger-catalog-error').click()
  await expect(trigger).toHaveClass(/is-error/)
  await trigger.click()
  await expect(popover).toBeVisible()
  await expect(popover.locator('.scope-popover__retry')).toBeVisible()
  await expect(popover.locator('[role="alert"]')).toContainText('无法校验')
  await popover.locator('.scope-popover__retry').scrollIntoViewIfNeeded()
  await popover.screenshot({ animations: 'disabled', path: path.join(evidenceDirectory, 'catalog-failure-popup.png') })
  await page.evaluate(() => { (window).__fixtureCatalogMode = 'ok' })
  await popover.locator('.scope-popover__retry').click()
  await expect(popover).toContainText('Workspace B')
  timings.scenarios_ms = Date.now() - runStarted

  // Verify a shared agent locks the scope trigger to its source workspace (B)
  // instead of exposing the editable chooser.
  await page.keyboard.press('Escape')
  await page.getByTestId('toggle-shared').click()
  const lockedTrigger = page.locator('.scope-selector-trigger.is-locked')
  await expect(lockedTrigger).toBeVisible()
  await lockedTrigger.click()
  await expect(popover).toBeVisible()
  await expect(popover).toContainText('共享智能体范围')
  await expect(popover).toContainText('所属空间')
  await expect(popover.locator('[role="alert"]')).toHaveCount(0)
  await popover.screenshot({ animations: 'disabled', path: path.join(evidenceDirectory, 'shared-agent-locked-popup.png') })
  timings.total_ms = Date.now() - runStarted

  expect(pageErrors, `Unexpected page errors: ${pageErrors.join('; ')}`).toEqual([])
  writeFileSync(path.join(evidenceDirectory, 'result.json'), JSON.stringify({
    status: 'PASS',
    checked_at_utc: new Date().toISOString(),
    evidence_kind: 'real browser component rendering with mocked auth/catalog APIs',
    live_backend_acceptance: false,
    source_commit: process.env.KNOWLEDGE_SCOPE_SOURCE_COMMIT || null,
    viewport: { width: 1280, height: 800 },
    timings_ms: timings,
    screenshots: [
      'all-authorized-popup.png',
      'empty-selected-popup.png',
      'stale-member-popup.png',
      'catalog-failure-popup.png',
      'shared-agent-locked-popup.png',
    ],
  }, null, 2) + '\n')
  console.log('KNOWLEDGE_SCOPE_BROWSER_UI_PASS')
} catch (error) {
  writeFileSync(path.join(evidenceDirectory, 'failure.json'), JSON.stringify({
    status: 'FAIL', checked_at_utc: new Date().toISOString(),
    message: String(error), pending_requests: [...pendingRequests], vite_logs: logs,
    live_backend_acceptance: false,
  }, null, 2) + '\n')
  throw error
} finally {
  await browser?.close()
  stopVite()
}
