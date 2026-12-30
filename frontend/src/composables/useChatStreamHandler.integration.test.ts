import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test, { type TestContext } from 'node:test'
import vm from 'node:vm'
import ts from 'typescript'
import * as vue from 'vue'
import * as finalContent from '../utils/finalArtifactContent.ts'
import * as history from '../utils/rag-pipeline-history.ts'
import * as timestamps from '../utils/messageTimestamp.ts'
import * as steering from '../utils/steerStreamFork.ts'
import * as executionFailure from '../utils/executionFailureDisplay.ts'
import { useProtectedImageRecovery } from './useProtectedImageRecovery.ts'
import { clearProtectedFileFailureCache, hydrateProtectedFileImages } from '../utils/security.ts'
import { setDefaultProtectedFileAccess } from '../utils/protectedFileAccess.ts'
import type { useChatStreamHandler as StreamHandler } from './useChatStreamHandler.ts'

// Load the entire production SSE handler, not a sliced switch branch. Only
// useI18n needs a setup-context stub; every state transition/helper is real.
const source = readFileSync(new URL('./useChatStreamHandler.ts', import.meta.url), 'utf8')
const compiled = ts.transpileModule(source, {
  compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
}).outputText
const modules: Record<string, unknown> = {
  vue, 'vue-i18n': { useI18n: () => ({ t: (key: string) => key }) },
  '@/utils/finalArtifactContent': finalContent,
  '@/utils/rag-pipeline-history': history,
  '@/utils/messageTimestamp': timestamps,
  '@/utils/steerStreamFork': steering,
  '@/utils/executionFailureDisplay': executionFailure,
}
const exports: { useChatStreamHandler?: typeof StreamHandler } = {}
vm.runInNewContext(compiled, {
  exports, console,
  require: (id: string) => {
    assert.ok(id in modules, `unexpected import ${id}`)
    return modules[id]
  },
})
const useChatStreamHandler = exports.useChatStreamHandler!

for (const composerUsesAgent of [false, true]) {
  test(`history uses each persisted agent ID when composer agent mode is ${composerUsesAgent}`, async () => {
    const messagesList = vue.reactive<Record<string, unknown>[]>([])
    const handler = useChatStreamHandler({
      messagesList, loading: vue.ref(false), isReplying: vue.ref(false),
      currentAssistantMessageId: vue.ref(''), fullContent: vue.ref(''),
      isAgentStreamSession: () => composerUsesAgent, scrollToBottom() {},
    })
    await handler.handleMsgList([
      { id: 'quick-history', role: 'assistant', agent_id: 'builtin-quick-answer',
        content: 'Quick answer', is_completed: true },
      { id: 'agent-history', role: 'assistant', agent_id: 'builtin-smart-reasoning',
        content: 'Agent answer', is_completed: true },
      { id: 'legacy-history', role: 'assistant', content: 'Legacy answer', is_completed: true },
      { id: 'user-history', role: 'user', agent_id: 'builtin-quick-answer', content: 'Question' },
    ])
    const byId = Object.fromEntries(messagesList.map(row => [row.id, row]))
    assert.equal(byId['quick-history'].isRagMode, true)
    assert.notEqual(byId['agent-history'].isRagMode, true)
    assert.equal(byId['legacy-history'].isRagMode === true, !composerUsesAgent)
    assert.notEqual(byId['user-history'].isRagMode, true)
  })
}

function setup(t: TestContext, mode: 'ordinary' | 'quick-timeline' | 'agent') {
  const effects = vue.effectScope()
  const oldWindow = (globalThis as any).window
  const oldFetch = globalThis.fetch
  ;(globalThis as any).window = { location: { origin: 'http://localhost' }, addEventListener() {} }
  clearProtectedFileFailureCache()
  t.after(() => {
    effects.stop()
    globalThis.fetch = oldFetch
    ;(globalThis as any).window = oldWindow
    setDefaultProtectedFileAccess(null)
    clearProtectedFileFailureCache()
  })
  const source = `local://2/exports/${mode}-${encodeURIComponent(t.name)}.png`
  const attrs: Record<string, string> = { src: source }
  const img = {
    dataset: {} as Record<string, string>, style: { display: '' },
    get src() { return attrs.src }, set src(value: string) { attrs.src = value },
    getAttribute: (key: string) => attrs[key] || '',
    setAttribute: (key: string, value: string) => { attrs[key] = value },
    removeAttribute: (key: string) => { delete attrs[key] },
  }
  const root = { querySelectorAll: () => [img] } as unknown as ParentNode
  const message = vue.reactive<Record<string, any>>({
    id: 'assistant', assistant_message_id: 'assistant', request_id: 'request', role: 'assistant',
    content: '', is_completed: false, isAgentMode: mode !== 'ordinary',
  })
  const messagesList = vue.reactive([message])
  const loading = vue.ref(true), isReplying = vue.ref(true)
  const currentAssistantMessageId = vue.ref('assistant'), fullContent = vue.ref('')
  const replies: string[] = [], turns: unknown[] = [], errors: string[] = []
  const handler = useChatStreamHandler({
    messagesList, loading, isReplying, currentAssistantMessageId, fullContent,
    isAgentStreamSession: () => mode === 'agent', scrollToBottom() {},
    onReplyComplete: content => replies.push(content), onTurnComplete: message => turns.push(message),
    onError: error => errors.push(error),
  })
  const access = () => ({ mode: 'message' as const, sessionId: 'session', messageId: String(message.assistant_message_id) })
  const revealed = vue.ref(Number.MAX_SAFE_INTEGER)
  const ready = vue.computed(() => Boolean(message.is_completed) && !message.persistence_error
    && revealed.value >= message.content.length)
  effects.run(() => useProtectedImageRecovery(() => root, access, () => ready.value))
  let persisted = false
  const requests: Array<{ url: string; headers: unknown }> = []
  globalThis.fetch = async (url, init) => {
    requests.push({ url: String(url), headers: init?.headers })
    // Immediate body decoding makes flushing Vue/microtasks deterministic.
    return {
      ok: persisted, status: persisted ? 200 : 403,
      headers: new Headers(), blob: async () => new Blob(['png'], { type: 'image/png' }),
    } as Response
  }
  const answer = `![host image](${source})`
  const send = (response_type: string, content = '', done = false, data: Record<string, unknown> = {}) => {
    handler.processStreamChunk({ id: 'request', response_type, content, done, data })
  }
  return {
    message, loading, isReplying, currentAssistantMessageId, replies, turns, errors, img, requests, answer, send, revealed,
    shouldRenderAssistantMessage: handler.shouldRenderAssistantMessage,
    persist: () => { persisted = true },
    render: () => hydrateProtectedFileImages(root, access()),
    flush: async () => {
      await vue.nextTick()
      await vue.nextTick()
      await new Promise(resolve => setImmediate(resolve))
    },
  }
}

for (const mode of ['ordinary', 'quick-timeline', 'agent'] as const) {
  test(`${mode}: answer.done → persistence → complete retries the image exactly once`, async t => {
    const h = setup(t, mode)
    h.send('answer', h.answer, false, { event_id: 'answer' })
    await h.render() // Actual streaming render before authorization evidence is saved.
    assert.equal(h.requests.length, 1)
    h.send('answer', '', true, { event_id: 'answer', done: true })
    await h.flush() // Arbitrarily slow checkpoint/artifact collection can run here.
    assert.equal(h.message.is_completed, false)
    assert.equal(h.isReplying.value, true)
    assert.equal(h.currentAssistantMessageId.value, 'assistant')
    assert.equal(h.replies.length, 0)
    assert.equal(h.turns.length, 0)
    assert.equal(h.requests.length, 1, 'answer.done must not trigger the final retry')
    h.persist()
    h.send('complete', '', true, { final_content: h.answer, artifacts: [{ file_name: 'chart.png' }] })
    await h.flush()
    assert.match(h.img.src, /^blob:/)
    assert.equal(h.requests.length, 2, 'completion bypasses the earlier 403 cooldown')
    assert.equal(h.message.content, h.answer)
    assert.equal(h.message.is_completed, true)
    assert.equal(h.isReplying.value, false)
    assert.equal(h.replies.length, 1)
    assert.equal(h.turns.length, 1)
    assert.equal(h.message.artifacts[0].file_name, 'chart.png')
  })

  test(`${mode}: persistence failure preserves the streamed answer and timeline`, async t => {
    const h = setup(t, mode)
    h.send('answer', h.answer, false, { event_id: 'answer' })
    h.send('answer', '', true, { event_id: 'answer', done: true })
    const timeline = JSON.stringify(h.message.agentEventStream)
    h.send('error', 'Failed to save assistant message', true, { stage: 'message_persistence' })
    await h.flush()
    assert.equal(h.message.content, h.answer)
    assert.equal(JSON.stringify(h.message.agentEventStream), timeline)
    assert.equal(h.message.persistence_error, 'Failed to save assistant message')
    assert.equal(h.message.is_completed, true)
    assert.equal(h.isReplying.value, false)
    assert.deepEqual(h.errors, ['Failed to save assistant message'])
    assert.equal(h.turns.length, 0, 'unsaved output must not start follow-up requests')
    assert.equal(h.requests.length, 0, 'a persistence error must not trigger a completion retry')
  })
}

test('ordinary completion waits for the buffered typewriter before recovering images', async t => {
  const h = setup(t, 'ordinary')
  h.revealed.value = 0
  h.send('answer', h.answer)
  await h.render()
  h.send('answer', '', true)
  h.persist()
  h.send('complete', '', true, { final_content: h.answer })
  await h.flush()
  assert.equal(h.requests.length, 1)
  h.revealed.value = h.answer.length
  await h.flush()
  assert.equal(h.requests.length, 2)
  assert.match(h.img.src, /^blob:/)
})

test('corrected message IDs reauthorize images without requiring completion', async t => {
  const h = setup(t, 'ordinary')
  h.send('answer', h.answer)
  await h.render()
  h.persist()
  h.message.assistant_message_id = 'corrected'
  await h.flush()
  assert.equal(h.requests.length, 2)
  assert.ok(h.requests[1].url.startsWith('/api/v1/sessions/session/messages/corrected/files?'))
  assert.match(h.img.src, /^blob:/)
})

test('completion retries preserve the embed authentication plane', async t => {
  const h = setup(t, 'ordinary')
  setDefaultProtectedFileAccess({ mode: 'embed', channelId: 'channel', token: 'embed-token' })
  h.send('answer', h.answer)
  await h.render()
  h.send('answer', '', true)
  h.persist()
  h.send('complete', '', true, { final_content: h.answer })
  await h.flush()
  assert.equal(h.requests.length, 2)
  assert.ok(h.requests.every(request => request.url.startsWith('/api/v1/embed/channel/files?')))
  assert.deepEqual(h.requests[1].headers, { Authorization: 'Embed embed-token' })
  assert.match(h.img.src, /^blob:/)
})

test('history reload keeps a persisted failure terminal visible without a successful finish', async () => {
  const messagesList = vue.reactive<Record<string, unknown>[]>([])
  const handler = useChatStreamHandler({
    messagesList, loading: vue.ref(false), isReplying: vue.ref(false),
    currentAssistantMessageId: vue.ref(''), fullContent: vue.ref(''),
    isAgentStreamSession: () => true, scrollToBottom() {},
  })
  const terminal = {
    state: 'failed', code: 'deadline_exceeded', stage: 'agent_execution',
    stop_reason: 'retrieval_deadline', deadline_origin: 'retrieval_child',
    total_steps: 3, tool_calls: 2, usage_complete: false,
  }
  await handler.handleMsgList([
    { id: 'failed-row', role: 'assistant', request_id: 'request-1', content: '', is_completed: true,
      usage: null, execution_terminal: terminal },
  ])
  const row = messagesList[0]
  assert.equal(row.isAgentMode, true)
  assert.equal(row.hideContent, true)
  assert.equal(handler.shouldRenderAssistantMessage(row), true, 'a failed terminal row stays visible after reload')
  const failures = ((row.agentEventStream || []) as Array<Record<string, unknown>>).filter((e) => e.type === 'failure')
  assert.equal(failures.length, 1, 'history reload synthesizes one failure event')
  assert.equal((failures[0].terminal as Record<string, unknown>).code, 'deadline_exceeded')
  assert.equal((failures[0].terminal as Record<string, unknown>).usage_complete, false)
  assert.equal(
    ((row.agentEventStream || []) as Array<Record<string, unknown>>).some((e) => e.type === 'agent_complete'),
    false,
    'failed terminal must not become a successful completion event',
  )
})

test('SSE error with a failure terminal keeps the safe failure visible', async t => {
  const h = setup(t, 'agent')
  const terminal = {
    state: 'failed', code: 'access_denied', stage: 'agent_execution',
    stop_reason: 'access_denied', total_steps: 1, tool_calls: 0, usage_complete: true,
  }
  h.send('error', 'Knowledge access changed or source evidence is unavailable; please retry.', true, {
    stage: 'agent_execution', failure: terminal,
  })
  await h.flush()
  assert.equal(h.message.is_completed, true)
  assert.equal(h.message.failure, true)
  assert.equal(h.message.hideContent, true)
  assert.equal(h.message.isAgentMode, true)
  assert.equal(h.shouldRenderAssistantMessage(h.message), true, 'a live failed turn stays visible')
  assert.equal((h.message.execution_terminal as Record<string, unknown>).code, terminal.code)
  const failures = ((h.message.agentEventStream || []) as Array<Record<string, unknown>>).filter((e) => e.type === 'failure')
  assert.equal(failures.length, 1)
  assert.equal((failures[0].terminal as Record<string, unknown>).code, terminal.code)
  assert.equal(h.replies.length, 0)
  assert.equal(h.turns.length, 0)
  assert.equal(h.errors.length, 1)
})

test('SSE complete with a failure payload reports failure instead of success', async t => {
  const h = setup(t, 'agent')
  const terminal = {
    state: 'failed', code: 'deadline_exceeded', stage: 'agent_execution',
    stop_reason: 'retrieval_deadline', total_steps: 2, tool_calls: 1, usage_complete: true,
    usage: { prompt_tokens: 10, completion_tokens: 4, total_tokens: 14 },
  }
  h.send('complete', '', true, { failure: terminal, final_content: 'must be ignored' })
  await h.flush()
  assert.equal(h.message.is_completed, true)
  assert.equal(h.message.failure, true)
  assert.equal((h.message.execution_terminal as Record<string, unknown>).code, terminal.code)
  assert.equal(h.turns.length, 0, 'failed completion must not report a successful turn')
  assert.equal(h.replies.length, 0)
  assert.equal(h.errors.length, 1)
  const events = (h.message.agentEventStream || []) as Array<Record<string, unknown>>
  assert.equal(events.some((e) => e.type === 'failure'), true)
})

test('SSE stop with a failure payload keeps the cancellation terminal without success', async t => {
  const h = setup(t, 'agent')
  const terminal = {
    state: 'failed', code: 'cancelled', stage: 'agent_execution',
    stop_reason: 'parent_cancelled', deadline_origin: 'parent',
    total_steps: 1, tool_calls: 0, usage_complete: false,
  }
  h.send('stop', '', true, { failure: terminal, reason: 'user_requested' })
  await h.flush()
  assert.equal(h.message.is_completed, true)
  assert.equal(h.message.failure, true)
  assert.equal(h.shouldRenderAssistantMessage(h.message), true)
  assert.equal((h.message.execution_terminal as Record<string, unknown>).code, 'cancelled')
  const events = (h.message.agentEventStream || []) as Array<Record<string, unknown>>
  assert.equal(events.some((e) => e.type === 'stop'), true)
  assert.equal(events.some((e) => e.type === 'agent_complete'), false)
  assert.equal(h.turns.length, 0)
  assert.equal(h.replies.length, 0)
})

const stopWireFixture = JSON.parse(
  readFileSync(new URL('../../../testdata/w1-stop-wire.json', import.meta.url), 'utf8'),
) as { id: string; response_type: string; content: string; done: boolean; data: Record<string, unknown> }
const componentSource = readFileSync(
  new URL('../views/chat/components/AgentStreamDisplay.vue', import.meta.url), 'utf8')
const failureComputedSource = componentSource.slice(
  componentSource.indexOf('const failureTerminal = computed'),
  componentSource.indexOf('const streamingMermaidSvgCache ='),
)

function componentFailureTerminal(session: Record<string, unknown>) {
  const props = vue.reactive({ session })
  const eventStream = vue.computed(() => (session.agentEventStream as unknown[]) || [])
  return vm.runInNewContext(
    `${failureComputedSource};\n({ failureTerminal, failureUsageUnknown })`,
    { props, computed: vue.computed, eventStream },
  ) as { failureTerminal: { value: Record<string, unknown> | null }; failureUsageUnknown: { value: boolean } }
}

function showsSuccessfulFinishRow(session: Record<string, unknown>) {
  const terminal = componentFailureTerminal(session).failureTerminal.value
  return steering.isAssistantTurnComplete(session) && !terminal
}

test('real stop wire frame produced by the server handler shows failure, not the success finish row', async t => {
  const h = setup(t, 'agent')
  h.send('thinking', 'in progress', false, { event_id: 'think-1' })
  h.send(stopWireFixture.response_type, stopWireFixture.content, stopWireFixture.done, stopWireFixture.data)
  await h.flush()
  assert.equal(h.message.is_completed, true)
  assert.equal(h.message.failure, true)
  const terminal = h.message.execution_terminal as Record<string, unknown>
  assert.equal(terminal.code, 'cancelled')
  assert.equal(terminal.stop_reason, 'parent_cancelled')
  assert.equal(terminal.state, 'failed')
  const events = (h.message.agentEventStream || []) as Array<Record<string, unknown>>
  const stopEvents = events.filter((event) => event.type === 'stop')
  assert.equal(stopEvents.length, 1)
  assert.equal((stopEvents[0].terminal as Record<string, unknown>).code, 'cancelled')
  assert.equal(showsSuccessfulFinishRow(h.message), false, 'stopped partial turn must not show check-circle finish row')
  assert.equal(componentFailureTerminal(h.message).failureTerminal.value?.code, 'cancelled')
  assert.equal(h.turns.length, 0)
  assert.equal(h.replies.length, 0)
})

test('real stop wire frame with no steps shows the failure note without a success finish row', async t => {
  const h = setup(t, 'agent')
  h.send(stopWireFixture.response_type, stopWireFixture.content, stopWireFixture.done, stopWireFixture.data)
  await h.flush()
  assert.equal(h.message.failure, true)
  assert.equal((h.message.execution_terminal as Record<string, unknown>).code, 'cancelled')
  assert.equal(showsSuccessfulFinishRow(h.message), false)
})

test('legacy stop wire frame without failure stays compatible and is not presented as success', async t => {
  const h = setup(t, 'agent')
  h.send('thinking', 'in progress', false, { event_id: 'think-legacy' })
  h.send('stop', 'Generation stopped by user', true, { reason: 'user_requested' })
  await h.flush()
  assert.equal(h.message.is_completed, true)
  assert.equal(h.message.failure, true)
  assert.equal((h.message.execution_terminal as Record<string, unknown>).code, 'cancelled')
  const stopEvent = ((h.message.agentEventStream || []) as Array<Record<string, unknown>>)
    .find((event) => event.type === 'stop')
  assert.ok(stopEvent)
  assert.equal((stopEvent!.terminal as Record<string, unknown>).code, 'cancelled')
  assert.equal(showsSuccessfulFinishRow(h.message), false)
})

test('duplicate stop frames and a late error keep the first cancellation terminal once', async t => {
  const h = setup(t, 'agent')
  h.send('thinking', 'in progress', false, { event_id: 'think-dup' })
  h.send(stopWireFixture.response_type, stopWireFixture.content, stopWireFixture.done, stopWireFixture.data)
  h.send(stopWireFixture.response_type, stopWireFixture.content, stopWireFixture.done, stopWireFixture.data)
  h.send('error', 'late failure', true, {
    stage: 'agent_execution',
    failure: {
      state: 'failed', code: 'execution_error', stage: 'agent_execution',
      stop_reason: 'no_progress', total_steps: 2, tool_calls: 1, usage_complete: false,
    },
  })
  await h.flush()
  const events = (h.message.agentEventStream || []) as Array<Record<string, unknown>>
  assert.equal(events.filter((event) => event.type === 'stop').length, 1, 'duplicate stop frames keep one stop marker')
  const terminal = h.message.execution_terminal as Record<string, unknown>
  assert.equal(terminal.code, 'cancelled')
  assert.equal(terminal.stop_reason, 'parent_cancelled')
  assert.equal(showsSuccessfulFinishRow(h.message), false)
})

test('a successful completion still shows the finish row without a failure terminal', async t => {
  const h = setup(t, 'agent')
  h.send('thinking', 'completed thought', false, { event_id: 'think-success' })
  h.send('thinking', '', true, { event_id: 'think-success', done: true })
  h.send('answer', 'complete answer', false, { event_id: 'answer-1' })
  h.send('answer', '', true, { event_id: 'answer-1', done: true })
  h.persist()
  h.send('complete', '', true, { final_content: 'complete answer' })
  await h.flush()
  assert.equal(h.message.is_completed, true)
  assert.equal(h.message.execution_terminal, undefined)
  assert.equal(showsSuccessfulFinishRow(h.message), true)
})

test('reload of a persisted cancelled terminal keeps failure visible without the success finish row', async () => {
  const messagesList = vue.reactive<Record<string, unknown>[]>([])
  const handler = useChatStreamHandler({
    messagesList, loading: vue.ref(false), isReplying: vue.ref(false),
    currentAssistantMessageId: vue.ref(''), fullContent: vue.ref(''),
    isAgentStreamSession: () => true, scrollToBottom() {},
  })
  const terminal = {
    state: 'failed', code: 'cancelled', stage: 'agent_execution',
    stop_reason: 'parent_cancelled', deadline_origin: 'parent',
    total_steps: 1, tool_calls: 0, usage_complete: false,
  }
  await handler.handleMsgList([
    {
      id: 'stopped-row', role: 'assistant', request_id: 'request-stop', content: '',
      is_completed: true, usage: null, execution_terminal: terminal,
      agent_steps: [{ iteration: 1, reasoning_content: 'partial thought', tool_calls: [] }],
    },
  ])
  const row = messagesList[0]
  assert.equal(row.failure, true)
  assert.equal(handler.shouldRenderAssistantMessage(row), true)
  const stream = (row.agentEventStream || []) as Array<Record<string, unknown>>
  const stopEvent = stream.find((event) => event.type === 'stop')
  assert.ok(stopEvent, 'rebuilt history keeps the stop lifecycle marker')
  assert.equal((stopEvent!.terminal as Record<string, unknown>).code, 'cancelled')
  assert.equal(showsSuccessfulFinishRow(row), false)
})

const SAFE_FAILURE_KEYS: Record<string, string> = {
  coverage_timeout: 'chat.executionCoverageTimeout',
  access_denied: 'chat.executionAccessDenied',
  synthesis_failed: 'chat.executionSynthesisFailed',
  deadline_exceeded: 'chat.executionDeadlineExceeded',
  cancelled: 'chat.executionCancelled',
}

for (const [code, key] of Object.entries(SAFE_FAILURE_KEYS)) {
  test(`SSE error ${code} shows only its localized actionable hint, not raw error or other-code wording`, async t => {
    const h = setup(t, 'agent')
    const terminal = {
      state: 'failed', code, stage: 'agent_execution',
      stop_reason: 'raw-stop-reason from provider', total_steps: 2, tool_calls: 1, usage_complete: true,
    }
    h.send('error', 'raw provider failure: token=secret-detail', true, {
      stage: 'agent_execution', failure: terminal,
    })
    await h.flush()
    assert.equal(h.message.content, key)
    assert.deepEqual(h.errors, [key])
    assert.ok(!String(h.message.content).includes('secret-detail'))
    assert.ok(!String(h.message.content).includes('raw provider'))
    assert.equal((h.message.execution_terminal as Record<string, unknown>).code, code)
    assert.equal((h.message.execution_terminal as Record<string, unknown>).stop_reason, 'raw-stop-reason from provider')
    assert.equal(h.turns.length, 0)
    assert.equal(h.replies.length, 0)
  })
}

test('generic or unknown failure codes never infer permission or model failures from raw text', async t => {
  for (const [terminal, raw] of [
    [{ state: 'failed', code: 'execution_error', stage: 'final_answer' }, 'permission denied: model rejected'],
    [{ state: 'failed', code: 'unknown', stage: 'agent_execution' }, 'timeout: access_denied'],
    [{ state: 'failed', code: 'persistence_error', stage: 'message_persistence' }, 'forbidden'],
    [{ state: 'failed', stage: 'agent_execution' }, 'permission denied'],
  ] as const) {
    const h = setup(t, 'agent')
    h.send('error', raw, true, { stage: 'agent_execution', failure: terminal })
    await h.flush()
    assert.equal(h.message.content, 'chat.executionUnknownError', `code=${String(terminal.code)}`)
    assert.deepEqual(h.errors, ['chat.executionUnknownError'])
    assert.equal(h.message.failure, true)
  }
  const h = setup(t, 'agent')
  h.send('error', 'raw provider error text', true, { stage: 'agent_execution' })
  await h.flush()
  assert.equal(h.message.content, 'chat.executionUnknownError')
  assert.deepEqual(h.errors, ['chat.executionUnknownError'])
})

test('failure completion shows a safe localized error instead of raw content and ignores late success', async t => {
  const h = setup(t, 'agent')
  const terminal = {
    state: 'failed', code: 'synthesis_failed', stage: 'final_answer',
    stop_reason: 'synthesis_failed', total_steps: 1, tool_calls: 0, usage_complete: true,
  }
  h.send('complete', '', true, {
    failure: terminal, final_content: 'model raw permission denied answer', content: 'raw server text',
  })
  await h.flush()
  assert.deepEqual(h.errors, ['chat.executionSynthesisFailed'])
  assert.equal(h.message.failure, true)
  assert.equal(h.turns.length, 0)
  assert.equal(h.replies.length, 0)
  assert.ok(!String(h.message.content).includes('model raw permission denied'))
  assert.equal(h.message.hideContent, true)
})

test('failure terminal clears unverified references live and rejects late reference frames', async t => {
  const h = setup(t, 'agent')
  const refs = [{ id: 'chunk-secret', knowledge_id: 'doc-secret', knowledge_title: 'secret doc' }]
  h.send('references', '', false, { references: refs })
  await h.flush()
  assert.equal(h.message.knowledge_references.length, 1)
  h.send('error', 'raw error', true, {
    stage: 'agent_execution',
    failure: { state: 'failed', code: 'deadline_exceeded', stage: 'agent_execution', usage_complete: true },
  })
  await h.flush()
  assert.equal(h.message.knowledge_references.length, 0)
  h.send('references', '', false, { references: refs })
  await h.flush()
  assert.equal(h.message.knowledge_references.length, 0, 'late references cannot resurrect unverified sources')
  assert.equal(h.message.hideContent, true)
})

test('reload failure terminal hides references and never presents the persisted row as success', async () => {
  const messagesList = vue.reactive<Record<string, unknown>[]>([])
  const handler = useChatStreamHandler({
    messagesList, loading: vue.ref(false), isReplying: vue.ref(false),
    currentAssistantMessageId: vue.ref(''), fullContent: vue.ref(''),
    isAgentStreamSession: () => true, scrollToBottom() {},
  })
  const terminal = {
    state: 'failed', code: 'access_denied', stage: 'agent_execution',
    stop_reason: 'access_denied', total_steps: 1, tool_calls: 0, usage_complete: true,
  }
  await handler.handleMsgList([{
    id: 'failed-ref-row', role: 'assistant', request_id: 'request-ref', content: 'unverified answer',
    is_completed: true, usage: null, execution_terminal: terminal,
    knowledge_references: [{ id: 'chunk-C', knowledge_id: 'doc-C' }],
    agent_steps: [{ iteration: 1, reasoning_content: 'partial thought', tool_calls: [] }],
  }])
  const row = messagesList[0]
  assert.equal(row.isAgentMode, true)
  assert.equal(row.hideContent, true)
  assert.equal(row.failure, true)
  assert.ok(Array.isArray(row.knowledge_references))
  assert.equal(row.knowledge_references.length, 0)
  assert.equal(handler.shouldRenderAssistantMessage(row), true)
  assert.equal(showsSuccessfulFinishRow(row), false)
})

test('normal successful completion keeps references, answer content and success finish row', async t => {
  const h = setup(t, 'agent')
  const refs = [{ id: 'chunk-ok', knowledge_id: 'doc-ok' }]
  h.send('references', '', false, { references: refs })
  h.send('answer', 'verified final answer', false, { event_id: 'answer-ok' })
  h.send('answer', '', true, { event_id: 'answer-ok', done: true })
  h.persist()
  h.send('complete', '', true, { final_content: 'verified final answer', knowledge_references: refs })
  await h.flush()
  assert.equal(h.message.content, 'verified final answer')
  assert.equal(h.message.knowledge_references.length, 1)
  assert.equal(h.message.hideContent, undefined)
  assert.equal(h.message.execution_terminal, undefined)
  assert.equal(h.turns.length, 1)
  assert.equal(h.replies.length, 1)
  assert.equal(showsSuccessfulFinishRow(h.message), true)
})

test('reload of every supported terminal code stays non-success and preserves the persisted code', async () => {
  for (const code of ['coverage_timeout', 'access_denied', 'synthesis_failed', 'deadline_exceeded', 'cancelled']) {
    const messagesList = vue.reactive<Record<string, unknown>[]>([])
    const handler = useChatStreamHandler({
      messagesList, loading: vue.ref(false), isReplying: vue.ref(false),
      currentAssistantMessageId: vue.ref(''), fullContent: vue.ref(''),
      isAgentStreamSession: () => true, scrollToBottom() {},
    })
    await handler.handleMsgList([{
      id: `row-${code}`, role: 'assistant', request_id: `req-${code}`, content: '',
      is_completed: true, usage: null,
      execution_terminal: { state: 'failed', code, stage: 'agent_execution', usage_complete: true },
    }])
    const row = messagesList[0]
    assert.equal(handler.shouldRenderAssistantMessage(row), true, code)
    assert.equal(row.hideContent, true, code)
    assert.equal(row.failure, true, code)
    assert.equal(showsSuccessfulFinishRow(row), false, code)
    assert.equal((row.execution_terminal as Record<string, unknown>).code, code, code)
  }
})

test('cancelled history and live frames preserve partial-output notice semantics', async t => {
  const terminal = {
    state: 'failed', code: 'cancelled', stage: 'agent_execution',
    stop_reason: 'parent_cancelled', usage_complete: true,
  }
  const h = setup(t, 'agent')
  h.send('answer', 'partial visible output', false, { event_id: 'answer-partial' })
  h.send('stop', '', true, { failure: terminal, reason: 'user_requested' })
  await h.flush()
  assert.equal(h.message.is_completed, true)
  assert.equal(h.message.failure, true)
  assert.equal(h.message.truncated, undefined, 'stopped turn is not marked as the model output cap')
  const events = (h.message.agentEventStream || []) as Array<Record<string, unknown>>
  assert.equal(events.some((e) => e.type === 'answer' && e.content === 'partial visible output'), true)
  assert.equal(showsSuccessfulFinishRow(h.message), false)
  assert.equal(h.replies.length, 0)
  assert.equal(h.turns.length, 0)
})
