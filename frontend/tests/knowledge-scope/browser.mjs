import { chromium, expect } from '@playwright/test'
import { spawn } from 'node:child_process'
import { existsSync } from 'node:fs'

const vite = spawn(process.execPath, ['tests/knowledge-scope/server.mjs'], { env: process.env, stdio: 'pipe' })
let browser
const logs = []
vite.stderr.on('data', (chunk) => logs.push(chunk.toString()))
vite.stdout.on('data', (chunk) => logs.push(chunk.toString()))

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
    args: ['--no-sandbox', '--disable-dev-shm-usage'],
  })
}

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

  browser = await launchBrowser()
  const page = await browser.newPage({ viewport: { width: 1280, height: 800 } })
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

  const trigger = page.locator('button.scope-selector-trigger')
  await expect(trigger).toBeVisible()
  await expect(page.getByTestId('scope-state')).toHaveText('{"mode":"all_accessible_workspaces"}')

  // Open popover and verify catalog KBs render for Workspace A & B.
  await trigger.click()
  const popover = page.locator('.scope-popover')
  await expect(popover).toBeVisible()
  await expect(popover).toContainText('Docs A1')
  await expect(popover).toContainText('Wiki B1')

  // Switch to selected mode (pre-selects current workspace A), then uncheck A to verify empty-selected fail-closed error.
  await popover.getByRole('radio', { name: /指定工作空间/ }).click()
  await expect(page.getByTestId('scope-state')).toHaveText('{"mode":"selected","tenant_ids":[1]}')
  await popover.locator('label.scope-check-item', { hasText: 'Workspace A' }).click()
  await expect(trigger).toHaveClass(/is-error/)
  await expect(popover.locator('[role="alert"]').first()).toContainText('请至少选择一个工作空间后再发送')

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

  // Catalog failure triggers visible error alert + retry; fixing backend and retrying recovers.
  await page.getByTestId('trigger-catalog-error').click()
  await expect(trigger).toHaveClass(/is-error/)
  await trigger.click()
  await expect(popover.locator('.scope-popover__retry')).toBeVisible()
  await page.evaluate(() => { (window).__fixtureCatalogMode = 'ok' })
  await popover.locator('.scope-popover__retry').click()
  await expect(popover).toContainText('Workspace B')

  // Shared agent locks the scope trigger.
  await page.getByTestId('toggle-shared').click()
  await expect(page.locator('.scope-selector-trigger.is-locked')).toBeVisible()

  expect(pageErrors, `Unexpected page errors: ${pageErrors.join('; ')}`).toEqual([])
  console.log('KNOWLEDGE_SCOPE_BROWSER_UI_PASS')
} finally {
  await browser?.close()
  vite.kill()
}
