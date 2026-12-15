import { createServer } from 'vite'
import vue from '@vitejs/plugin-vue'
import path from 'node:path'
import { realpathSync } from 'node:fs'

const server = await createServer({
  configFile: false,
  plugins: [vue()],
  optimizeDeps: { entries: ['tests/knowledge-scope/index.html'] },
  resolve: {
    alias: [
      { find: '@', replacement: path.resolve('src') },
    ],
  },
  server: {
    host: '127.0.0.1',
    port: 18965,
    strictPort: true,
    fs: { allow: [process.cwd(), realpathSync(path.resolve('node_modules'))] },
  },
})

await server.listen()
console.log('KNOWLEDGE_SCOPE_BROWSER_READY')
