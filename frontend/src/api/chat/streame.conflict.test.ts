import assert from 'node:assert/strict'
import { after, before, test } from 'node:test'
import { fileURLToPath } from 'node:url'
import { createServer, type ViteDevServer } from 'vite'
import { createSSRApp } from 'vue'
import { renderToString } from 'vue/server-renderer'

// Production useStream module loaded through Vite. Only environment/auth
// seams are stubbed; 409 bodies mirror the real Go handlers exactly.
let server: ViteDevServer
let useStream: typeof import('./streame').useStream

const original = {
  localStorage: Object.getOwnPropertyDescriptor(globalThis, 'localStorage'),
  document: Object.getOwnPropertyDescriptor(globalThis, 'document'),
  window: Object.getOwnPropertyDescriptor(globalThis, 'window'),
}

before(async () => {
  Object.defineProperty(globalThis, 'localStorage', {
    configurable: true,
    value: { getItem: (key: string) => (key === 'weknora_token' ? 'test-token' : null) },
  })
  Object.defineProperty(globalThis, 'document', {
    configurable: true,
    value: { hidden: false, addEventListener() {}, removeEventListener() {} },
  })
  Object.defineProperty(globalThis, 'window', {
    configurable: true,
    value: { clearTimeout, setTimeout, location: { pathname: '/', href: 'http://localhost/' } },
  })
  const mocks: Record<string, string> = {
    '@/utils/index': `export const generateRandomString = () => 'test-request';`,
    '@/i18n': `export default { global: { t: (key) => key === 'error.streamFailed' ? '流式连接失败' : key, locale: { value: 'zh-CN' } } };`,
    '@/utils/authRefresh': `
      export class StreamAuthError extends Error { constructor(status) { super('HTTP ' + status); this.name = 'StreamAuthError' } }
      export const isStreamAuthError = (e) => e && e.name === 'StreamAuthError';
      export const refreshAccessTokenShared = async () => '';
      export const runStreamWithAuthRetry = async ({ run, initialToken }) => run(initialToken);
    `,
  }
  server = await createServer({
    configFile: false,
    plugins: [{
      name: 'stream-conflict-test',
      enforce: 'pre',
      resolveId(id) { if (id.startsWith('\0mock:')) return id },
      load(id) { if (id.startsWith('\0mock:')) return mocks[id.slice('mock:'.length + 1)] },
    }],
    optimizeDeps: { noDiscovery: true, entries: [] },
    resolve: {
      alias: [
        ...Object.keys(mocks).map((find) => ({ find, replacement: '\0mock:' + find })),
        { find: '@', replacement: fileURLToPath(new URL('../../', import.meta.url)) },
      ],
    },
    server: { middlewareMode: true, hmr: false },
    appType: 'custom',
  })
  ;({ useStream } = await server.ssrLoadModule('/src/api/chat/streame.ts'))
})

after(async () => {
  await server?.close()
  for (const [name, value] of Object.entries(original)) {
    if (value) Object.defineProperty(globalThis, name, value)
    else Reflect.deleteProperty(globalThis, name)
  }
})

async function requestConflict(params: {
  method: 'GET' | 'POST'
  url: string
  status: number
  body: string
  contentType?: string
}) {
  const calls: string[] = []
  const fakeFetch = async (url: RequestInfo | URL) => {
    calls.push(String(url))
    return new Response(params.body, {
      status: params.status,
      headers: { 'content-type': params.contentType || 'application/json; charset=utf-8' },
    })
  }
  Object.defineProperty(globalThis, 'window', {
    configurable: true,
    value: { clearTimeout, setTimeout, fetch: fakeFetch, location: { pathname: '/', href: 'http://localhost/' } },
  })
  let stream!: ReturnType<typeof useStream>
  await renderToString(createSSRApp({ setup() { stream = useStream(); return () => null } }))
  try {
    await stream.startStream({
      session_id: 'session-1', query: 'question', method: params.method, url: params.url,
    })
    return {
      error: stream.error.value,
      conflict: stream.conflict.value,
      calls,
    }
  } finally {
    stream.stopStream()
  }
}

const ACTIVE_TURN_BODY = '{"success":false,"error":{"code":1005,"message":"another turn is already running in this session","details":null}}'
const PENDING_EVIDENCE_BODY = '{"error":"Source evidence unavailable; retry the request"}'

test('exact active-turn 409 from POST chat endpoint is classified and still errors', async () => {
  const result = await requestConflict({
    method: 'POST', url: '/api/v1/agent-chat', status: 409, body: ACTIVE_TURN_BODY,
  })
  assert.equal(result.calls.length, 1)
  assert.equal(result.error, '流式连接失败: Error: HTTP 409')
  assert.equal(result.conflict?.kind, 'active_turn')
  assert.equal(result.conflict?.code, 1005)
  assert.equal(result.conflict?.method, 'POST')
  assert.equal(result.conflict?.path, '/api/v1/agent-chat/session-1')
})

test('same active-turn contract holds for embed chat POST endpoints', async () => {
  const result = await requestConflict({
    method: 'POST', url: '/api/v1/embed/ch-1/agent-chat', status: 409, body: ACTIVE_TURN_BODY,
  })
  assert.equal(result.conflict?.kind, 'active_turn')
  assert.equal(result.error, '流式连接失败: Error: HTTP 409')
})

test('exact evidence-pending 409 from GET continue-stream is classified only for that response', async () => {
  const result = await requestConflict({
    method: 'GET', url: '/api/v1/sessions/continue-stream', status: 409, body: PENDING_EVIDENCE_BODY,
  })
  assert.equal(result.conflict?.kind, 'scoped_evidence_pending')
  assert.equal(result.error, '流式连接失败: Error: HTTP 409')
})

test('other 409 bodies, methods, paths and HTML stay generic conflict', async () => {
  const cases = [
    { method: 'GET' as const, url: '/api/v1/sessions/continue-stream', body: '{"error":"other"}' },
    { method: 'GET' as const, url: '/api/v1/sessions/continue-stream', body: '"Source evidence unavailable; retry the request"' },
    { method: 'GET' as const, url: '/api/v1/sessions/continue-stream', body: '{"error":"Source evidence unavailable; retry the request","extra":1}' },
    { method: 'POST' as const, url: '/api/v1/agent-chat', body: '<html>409</html>' },
    { method: 'POST' as const, url: '/api/v1/agent-chat', body: '{"success":false,"error":{"code":1005,"message":"other"}}' },
    { method: 'POST' as const, url: '/api/v1/agent-chat', body: '{"success":false,"error":{"code":1002,"message":"another turn is already running in this session"}}' },
    { method: 'POST' as const, url: '/api/v1/sessions/rewind', body: ACTIVE_TURN_BODY },
  ]
  for (const item of cases) {
    const result = await requestConflict({ ...item, status: 409 })
    assert.equal(result.conflict?.kind, 'other', `${item.method} ${item.url} ${item.body}`)
    assert.equal(result.error, '流式连接失败: Error: HTTP 409')
  }
})

test('401 keeps auth classification before media type and is not a conflict', async () => {
  const result = await requestConflict({
    method: 'POST', url: '/api/v1/agent-chat', status: 401,
    body: '{"error":"unauthorized"}', contentType: 'text/html',
  })
  assert.equal(result.conflict, null)
  assert.match(result.error || '', /HTTP 401/)
})
