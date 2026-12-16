// Print validated runtime paths for the frontend CI job's GITHUB_ENV file.
// Browser installation remains an explicit workflow step; this never skips it.
import assert from 'node:assert/strict'
import { mkdirSync, statSync } from 'node:fs'
import { dirname, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import { chromium } from 'playwright'

const executable = process.env.BROWSERSKILL_TEST_CHROMIUM || chromium.executablePath()
const playwright = fileURLToPath(import.meta.resolve('playwright'))
assert.ok(statSync(executable).isFile(), 'Install Playwright Chromium before configuring browser tests')
assert.ok(statSync(playwright).isFile(), 'Playwright module is unavailable')
const screenshot = resolve('test-results/browser-preview/handoff.png')
mkdirSync(dirname(screenshot), { recursive: true })
for (const [key, value] of Object.entries({
  BROWSERSKILL_TEST_CHROMIUM: executable,
  BROWSERSKILL_TEST_PLAYWRIGHT: playwright,
  BROWSERSKILL_TEST_PREVIEW_FILE: screenshot,
  BROWSERSKILL_TEST_REQUIRED: '1',
})) {
  assert.ok(!/[\r\n]/.test(value), 'Browser runtime paths must occupy one environment-file line')
  console.log(`${key}=${value}`)
}
