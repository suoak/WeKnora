import { createServer } from 'vite'
import vue from '@vitejs/plugin-vue'
import path from 'node:path'
import { realpathSync } from 'node:fs'

const fixtureRoot = path.resolve('tests/knowledge-scope')

const server = await createServer({
  configFile: false,
  plugins: [vue()],
  // Keep this small fixture usable on Windows alongside backend builds.
  // Parallel Less workers otherwise exceed the host's commit-memory budget.
  css: { preprocessorMaxWorkers: 0 },
  cacheDir: 'node_modules/.vite-knowledge-scope-fixture',
  optimizeDeps: {
    // Only prebundle the small set of bare dependencies this fixture needs.
    // The full tdesign-vue-next / tdesign-icons-vue-next barrels pull in the
    // whole component library and make cold startup depend on hundreds of
    // module crawls; the fixture aliases those two packages to lean entries.
    noDiscovery: true,
    include: ['vue', 'pinia', 'vue-i18n', 'axios', 'lodash-es', '@popperjs/core'],
  },
  resolve: {
    alias: [
      { find: '@', replacement: path.resolve('src') },
      { find: /^tdesign-vue-next$/, replacement: path.join(fixtureRoot, 'tdesign-lean.ts') },
      { find: /^tdesign-icons-vue-next$/, replacement: path.join(fixtureRoot, 'tdesign-icons-lean.ts') },
    ],
  },
  server: {
    host: '127.0.0.1',
    port: 18965,
    strictPort: true,
    fs: { allow: [process.cwd(), realpathSync(path.resolve('node_modules'))] },
  },
})

for (const signal of ['SIGINT', 'SIGTERM']) {
  process.on(signal, () => {
    server.close().finally(() => process.exit(0))
  })
}

await server.listen()
console.log('KNOWLEDGE_SCOPE_BROWSER_READY')
