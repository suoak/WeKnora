import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { after, before, test } from 'node:test'
import { fileURLToPath } from 'node:url'
import { createServer, type ViteDevServer } from 'vite'
import { createSSRApp } from 'vue'
import { renderToString } from 'vue/server-renderer'

// Real production stream client + real @microsoft/fetch-event-source parser.
// Only local transport/env seams are stubbed; the JSON.parse handler under test
// is the unmodified frontend/src/api/chat/streame.ts module.
const fixture = JSON.parse(
  readFileSync(new URL('../../../../testdata/w1-sse-keepalive.json', import.meta.url), 'utf8'),
) as { keepalive: string; thinking_frame: string }

let server: ViteDevServer
let useStream: typeof import('./streame').useStream

const original = {
  localStorage: Object.getOwnPropertyDescriptor(globalThis, 'localStorage'),
  document: Object.getOwnPropertyDescriptor(globalThis, 'document'),
  window: Object.getOwnPropertyDescriptor(globalThis, 'window'),
  fetch: Object.getOwnPropertyDescriptor(globalThis, 'fetch'),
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
      name: 'stream-keepalive-test',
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

type Chunk = string | Uint8Array

function sseResponse(chunks: Chunk[], contentType = 'text/event-stream') {
  const encoder = new TextEncoder()
  const stream = new ReadableStream<Uint8Array>({
    start(controller) {
      for (const chunk of chunks) {
        controller.enqueue(typeof chunk === 'string' ? encoder.encode(chunk) : chunk)
      }
      controller.close()
    },
  })
  return new Response(stream, { status: 200, headers: { 'content-type': contentType } })
}

async function runWire(chunks: Chunk[], contentType = 'text/event-stream') {
  const calls: Array<{ url: string; init?: RequestInit }> = []
  const fakeFetch = async (url: RequestInfo | URL, init?: RequestInit) => {
    calls.push({ url: String(url), init })
    return sseResponse(chunks, contentType)
  }
  // Production streame.ts does not pass a fetch override, so the real
  // fetch-event-source package resolves `window.fetch` at call time.
  Object.defineProperty(globalThis, 'window', {
    configurable: true,
    value: { clearTimeout, setTimeout, fetch: fakeFetch, location: { pathname: '/', href: 'http://localhost/' } },
  })
  let stream!: ReturnType<typeof useStream>
  await renderToString(createSSRApp({ setup() { stream = useStream(); return () => null } }))
  const parsed: Array<Record<string, unknown>> = []
  stream.onChunk((data) => parsed.push(data as Record<string, unknown>))
  try {
    await stream.startStream({
      session_id: 'session', query: 'question', method: 'POST', url: '/api/v1/agent-chat',
    })
    return { parsed, error: stream.error.value, calls }
  } finally {
    stream.stopStream()
  }
}

test('real keepalive comment frame alone is ignored without a stream error', async () => {
  const result = await runWire([fixture.keepalive])
  assert.equal(result.error, null)
  assert.deepEqual(result.parsed, [])
})

test('real keepalive before and in the middle of normal frames keeps the stream healthy', async () => {
  const result = await runWire([
    fixture.keepalive, fixture.keepalive, fixture.thinking_frame, fixture.thinking_frame,
  ])
  assert.equal(result.error, null)
  assert.equal(result.parsed.length, 2)
  assert.equal(result.parsed[0].response_type, 'thinking')
})

test('repeated keepalive comments do not break later events', async () => {
  const result = await runWire([
    fixture.thinking_frame, fixture.keepalive, fixture.keepalive, fixture.keepalive,
  ])
  assert.equal(result.error, null)
  assert.equal(result.parsed.length, 1)
})

test('byte-by-byte UTF-8 frame still parses after the keepalive guard', async () => {
  const unicodeFrame = 'event:message\ndata:{"id":"request","response_type":"answer","content":"中文","done":false}\n\n'
  const bytes = new TextEncoder().encode(unicodeFrame)
  const result = await runWire([fixture.keepalive, ...Array.from(bytes).map((b) => new Uint8Array([b]))])
  assert.equal(result.error, null)
  assert.equal(result.parsed.length, 1)
  assert.equal(result.parsed[0].content, '中文')
})

test('multiline SSE data remains a single parsed JSON event', async () => {
  const result = await runWire([
    'event:message\ndata:{"id":"request",\ndata:"response_type":"answer"}\n\n',
  ])
  assert.equal(result.error, null)
  assert.equal(result.parsed.length, 1)
  assert.equal(result.parsed[0].response_type, 'answer')
})

test('non-empty malformed JSON still surfaces a stream error and is not dispatched', async () => {
  const result = await runWire([fixture.keepalive, 'event:message\ndata:{"id":"request"\n\n'])
  assert.match(result.error || '', /流式连接失败: SyntaxError/)
  assert.deepEqual(result.parsed, [])
})

test('proxy HTML is still rejected by media type, not swallowed as keepalive', async () => {
  const result = await runWire(['<html><body>502 Bad Gateway</body></html>\n\n'], 'text/html; charset=utf-8')
  assert.match(result.error || '', /流式连接失败: Error: Expected content-type to be text\/event-stream/)
  assert.deepEqual(result.parsed, [])
})

test('SSE media type accepts legal parameters and mixed case', async () => {
  const result = await runWire(
    [fixture.keepalive, fixture.thinking_frame],
    'Text/Event-Stream; charset=utf-8',
  )
  assert.equal(result.error, null)
  assert.equal(result.parsed.length, 1)
})

test('HTTP 401/409 keep status classification before media type', async () => {
  for (const status of [401, 409]) {
    const calls: string[] = []
    const fakeFetch = async (url: RequestInfo | URL) => {
      calls.push(String(url))
      return new Response('<html>error</html>', { status, headers: { 'content-type': 'text/html' } })
    }
    Object.defineProperty(globalThis, 'window', {
      configurable: true,
      value: { clearTimeout, setTimeout, fetch: fakeFetch, location: { pathname: '/', href: 'http://localhost/' } },
    })
    let stream!: ReturnType<typeof useStream>
    await renderToString(createSSRApp({ setup() { stream = useStream(); return () => null } }))
    try {
      await stream.startStream({
        session_id: 'session', query: 'question', method: 'POST', url: '/api/v1/agent-chat',
      })
      assert.equal(calls.length, 1)
      if (status === 401) {
        assert.match(stream.error.value || '', /HTTP 401/)
      } else {
        assert.equal(stream.error.value, '流式连接失败: Error: HTTP 409')
      }
    } finally {
      stream.stopStream()
    }
  }
})

test('EOF-truncated event without a blank line is not promoted to a parsed event', async () => {
  const result = await runWire([
    fixture.thinking_frame + 'event:message\ndata:{"id":"request","response_type":"answer"',
  ])
  assert.equal(result.error, null)
  assert.equal(result.parsed.length, 1)
  assert.equal(result.parsed[0].response_type, 'thinking')
})
