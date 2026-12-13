import assert from 'node:assert/strict'
import { spawn } from 'node:child_process'
import { mkdir } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { resolve, join } from 'node:path'
import { chromium } from '@playwright/test'

const root = resolve(import.meta.dirname, '../..')
const evidence = process.env.INGESTION_BROWSER_EVIDENCE || join(tmpdir(), 'knowledge-ingestion-browser')
await mkdir(evidence, { recursive: true })
const server = spawn(process.execPath, [join(root, 'node_modules/vite/bin/vite.js'), '--host', '127.0.0.1', '--port', '5179', '--strictPort'], { cwd: root, stdio: 'inherit' })
let browser
try {
  const url = 'http://127.0.0.1:5179/tests/knowledge-ingestion/index.html'
  let ready = false
  for (let i = 0; i < 120; i++) {
    try { if ((await fetch(url)).ok) { ready = true; break } } catch {}
    if (server.exitCode !== null) throw new Error('Vite exited')
    await new Promise(r => setTimeout(r, 500))
  }
  assert.ok(ready, 'fixture server did not become ready')
  browser = await chromium.launch({ headless: true })
  const page = await browser.newPage({ viewport: { width: 1440, height: 1000 } })
  const errors = []
  page.on('pageerror', error => errors.push(String(error)))
  await page.goto(url)
  await page.locator('.ingestion-info').first().waitFor()
  let listText
  for (const view of ['list', 'card']) {
    await page.locator('#' + view).click()
    await page.locator(`#view[data-view="${view}"]`).waitFor()
    const info = page.locator('.ingestion-info')
    assert.equal(await info.count(), 11)
    const text = await info.allTextContents()
    assert.match(text[0], /执行主体: 系统调度器.*系统自动同步.*研发飞书云盘/s)
    assert.match(text[1], /实际触发人: 触发人甲.*手动触发同步/s)
    assert.ok(!text[1].includes('原提交人戊'), 'the original submitter is not the current sync initiator')
    assert.match(text[2], /提交人: 上传人丙/)
    assert.match(text[3], /OAuth 授权人: 授权人丁/)
    assert.match(text[4], /执行主体: API \/ MCP/)
    assert.match(text[5], /OAuth 授权人: 历史授权人己/s)
    assert.match(text[6], /历史归属: Historical owner.*历史补充/s)
    assert.match(text[7], /历史归属: Registered owner.*历史补充/s)
    assert.match(text[8], /历史记录/)
    assert.ok(!text[8].includes('提交人:'), 'a historical record label is not a person')
    assert.match(text[9], /提交人: Verified person/)
    assert.ok(!text[9].includes('历史归属:'), 'verified submitters keep priority')
    assert.match(text[10], /历史归属: Recorded QA account.*验收账号/s)
    assert.ok(!text[10].includes('提交人:'), 'acceptance accounts are not employee submitters')
    assert.ok(text.every(t => !t.includes('未知')))
    assert.ok(text.every(t => !/提交人: 系统同步/.test(t)))
    if (view === 'list') listText = text
    else assert.deepEqual(text, listText, 'list and card attribution must match')
    if (view === 'card') {
      const overlaps = await page.locator('.knowledge-card').evaluateAll(cards => cards.flatMap(card => {
        const summary = card.querySelector('.card-content-txt')?.getBoundingClientRect()
        const attribution = card.querySelector('.card-submitter')?.getBoundingClientRect()
        return summary && attribution && summary.bottom > attribution.top + 1 ? [summary.bottom - attribution.top] : []
      }))
      assert.deepEqual(overlaps, [], 'wrapping provenance must not overlap the document summary')
    }
    await info.nth(1).getByRole('button', { name: '入库溯源' }).click()
    const details = page.locator('.provenance-details:visible')
    await details.waitFor()
    for (const expected of ['负责人乙', '触发人甲', '原提交人戊', 'synthetic-run-001', 'synthetic-task-001']) {
      assert.ok((await details.innerText()).includes(expected), expected)
    }
    await page.screenshot({ path: join(evidence, view + '.png'), fullPage: true })
    await page.locator('h1').click()
    await details.waitFor({ state: 'hidden' })
    await info.nth(6).getByRole('button', { name: '入库溯源' }).click()
    await details.filter({ hasText: 'Historical owner' }).waitFor()
    for (const expected of ['Historical owner', '知识库创建审计', '不代表实际提交人', 'synthetic-history-batch', 'original-kb']) {
      assert.ok((await details.innerText()).includes(expected), expected)
    }
    assert.ok(!(await details.innerText()).includes('未知'))
    await page.locator('h1').click()
    await details.waitFor({ state: 'hidden' })
  }
  // Match the list's available width beside the navigation and folder panels.
  await page.locator('#list').click()
  await page.locator('#view[data-view="list"]').waitFor()
  await page.locator('#view').evaluate(e => { e.style.width = '750px' })
  const qaSource = page.locator('.ingestion-info').nth(10).getByRole('button', { name: '入库溯源' })
  await qaSource.scrollIntoViewIfNeeded()
  const receivesClick = await qaSource.evaluate(b => {
    const r = b.getBoundingClientRect()
    return b.contains(document.elementFromPoint(r.x + r.width / 2, r.y + r.height / 2))
  })
  assert.ok(receivesClick, 'narrow list provenance control must not be clipped into the document row')
  await qaSource.click()
  await page.locator('.provenance-details:visible').filter({ hasText: 'Recorded QA account' }).waitFor()
  assert.deepEqual(errors, [])
  console.log(JSON.stringify({ passed: true, views: ['list', 'card'], scenarios: 11, evidence }))
} finally {
  await browser?.close()
  server.kill()
}
