import { chromium, expect } from '@playwright/test'
import { spawn, spawnSync } from 'node:child_process'
import { existsSync, mkdirSync, writeFileSync } from 'node:fs'
import path from 'node:path'

const output = path.resolve('../docs/qa/cross-workspace/source-cache-browser')
mkdirSync(output, { recursive: true })
const server = spawn(process.execPath, ['tests/knowledge-scope/server.mjs'], { stdio: 'pipe', detached: process.platform !== 'win32' })
const logs = []
server.stdout.on('data', data => logs.push(data.toString()))
server.stderr.on('data', data => logs.push(data.toString()))
let browser
const result = { status: 'FAIL', evidence_kind: 'real browser DOM with mocked source authorization API',
  live_backend_acceptance: false, source_commit: process.env.KNOWLEDGE_SCOPE_SOURCE_COMMIT || null, requests: [], scenarios: [] }
try {
  await new Promise((resolve, reject) => {
    const timeout = setTimeout(() => reject(new Error('fixture startup timeout')), 30000)
    server.stdout.on('data', data => { if (data.toString().includes('KNOWLEDGE_SCOPE_BROWSER_READY')) { clearTimeout(timeout); resolve() } })
    server.once('exit', code => { clearTimeout(timeout); reject(new Error(`fixture exited ${code}`)) })
  })
  const edge = 'C:/Program Files (x86)/Microsoft/Edge/Application/msedge.exe'
  browser = await chromium.launch({ ...(existsSync(edge) ? { executablePath: edge } : {}), headless: true,
    args: ['--no-sandbox', '--disable-dev-shm-usage', '--disable-gpu'] })
  const page = await browser.newPage()
  const errors = []
  page.on('pageerror', error => errors.push(String(error)))
  let allowB = true
  let holdA = false
  let releaseA
  await page.route('**/api/v1/sessions/*/messages/*/sources?*', async route => {
    const request = route.request()
    const account = request.headers().authorization || ''
    result.requests.push({ path: new URL(request.url()).pathname, account: account.endsWith('account-a') ? 'a' : 'b' })
    if (holdA && account.endsWith('account-a')) await new Promise(resolve => { releaseA = resolve })
    if (!allowB && account.endsWith('account-b')) {
      await route.fulfill({ status: 403, contentType: 'application/json', body: '{"error":"forbidden"}' })
      return
    }
    await route.fulfill({ status: 200, contentType: 'application/vnd.openxmlformats-officedocument.presentationml.presentation',
      headers: { 'Content-Disposition': 'attachment; filename="source.pptx"' },
      body: account.endsWith('account-a') ? 'source-a' : 'source-b' }).catch(() => {})
  })
  await page.goto('http://127.0.0.1:18965/tests/knowledge-source-cache/index.html')
  await expect(page.locator('html')).toHaveAttribute('data-ready', 'true')
  await page.locator('#load').click()
  await expect(page.locator('a.protected-resource-card')).toBeVisible()
  await expect(page.locator('a.protected-resource-card')).not.toHaveAttribute('href', /^blob:/)
  await page.locator('a.protected-resource-card').click()
  await expect(page.locator('#state')).toContainText('source-a')
  expect(result.requests).toHaveLength(2)
  result.scenarios.push('scoped card click reauthorizes exact message source')
  await page.locator('#switch').click()
  await page.locator('a.protected-resource-card').click()
  expect(result.requests).toHaveLength(2)
  await page.locator('#load').click()
  await expect(page.locator('a.protected-resource-card')).toBeVisible()
  await page.locator('a.protected-resource-card').click()
  await expect(page.locator('#state')).toContainText('source-b')
  expect(result.requests.at(-1).path).toContain('/session-b/messages/answer-b/sources')
  result.scenarios.push('account and message switch cannot preview previous card bytes')
  allowB = false
  const before = await page.locator('#state').textContent()
  await page.locator('a.protected-resource-card').click()
  await expect.poll(() => result.requests.length).toBe(5)
  await expect(page.locator('#state')).toHaveText(before)
  result.scenarios.push('revoked source click cannot dispatch cached preview')
  await page.screenshot({ path: path.join(output, 'revoked-source-card.png') })
  await page.locator('#switch').click()
  holdA = true
  await page.locator('#load').click()
  await expect.poll(() => Boolean(releaseA)).toBe(true)
  await page.locator('#logout').click()
  releaseA()
  await expect(page.locator('#state')).toContainText('logged-out')
  await expect(page.locator('a.protected-resource-card')).toHaveCount(0)
  result.scenarios.push('logout discards in-flight source response')
  await page.screenshot({ path: path.join(output, 'logout-pending-source.png') })
  expect(errors).toEqual([])
  result.status = 'PASS'
  console.log('KNOWLEDGE_SOURCE_CACHE_BROWSER_PASS')
} catch (error) {
  result.error = String(error)
  process.exitCode = 1
} finally {
  if (browser) await browser.close()
  if (server.pid && server.exitCode === null) {
    if (process.platform === 'win32') spawnSync('taskkill', ['/pid', String(server.pid), '/T', '/F'], { stdio: 'ignore' })
    else { try { process.kill(-server.pid, 'SIGTERM') } catch { server.kill('SIGTERM') } }
  }
  writeFileSync(path.join(output, 'result.json'), JSON.stringify(result, null, 2) + '\n')
  writeFileSync(path.join(output, 'fixture.txt'), logs.join(''))
}
