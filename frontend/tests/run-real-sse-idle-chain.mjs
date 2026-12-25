// Orchestrates the bounded cross-language S chain on real loopback TCP:
//   Go test (TestRealTCPSSEProducerFixtureServerForReader) starts the
//   production Gin ContinueStream producer over a real listener and writes its
//   loopback URL to W1_SSE_FIXTURE_URL_FILE. This runner launches the real
//   production useStream + @microsoft/fetch-event-source reader fixture against
//   that socket, then waits for the bounded Go fixture test to exit normally.
// No model, production credential, external network or paid call is involved.
import { spawn } from 'node:child_process'
import { appendFileSync, existsSync, mkdirSync, readFileSync, rmSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { tmpdir } from 'node:os'
import path from 'node:path'
import process from 'node:process'

const goBin = process.env.W1_GO_BIN || 'go'
const root = fileURLToPath(new URL('../..', import.meta.url))
const nodeScript = fileURLToPath(new URL('./real-sse-idle-reader.mjs', import.meta.url))
const evidencePath = process.env.W1_SSE_READER_EVIDENCE_PATH || ''
const goLogPath = process.env.W1_SSE_GO_LOG_PATH || ''
const urlFile = process.env.W1_SSE_FIXTURE_URL_FILE || path.join(tmpdir(), `w1-sse-url-${process.pid}.txt`)
try { mkdirSync(path.dirname(urlFile), { recursive: true }) } catch {}
try { rmSync(urlFile, { force: true }) } catch {}
const started = Date.now()

const go = spawn(goBin, [
  'test', './internal/handler/session',
  '-run', '^TestRealTCPSSEProducerFixtureServerForReader$',
  '-count=1', '-v', '-vet=off', '-timeout=50s',
], {
  cwd: root,
  env: {
    ...process.env,
    W1_SSE_FIXTURE_SERVER: '1',
    W1_SSE_FIXTURE_URL_FILE: urlFile,
    GOTOOLCHAIN: process.env.GOTOOLCHAIN || 'local',
    GOSUMDB: process.env.GOSUMDB || 'sum.golang.org',
    GOPROXY: process.env.GOPROXY || 'https://proxy.golang.org,direct',
    GOCACHE: process.env.GOCACHE || path.join(tmpdir(), 'w1-sse-go-cache'),
    GOTMPDIR: process.env.GOTMPDIR || path.join(tmpdir(), 'w1-sse-go-tmp'),
  },
  stdio: ['ignore', 'pipe', 'pipe'],
})

let goOut = ''
let goErr = ''
let readerExit = null
let goExit = null
let readerStarted = false
let readerError = null
let settled = false

function logGo(chunk) {
  const text = chunk.toString()
  goOut += text
  process.stdout.write(text)
  if (goLogPath) {
    try { appendFileSync(goLogPath, text) } catch {}
  }
}
go.stdout.on('data', logGo)
go.stderr.on('data', (chunk) => {
  const text = chunk.toString()
  goErr += text
  process.stderr.write(text)
  if (goLogPath) {
    try { appendFileSync(goLogPath, text) } catch {}
  }
})
go.on('error', (err) => { goErr += String(err); finish(1, `go fixture spawn failed: ${err}`) })
go.on('close', (code, signal) => {
  goExit = { code, signal }
  if (!readerStarted) {
    finish(1, `go fixture exited before reader started: exit=${code} signal=${signal} err=${goErr.slice(-1200)}`)
    return
  }
  maybeFinish()
})

function startReader(url) {
  if (readerStarted) return
  readerStarted = true
  const child = spawn(process.execPath, [nodeScript], {
    cwd: path.join(root, 'frontend'),
    env: { ...process.env, W1_SSE_FIXTURE_URL: url, W1_SSE_READER_EVIDENCE_PATH: evidencePath },
    stdio: ['ignore', 'pipe', 'pipe'],
  })
  child.stdout.on('data', (b) => process.stdout.write(b))
  child.stderr.on('data', (b) => process.stderr.write(b))
  child.on('error', (err) => { readerError = String(err); finish(1, `reader spawn failed: ${err}`) })
  child.on('close', (code, signal) => {
    readerExit = { code, signal }
    if (code !== 0) finish(1, `reader failed: exit=${code} signal=${signal}`)
    else maybeFinish()
  })
}

const poll = setInterval(() => {
  if (!readerStarted && existsSync(urlFile)) {
    const url = readFileSync(urlFile, 'utf8').trim()
    if (/^http:\/\/127\.0\.0\.1:\d+$/.test(url)) {
      clearInterval(poll)
      startReader(url)
    }
  }
  if (Date.now() - started > 420000) finish(1, 'real SSE chain exceeded bounded 420s including cold compile')
}, 50)

function finish(code, message) {
  if (settled) return
  settled = true
  clearInterval(poll)
  clearTimeout(hardDeadline)
  if (message) console.error(message)
  if (code !== 0 && go.exitCode === null) {
    try { go.kill('SIGTERM') } catch {}
    setTimeout(() => { try { if (go.exitCode === null) go.kill('SIGKILL') } catch {} }, 2000).unref?.()
  }
  process.exitCode = code
}

function maybeFinish() {
  if (!readerStarted || readerExit === null || goExit === null) return
  clearInterval(poll)
  if (readerExit.code !== 0 || readerExit.signal) {
    finish(1, `reader failed: exit=${readerExit.code} signal=${readerExit.signal}`)
    return
  }
  if (goExit.code !== 0 || goExit.signal) {
    finish(1, `go fixture failed after reader success: exit=${goExit.code} signal=${goExit.signal} err=${goErr.slice(-1200)}`)
    return
  }
  if (settled) return
  settled = true
  clearInterval(poll)
  clearTimeout(hardDeadline)
  try { rmSync(urlFile, { force: true }) } catch {}
  process.exitCode = 0
}

const hardDeadline = setTimeout(() => finish(1, 'real SSE chain exceeded bounded 420s including cold compile'), 420000)
hardDeadline.unref?.()
