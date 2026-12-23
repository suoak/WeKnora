import { defineConfig } from '@playwright/test'
export default defineConfig({
  testDir: '.', testMatch: '*.spec.ts', workers: 1, timeout: 120000,
  outputDir: '../../test-results/personal-kb-recovery', reporter: 'list',
  use: {
    baseURL: 'http://127.0.0.1:4237', viewport: { width: 1440, height: 1000 }, locale: 'zh-CN',
    headless: true, trace: 'retain-on-failure', screenshot: 'only-on-failure',
    launchOptions: process.platform === 'win32'
      ? { executablePath: 'C:/Program Files (x86)/Microsoft/Edge/Application/msedge.exe', args: ['--no-proxy-server'] }
      : {},
  },
  webServer: {
    command: 'npm run dev -- --host 127.0.0.1 --port 4237 --strictPort',
    url: 'http://127.0.0.1:4237/tests/personal-kb-recovery/index.html',
    reuseExistingServer: false, timeout: 180000,
  },
})
