import assert from 'node:assert/strict'
import crypto from 'node:crypto'
import { readFileSync } from 'node:fs'
import { fileURLToPath, pathToFileURL } from 'node:url'
import { createServer } from 'vite'
import { createSSRApp } from 'vue'
import { renderToString } from 'vue/server-renderer'

// Cross-language reader fixture. It consumes the real loopback HTTP server
// started by TestRealTCPSSEProducerFixtureServerForReader (production Gin
// ContinueStream + serializer + production 15s keepalive writer). It does NOT
// generate SSE bytes itself: the checked-in fixture is used only to verify the
// bytes received from the Go producer.
const fixture = JSON.parse(
  readFileSync(new URL('../../testdata/w1-sse-real-tcp.json', import.meta.url), 'utf8'),
)
const fixtureSha = crypto.createHash('sha256').update(readFileSync(new URL('../../testdata/w1-sse-real-tcp.json', import.meta.url))).digest('hex')
const fixtureUrl = process.env.W1_SSE_FIXTURE_URL
if (!fixtureUrl) throw new Error('W1_SSE_FIXTURE_URL is required (provided by Go real-TCP producer test)')
assert.match(fixtureUrl, /^http:\/\/127\.0\.0\.1:\d+$/, 'loopback fixture URL required')

const started = Date.now()
const now = () => Date.now() - started
const rawResponse = { normal: [], no_complete: [] }
const pendingCaptures = []
const fetchImpl = globalThis.fetch
function captureFetch(...args) {
  const url = String(args[0] ?? '')
  return fetchImpl(...args).then((res) => {
    if (!res.body) return res
    rawResponse.requestIds = rawResponse.requestIds || {}
    rawResponse.requestCounts = rawResponse.requestCounts || {}
    const requestId = res.headers.get('x-request-id') || ''
    const key = url.includes('no-complete') ? 'no_complete' : 'normal'
    rawResponse.requestIds[key] = requestId
    rawResponse.requestCounts[key] = (rawResponse.requestCounts[key] || 0) + 1
    const [bodyForReader, bodyForCapture] = res.body.tee()
    pendingCaptures.push((async () => {
      const reader = bodyForCapture.getReader()
      try {
        for (;;) {
          const { done, value } = await reader.read()
          if (done) break
          if (value && value.byteLength) {
            rawResponse[key].push({ atMs: now(), bytes: Buffer.from(value) })
          }
        }
      } catch (e) {
        rawResponse[key].push({ atMs: now(), error: String(e) })
      }
    })())
    return new Response(bodyForReader, { status: res.status, headers: res.headers })
  })
}

const original = {
  localStorage: Object.getOwnPropertyDescriptor(globalThis, 'localStorage'),
  document: Object.getOwnPropertyDescriptor(globalThis, 'document'),
  window: Object.getOwnPropertyDescriptor(globalThis, 'window'),
}
Object.defineProperty(globalThis, 'localStorage', {
  configurable: true,
  value: { getItem: (key) => (key === 'weknora_token' ? 'test-token' : null) },
})
Object.defineProperty(globalThis, 'document', {
  configurable: true,
  value: { hidden: false, addEventListener() {}, removeEventListener() {} },
})
Object.defineProperty(globalThis, 'window', {
  configurable: true,
  value: {
    clearTimeout,
    setTimeout,
    fetch: captureFetch,
    location: { pathname: '/', href: 'http://localhost/' },
  },
})

const server = await createServer({
  configFile: false,
  plugins: [{
    name: 'real-sse-reader-mocks',
    enforce: 'pre',
    resolveId(id) { if (id.startsWith('\0mock:')) return id },
    load(id) {
      if (!id.startsWith('\0mock:')) return
      const key = id.slice('mock:'.length + 1)
      const mocks = {
        '@/utils/index': `export const generateRandomString = () => 'test-request';`,
        '@/i18n': `export default { global: { t: (key) => key === 'error.streamFailed' ? 'stream failed' : key, locale: { value: 'zh-CN' } } };`,
        '@/utils/authRefresh': `
          export class StreamAuthError extends Error { constructor(status) { super('HTTP ' + status); this.name = 'StreamAuthError' } }
          export const isStreamAuthError = (e) => e && e.name === 'StreamAuthError';
          export const refreshAccessTokenShared = async () => '';
          export const runStreamWithAuthRetry = async ({ run, initialToken }) => run(initialToken);
        `,
      }
      return mocks[key]
    },
  }],
  optimizeDeps: { noDiscovery: true, entries: [] },
  resolve: {
    alias: [
      { find: '@/utils/index', replacement: '\0mock:@/utils/index' },
      { find: '@/i18n', replacement: '\0mock:@/i18n' },
      { find: '@/utils/authRefresh', replacement: '\0mock:@/utils/authRefresh' },
      { find: '@', replacement: fileURLToPath(new URL('../src', import.meta.url)) },
    ],
  },
  server: { middlewareMode: true, hmr: false },
  appType: 'custom',
})

let useStream
try {
  ;({ useStream } = await server.ssrLoadModule('/src/api/chat/streame.ts'))
} catch (e) {
  await server.close()
  throw e
}

function startStream(mode, sessionId) {
  return new Promise((resolve) => {
    let stream
    const chunks = []
    renderToString(createSSRApp({ setup() { stream = useStream(); return () => null } })).then(async () => {
      stream.onChunk((data) => {
        chunks.push({ atMs: now(), responseType: data.response_type, content: data.content, done: data.done })
      })
      await stream.startStream({
        session_id: sessionId,
        query: mode === 'normal' ? 'fixture-query-normal' : 'fixture-query-no-complete',
        method: 'GET',
        url: `${fixtureUrl}/fixture/sse-idle`,
        attemptKey: `real-net-${mode}`,
      })
      resolve({
        error: stream.error.value,
        conflict: stream.conflict.value,
        chunks,
        mode,
        sessionId,
        isStreaming: stream.isStreaming.value,
      })
    })
  })
}

const deadline = setTimeout(() => { throw new Error('real SSE reader fixture exceeded bounded 25s deadline') }, 25000)
let normal, noComplete
try {
  [normal, noComplete] = await Promise.all([
    startStream('normal', 'session-real-tcp-normal'),
    startStream('no-complete', 'session-real-tcp-no-complete'),
  ])
} finally {
  clearTimeout(deadline)
  await server.close()
  for (const [name, value] of Object.entries(original)) {
    if (value) Object.defineProperty(globalThis, name, value)
    else Reflect.deleteProperty(globalThis, name)
  }
}

assert.equal(normal.error, null)
assert.equal(normal.conflict, null)
assert.deepEqual(normal.chunks.map((c) => c.responseType), ['thinking', 'answer', 'complete'])
assert.equal(normal.chunks[0].content, 'fixture-initial')
assert.equal(normal.chunks[1].content, 'fixture-after-idle')
assert.equal(normal.chunks[2].done, true)
const normalIdleGap = normal.chunks[1].atMs - normal.chunks[0].atMs
assert.ok(normalIdleGap >= 14500, `normal idle gap too short: ${normalIdleGap}ms`)
assert.ok(normalIdleGap <= 19000, `normal idle gap too long: ${normalIdleGap}ms`)

assert.equal(noComplete.error, null)
assert.equal(noComplete.conflict, null)
assert.deepEqual(noComplete.chunks.map((c) => c.responseType), ['thinking'])
assert.equal(noComplete.chunks[0].content, 'fixture-initial')
assert.equal(noComplete.isStreaming, false)
assert.equal(noComplete.chunks.some((c) => c.responseType === 'complete'), false,
  'EOF without complete must not fabricate a success completion')
assert.equal(rawResponse.requestCounts?.normal, 1, 'normal stream must not auto-retry')
assert.equal(rawResponse.requestCounts?.no_complete, 1, 'no-complete stream must not auto-retry')
assert.equal(normal.chunks.some((c) => c.responseType === 'complete'), true)

function rawSummary(key) {
  const parts = rawResponse[key]
  const bytes = Buffer.concat(parts.map((p) => p.bytes || Buffer.alloc(0)))
  const keepaliveBuf = Buffer.from(': keep-alive\n\n')
  const keepaliveChunk = parts.find((p) => (p.bytes || Buffer.alloc(0)).includes(keepaliveBuf))
  return {
    chunks: parts.map((p) => ({
      atMs: p.atMs,
      bytes: p.bytes ? p.bytes.byteLength : 0,
      sha256: p.bytes ? crypto.createHash('sha256').update(p.bytes).digest('hex') : null,
      error: p.error,
    })),
    bytes_len: bytes.byteLength,
    sha256: crypto.createHash('sha256').update(bytes).digest('hex'),
    text_equals_fixture: bytes.toString('utf8') === (key === 'normal'
      ? fixture.initial_frame + fixture.keepalive + fixture.followup_frame + fixture.complete_frame
      : fixture.initial_frame + fixture.keepalive),
    keepalive_at_ms: keepaliveChunk?.atMs ?? null,
    first_at_ms: parts[0]?.atMs ?? null,
  }
}
await Promise.all(pendingCaptures)
const rawNormal = rawSummary('normal')
const rawNoComplete = rawSummary('no_complete')
assert.equal(rawNormal.text_equals_fixture, true, 'normal raw SSE bytes must equal fixture bytes')
assert.equal(rawNoComplete.text_equals_fixture, true, 'no-complete raw SSE bytes must equal fixture prefix')
assert.ok(rawNormal.keepalive_at_ms - rawNormal.first_at_ms >= 14500, 'raw keepalive arrived after idle interval')
assert.ok(rawNoComplete.keepalive_at_ms - rawNoComplete.first_at_ms >= 14500, 'raw no-complete keepalive arrived after idle interval')
assert.ok(rawNormal.keepalive_at_ms - rawNormal.first_at_ms <= 19000, 'raw keepalive bounded')
const evidence = {
  transport: 'real-go-tcp-producer-via-production-useStream-fetch-event-source',
  fixture_sha256: fixtureSha,
  fixture_bytes: {
    keepalive: Buffer.byteLength(fixture.keepalive),
    keepalive_sha256: crypto.createHash('sha256').update(fixture.keepalive).digest('hex'),
  },
  request_ids: rawResponse.requestIds || {},
  request_counts: rawResponse.requestCounts || {},
  raw_normal: rawNormal,
  raw_no_complete: rawNoComplete,
  normal: { chunks: normal.chunks, idle_gap_ms: normalIdleGap, error: normal.error, conflict: normal.conflict, is_streaming: normal.isStreaming },
  no_complete: { chunks: noComplete.chunks, error: noComplete.error, conflict: noComplete.conflict, is_streaming: noComplete.isStreaming },
  total_ms: now(),
}
const outPath = process.env.W1_SSE_READER_EVIDENCE_PATH
if (outPath) {
  const fs = await import('node:fs')
  fs.mkdirSync(new URL('.', pathToFileURL(outPath)), { recursive: true })
  fs.writeFileSync(outPath, `${JSON.stringify(evidence)}\n`)
}
console.log(`REAL_SSE_READER_EVIDENCE=${JSON.stringify(evidence)}`)
