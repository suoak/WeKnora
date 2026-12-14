import assert from 'node:assert/strict'
import { spawn } from 'node:child_process'
import { mkdir } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { resolve, join } from 'node:path'
import { chromium } from '@playwright/test'

const root = resolve(import.meta.dirname, '../..')
const evidence = process.env.INGESTION_BROWSER_EVIDENCE || join(tmpdir(), 'knowledge-ingestion-browser')
await mkdir(evidence, { recursive: true })
const port = process.env.INGESTION_BROWSER_PORT || '5179'
const server = spawn(process.execPath, [join(root, 'node_modules/vite/bin/vite.js'), '--host', '127.0.0.1', '--port', port, '--strictPort'], { cwd: root, stdio: 'inherit' })
let browser
try {
  const url = `http://127.0.0.1:${port}/tests/knowledge-ingestion/index.html`
  let ready = false
  for (let i = 0; i < 120; i++) {
    if (server.exitCode !== null) throw new Error('Vite exited')
    try { if ((await fetch(url)).ok) { ready = true; break } } catch {}
    await new Promise(r => setTimeout(r, 500))
  }
  assert.ok(ready, 'fixture server did not become ready')
  browser = await chromium.launch({ headless: true })
  const page = await browser.newPage({ viewport: { width: 1440, height: 1000 }, timezoneId: 'Asia/Shanghai' })
  const errors = []
  page.on('pageerror', error => errors.push(String(error)))
  let measurements = 0
  for (const lang of ['zh-CN', 'en-US', 'ja-JP', 'ko-KR', 'ru-RU']) {
    await page.goto(url + '?lang=' + lang)
    await page.locator('.ingestion-info').first().waitFor()
    let listText
    for (const view of ['list', 'card']) {
      await page.locator('#' + view).click()
      await page.locator(`#view[data-view="${view}"]`).waitFor()
      const info = page.locator('.ingestion-info')
      assert.equal(await info.count(), 16)
      const text = await info.allTextContents()
      for (const [index, name] of [[0, '负责人乙'], [1, '触发人甲'], [2, '上传人丙'], [3, '授权人丁'], [5, '历史授权人己'], [6, 'Historical owner'], [7, 'Registered owner'], [9, 'Verified person'], [10, 'Recorded QA account'], [11, 'chenmin3'], [12, 'zhangsan'], [13, 'Confluence user']]) {
        assert.ok(text[index].includes(name), `${lang}/${view}/${index}: ${name}`)
      }
      assert.equal(text[4], '', 'API credentials must not impersonate employees')
      assert.equal(text[8], '', 'missing evidence must not invent a person')
      assert.equal(text[15], '', 'client metadata must not supply a person or sync mode')
      assert.ok(!text[1].includes('原提交人戊'))
      assert.ok(!text[9].includes('Historical owner'))
      assert.equal(await info.locator('.sync-badge').count(), 6)
      for (const index of [0, 1, 11, 12, 13, 14]) assert.equal(await info.nth(index).locator('.sync-badge').count(), 1)
      assert.equal(await info.locator('button').count(), 0)
      const visible = await page.locator('#view').innerText()
      for (const removed of ['历史归属：', '历史补充', '入库溯源', 'sync_log_id', 'task_id', 'synthetic-history-batch', '研发飞书云盘', 'Spoofed person']) assert.ok(!visible.includes(removed), removed)
      if (lang === 'zh-CN') {
        assert.match(text[0], /负责人：负责人乙.*自动同步/)
        assert.match(text[1], /提交人：触发人甲.*手动同步/)
        assert.match(text[3], /授权人：授权人丁/)
        assert.match(text[6], /负责人：Historical owner/)
        assert.match(text[9], /提交人：Verified person/)
        const metadata = await page.locator(view === 'list' ? '.row-file-meta' : '.card-time').allTextContents()
        assert.ok(metadata[0].startsWith('飞书云盘'))
        assert.ok(metadata[11].startsWith('GitLab'))
        assert.ok(metadata[12].startsWith('飞书'))
        assert.ok(metadata[13].startsWith('Confluence'))
        assert.ok(metadata[2].startsWith('上传'))
      }
      if (view === 'list') listText = text
      else assert.deepEqual(text, listText, 'identical roles and tags in list and card')
      for (const width of [1200, 750, 560, 390]) {
        await page.locator('main').evaluate((e, w) => { e.style.width = `${w}px`; e.style.maxWidth = 'none'; e.style.boxSizing = 'border-box' }, width)
        const faults = await page.locator('.ingestion-info').evaluateAll(nodes => nodes.flatMap((node, index) => {
          const badge = node.querySelector('.sync-badge')
          const r = node.getBoundingClientRect()
          const container = node.closest('.row-file-meta, .card-submitter').getBoundingClientRect()
          const b = badge?.getBoundingClientRect()
          const person = node.querySelector('.ingestion-person')?.getBoundingClientRect()
          return b && (b.right > r.right + 1 || b.left < r.left - 1 || b.right > container.right + 1 || b.left < container.left - 1 || (person && Math.abs(b.y - person.y) > 5)) ? [{ index, r: r.toJSON(), b: b.toJSON() }] : []
        }))
        assert.deepEqual(faults, [], `${lang}/${view}/${width}: badges must fit on the person's line`)
        measurements++
      }
      await page.locator('main').evaluate(e => { e.style.width = '1200px' })
      await page.screenshot({ path: join(evidence, `${lang}-${view}.png`), fullPage: true })
    }
  }
  assert.deepEqual(errors, [])
  console.log(JSON.stringify({ passed: true, views: ['list', 'card'], scenarios: 16, languages: 5, layoutChecks: measurements, evidence }))
} finally {
  await browser?.close()
  server.kill()
}
