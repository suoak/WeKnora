import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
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
  body: string | ReadableStream<Uint8Array>
  contentType?: string
  attemptKey?: string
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
  return runStreamRequest(params, calls)
}

async function runStreamRequest(
  params: { method: 'GET' | 'POST'; url: string; attemptKey?: string },
  calls: string[],
) {
  let stream!: ReturnType<typeof useStream>
  await renderToString(createSSRApp({ setup() { stream = useStream(); return () => null } }))
  try {
    await stream.startStream({
      session_id: 'session-1', query: 'question', method: params.method, url: params.url,
      attemptKey: params.attemptKey,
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

const ACTIVE_TURN_BODY = readFileSync(
  new URL('../../../../testdata/w1-stream-conflict-post.json', import.meta.url), 'utf8',
).trim()
const PENDING_EVIDENCE_BODY = readFileSync(
  new URL('../../../../testdata/w1-stream-conflict-get.json', import.meta.url), 'utf8',
).trim()
const encoder = new TextEncoder()
const splitBytes = (text: string, chunkSize: number) => {
  const bytes = encoder.encode(text)
  const chunks: Uint8Array[] = []
  for (let offset = 0; offset < bytes.byteLength; offset += chunkSize) {
    chunks.push(bytes.slice(offset, offset + chunkSize))
  }
  return chunks
}
const streamFromChunks = (
  chunks: Uint8Array[],
  hooks: { onCancel?: () => void } = {},
) => new ReadableStream<Uint8Array>({
  start(controller) {
    for (const chunk of chunks) controller.enqueue(chunk)
    controller.close()
  },
  cancel() { hooks.onCancel?.() },
})
const streamFromChunksSlow = (
  chunks: Uint8Array[],
  hooks: { onCancel?: () => void; onRead?: () => void; keepOpen?: boolean } = {},
) => {
  let index = 0
  return new ReadableStream<Uint8Array>({
    pull(controller) {
      hooks.onRead?.()
      if (index < chunks.length) controller.enqueue(chunks[index++])
      else if (!hooks.keepOpen) controller.close()
    },
    cancel() { hooks.onCancel?.() },
  })
}
const streamFromChunksOpen = (chunks: Uint8Array[], hooks: { onCancel?: () => void } = {}) =>
  streamFromChunksSlow(chunks, { ...hooks, keepOpen: true })

test('exact active-turn 409 from real POST chat route is classified and still errors', async () => {
  const result = await requestConflict({
    method: 'POST', url: '/api/v1/agent-chat', status: 409, body: ACTIVE_TURN_BODY,
    attemptKey: 'attempt-1',
  })
  assert.equal(result.calls.length, 1)
  assert.equal(result.error, '流式连接失败: Error: HTTP 409')
  assert.equal(result.conflict?.kind, 'active_turn')
  assert.equal(result.conflict?.code, 1005)
  assert.equal(result.conflict?.method, 'POST')
  assert.equal(result.conflict?.path, '/api/v1/agent-chat/session-1')
  assert.equal(result.conflict?.sessionId, 'session-1')
  assert.equal(result.conflict?.attemptKey, 'attempt-1')
})

test('same active-turn contract holds for embed chat POST endpoints', async () => {
  const result = await requestConflict({
    method: 'POST', url: '/api/v1/embed/ch-1/knowledge-chat', status: 409, body: ACTIVE_TURN_BODY,
    attemptKey: 'attempt-embed',
  })
  assert.equal(result.conflict?.kind, 'active_turn')
  assert.equal(result.conflict?.sessionId, 'session-1')
  assert.equal(result.error, '流式连接失败: Error: HTTP 409')
})

test('exact evidence-pending 409 from GET continue-stream is classified only for that response', async () => {
  const result = await requestConflict({
    method: 'GET', url: '/api/v1/sessions/continue-stream', status: 409, body: PENDING_EVIDENCE_BODY,
    attemptKey: 'attempt-get',
  })
  assert.equal(result.conflict?.kind, 'scoped_evidence_pending')
  assert.equal(result.conflict?.sessionId, 'session-1')
  assert.equal(result.conflict?.path, '/api/v1/sessions/continue-stream/session-1')
  assert.equal(result.conflict?.attemptKey, 'attempt-get')
  assert.equal(result.error, '流式连接失败: Error: HTTP 409')
})

test('other paths, methods and bodies stay generic conflict metadata', async () => {
  const cases = [
    { method: 'GET' as const, url: '/api/v1/sessions/continue-stream', body: '{"error":"other"}' },
    { method: 'GET' as const, url: '/api/v1/sessions/continue-stream', body: '{"error":"Source evidence unavailable; retry the request","extra":1}' },
    { method: 'GET' as const, url: '/api/v1/sessions/continue-stream', body: '<html>409</html>' },
    { method: 'POST' as const, url: '/api/v1/agent-chat', body: '<html>409</html>' },
    { method: 'POST' as const, url: '/api/v1/agent-chat', body: '{"success":false,"error":{"code":1005,"message":"other"}}' },
    { method: 'POST' as const, url: '/api/v1/agent-chat', body: '{"success":false,"error":{"code":1002,"message":"another turn is already running in this session"}}' },
    { method: 'POST' as const, url: '/api/v1/sessions/rewind', body: ACTIVE_TURN_BODY },
    { method: 'GET' as const, url: '/api/v1/agent-chat', body: ACTIVE_TURN_BODY },
    { method: 'POST' as const, url: '/api/v1/sessions/continue-stream', body: PENDING_EVIDENCE_BODY },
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

test('409 raw body below the byte limit classifies the exact producer envelope', async () => {
  const padded = ACTIVE_TURN_BODY + ' '.repeat(4095 - encoder.encode(ACTIVE_TURN_BODY).byteLength)
  assert.equal(encoder.encode(padded).byteLength, 4095)
  const result = await requestConflict({
    method: 'POST', url: '/api/v1/agent-chat', status: 409,
    body: streamFromChunks([encoder.encode(padded)]), attemptKey: 'attempt-4095',
  })
  assert.equal(result.conflict?.kind, 'active_turn')
  assert.equal(result.error, '流式连接失败: Error: HTTP 409')
})

test('409 raw body at or above the exact byte limit is oversized and falls back generic', async () => {
  const baseBytes = encoder.encode(ACTIVE_TURN_BODY).byteLength
  for (const size of [4096, 4097]) {
    let cancelled = 0
    const exact = ACTIVE_TURN_BODY + ' '.repeat(size - baseBytes)
    assert.equal(encoder.encode(exact).byteLength, size)
    const result = await requestConflict({
      method: 'POST', url: '/api/v1/agent-chat', status: 409,
      body: streamFromChunksOpen([encoder.encode(exact)], { onCancel: () => { cancelled++ } }),
      attemptKey: `attempt-${size}`,
    })
    assert.equal(result.conflict, null, `size=${size}`)
    assert.equal(result.error, '流式连接失败: Error: HTTP 409')
    await new Promise((resolve) => setTimeout(resolve, 20))
    assert.equal(cancelled, 1, `oversized reader is cancelled size=${size}`)
  }
})

test('409 raw body over the byte limit with valid JSON prefix and trailing garbage is oversized', async () => {
  const tail = 'TRAILING_NON_JSON'
  const full = ACTIVE_TURN_BODY.padEnd(4096, ' ') + tail
  assert.equal(encoder.encode(full).byteLength, 4096 + tail.length)
  for (const chunks of [
    [encoder.encode(full)],
    splitBytes(full, 7),
    splitBytes(full, 512),
    [...splitBytes(full.slice(0, 4096), 64), encoder.encode(tail)],
  ]) {
    let cancelled = 0
    const result = await requestConflict({
      method: 'POST', url: '/api/v1/agent-chat', status: 409,
      body: streamFromChunksOpen(chunks, { onCancel: () => { cancelled++ } }),
      attemptKey: 'attempt-over',
    })
    assert.equal(result.conflict, null, `chunks=${chunks.length}`)
    assert.equal(result.error, '流式连接失败: Error: HTTP 409')
    await new Promise((resolve) => setTimeout(resolve, 10))
    assert.equal(cancelled, 1, `oversized reader cancelled chunks=${chunks.length}`)
  }
})

test('oversized GET pending response with trailing bytes is not specialized', async () => {
  const full = PENDING_EVIDENCE_BODY.padEnd(4096, ' ') + 'junk'
  const result = await requestConflict({
    method: 'GET', url: '/api/v1/sessions/continue-stream', status: 409,
    body: streamFromChunks(splitBytes(full, 13)), attemptKey: 'attempt-get-over',
  })
  assert.equal(result.conflict, null)
  assert.equal(result.error, '流式连接失败: Error: HTTP 409')
})

test('multi-byte UTF-8 split across chunks uses byte count, stays bounded and generic', async () => {
  // First prove byte-counting, not character counting: 4090 ASCII chars plus
  // two 3-byte UTF-8 chars is 4096 bytes even though it is only 4092 chars.
  const boundary = 'x'.repeat(4090) + '中文'
  assert.equal(boundary.length, 4092)
  assert.equal(encoder.encode(boundary).byteLength, 4096)
  let cancelled = 0
  const exactBytes = await requestConflict({
    method: 'GET', url: '/api/v1/sessions/continue-stream', status: 409,
    body: streamFromChunksOpen(splitBytes(boundary, 5), { onCancel: () => { cancelled++ } }),
    attemptKey: 'attempt-utf8-boundary',
  })
  assert.equal(exactBytes.conflict, null)
  assert.equal(exactBytes.error, '流式连接失败: Error: HTTP 409')
  await new Promise((resolve) => setTimeout(resolve, 10))
  assert.equal(cancelled, 1)

  // 4095 bytes is still under the raw-byte limit and must be read to EOF.
  const under = 'x'.repeat(4089) + '中文'
  assert.equal(encoder.encode(under).byteLength, 4095)
  const underLimit = await requestConflict({
    method: 'GET', url: '/api/v1/sessions/continue-stream', status: 409,
    body: streamFromChunks(splitBytes(under, 4)), attemptKey: 'attempt-utf8-under',
  })
  assert.equal(underLimit.conflict?.kind, 'other')
  assert.equal(underLimit.error, '流式连接失败: Error: HTTP 409')

  // Split multibyte characters themselves across chunks and keep the stream
  // open behind them: the decoder/reader must neither hang nor classify a
  // partial/whole unknown UTF-8 JSON body as a producer conflict.
  const utf8Body = '{"error":"来源证据待定","extra":"é中文"}'
  const splitInsideCharacters = splitBytes(utf8Body, 2)
  const result = await requestConflict({
    method: 'GET', url: '/api/v1/sessions/continue-stream', status: 409,
    body: streamFromChunksSlow(splitInsideCharacters), attemptKey: 'attempt-utf8-split',
  })
  assert.equal(result.conflict?.kind, 'other')
  assert.equal(result.error, '流式连接失败: Error: HTTP 409')
})

test('valid producer bodies split across single-byte or multi-chunk streams still classify', async () => {
  const activeByteChunks = splitBytes(ACTIVE_TURN_BODY, 1)
  const active = await requestConflict({
    method: 'POST', url: '/api/v1/agent-chat', status: 409,
    body: streamFromChunksSlow(activeByteChunks), attemptKey: 'attempt-active-byte',
  })
  assert.equal(active.conflict?.kind, 'active_turn')
  assert.equal(active.error, '流式连接失败: Error: HTTP 409')

  const pendingChunks = splitBytes(PENDING_EVIDENCE_BODY, 3)
  const pending = await requestConflict({
    method: 'GET', url: '/api/v1/sessions/continue-stream', status: 409,
    body: streamFromChunksSlow(pendingChunks), attemptKey: 'attempt-pending-multi',
  })
  assert.equal(pending.conflict?.kind, 'scoped_evidence_pending')
  assert.equal(pending.error, '流式连接失败: Error: HTTP 409')
})

test('oversized raw body stuck open after limit is rejected immediately and cancelled', async () => {
  let cancelled = 0
  const chunk = encoder.encode('x'.repeat(4096))
  const body = new ReadableStream<Uint8Array>({
    pull(controller) {
      controller.enqueue(chunk)
      // Never close or enqueue again: the reader must not wait for EOF.
    },
    cancel() { cancelled++ },
  })
  const fakeFetch = async () => new Response(body, {
    status: 409, headers: { 'content-type': 'application/json' },
  })
  Object.defineProperty(globalThis, 'window', {
    configurable: true,
    value: { clearTimeout, setTimeout, fetch: fakeFetch, location: { pathname: '/', href: 'http://localhost/' } },
  })
  let stream!: ReturnType<typeof useStream>
  await renderToString(createSSRApp({ setup() { stream = useStream(); return () => null } }))
  const startedAt = Date.now()
  try {
    await stream.startStream({
      session_id: 'session-1', query: 'question', method: 'POST', url: '/api/v1/agent-chat',
      attemptKey: 'attempt-open-oversize',
    })
    assert.ok(Date.now() - startedAt < 500, 'oversized response must return without waiting for deadline/EOF')
    assert.equal(stream.conflict.value, null)
    assert.equal(stream.error.value, '流式连接失败: Error: HTTP 409')
    assert.equal(cancelled, 1)
  } finally {
    stream.stopStream()
  }
})

test('unfinished 409 body times out to generic error without hanging or leaking body', async () => {
  const encoder = new TextEncoder()
  const body = new ReadableStream<Uint8Array>({
    start(controller) {
      controller.enqueue(encoder.encode('{"success":false,"error":{"code":1005,'))
    },
  })
  const fakeFetch = async () => new Response(body, {
    status: 409,
    headers: { 'content-type': 'application/json' },
  })
  Object.defineProperty(globalThis, 'window', {
    configurable: true,
    value: { clearTimeout, setTimeout, fetch: fakeFetch, location: { pathname: '/', href: 'http://localhost/' } },
  })
  let stream!: ReturnType<typeof useStream>
  await renderToString(createSSRApp({ setup() { stream = useStream(); return () => null } }))
  const startedAt = Date.now()
  try {
    await stream.startStream({
      session_id: 'session-1', query: 'question', method: 'POST', url: '/api/v1/agent-chat',
      attemptKey: 'attempt-stalled',
    })
    assert.ok(Date.now() - startedAt < 5000, '409 body read must be bounded by a finite deadline')
    assert.equal(stream.conflict.value, null)
    assert.equal(stream.error.value, '流式连接失败: Error: HTTP 409')
  } finally {
    stream.stopStream()
  }
})

test('newer send generation ignores stale 409 classification', async () => {
  let releaseFirst!: (res: Response) => void
  const firstResponse = new Promise<Response>((resolve) => { releaseFirst = resolve })
  let call = 0
  const fakeFetch = async () => {
    call++
    if (call === 1) return firstResponse
    return new Response('', { status: 200, headers: { 'content-type': 'text/event-stream' } })
  }
  Object.defineProperty(globalThis, 'window', {
    configurable: true,
    value: { clearTimeout, setTimeout, fetch: fakeFetch, location: { pathname: '/', href: 'http://localhost/' } },
  })
  let stream!: ReturnType<typeof useStream>
  await renderToString(createSSRApp({ setup() { stream = useStream(); return () => null } }))
  try {
    const first = stream.startStream({
      session_id: 'session-1', query: 'first', method: 'POST', url: '/api/v1/agent-chat',
      attemptKey: 'old-attempt',
    })
    const second = stream.startStream({
      session_id: 'session-2', query: 'second', method: 'POST', url: '/api/v1/agent-chat',
      attemptKey: 'new-attempt',
    })
    releaseFirst(new Response(ACTIVE_TURN_BODY, {
      status: 409, headers: { 'content-type': 'application/json' },
    }))
    await Promise.all([first, second])
    assert.equal(stream.conflict.value, null)
    assert.notEqual(stream.error.value, '流式连接失败: Error: HTTP 409')
  } finally {
    stream.stopStream()
  }
})
