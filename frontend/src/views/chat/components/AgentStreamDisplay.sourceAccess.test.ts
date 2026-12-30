import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import vm from 'node:vm'
import ts from 'typescript'
import { messageKnowledgeSourcePath } from '../../../utils/messageKnowledgeSource.ts'

const agentSource = readFileSync(new URL('./AgentStreamDisplay.vue', import.meta.url), 'utf8').replaceAll('\r\n', '\n')
const chatSource = readFileSync(new URL('../index.vue', import.meta.url), 'utf8')
const ragSource = readFileSync(new URL('./RagPipelineProgress.vue', import.meta.url), 'utf8')
const documentSource = readFileSync(new URL('./docInfo.vue', import.meta.url), 'utf8')
const hostSource = readFileSync(new URL('./botmsg.vue', import.meta.url), 'utf8')
const block = (source: string, start: string, end: string) =>
  source.slice(source.indexOf(start), source.indexOf(end, source.indexOf(start)))

function evaluate(source: string, expose: string, context: Record<string, unknown>) {
  const js = ts.transpileModule(source + '\nglobalThis.entry = ' + expose, {
    compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.None },
  }).outputText
  vm.runInNewContext(js, context)
  return context.entry as (...args: any[]) => any
}

function evaluateExports(source: string, context: Record<string, unknown>, expose: string) {
  const js = ts.transpileModule(source + '\nglobalThis.entry = ' + expose + ';', {
    compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.None },
  }).outputText
  vm.runInNewContext(js, context)
  return context.entry as Record<string, any>
}

function toolReferenceTestContext(session: Record<string, unknown>) {
  const refs = [{ id: 'tool-C', knowledge_id: 'doc-C', knowledge_base_id: 'kb-C' }]
  const calls: any[] = []
  return {
    calls,
    context: {
      props: { sessionId: 'session-A', session: {
        id: 'request-id', assistant_message_id: 'persisted-assistant', knowledge_scope_bound: true,
        knowledge_references: refs, ...session,
      } },
      getToolReferenceItems: () => refs,
      referencesDrawer: { open: (o: any) => calls.push(['open', o]), toggle: (o: any) => calls.push(['toggle', o]) },
    } as Record<string, unknown>,
  }
}

for (const entry of ['citation', 'rag', 'document']) {
  test(`${entry} drawer keeps the persisted assistant and scoped source authorization`, () => {
    const refs = [{ id: 'chunk-C', knowledge_id: 'doc-C', knowledge_base_id: 'kb-C' }]
    let opened: any
    const context: Record<string, unknown> = {
      props: { sessionId: 'session-A', session: {
        id: 'request-id', assistant_message_id: 'persisted-assistant', knowledge_scope_bound: true,
        knowledge_references: refs,
      } },
      getReferencesForDrawer: () => refs,
      getToolReferenceItems: () => refs,
      referencesDrawer: { open: (options: any) => { opened = options }, toggle: (options: any) => { opened = options } },
    }
    const [source, name] = entry === 'citation'
      ? [block(agentSource, 'const openReferencesDrawer =', 'const cleanToolOutputContent ='), 'openReferencesDrawer']
      : entry === 'rag'
        ? [block(ragSource, 'function toggleReferencesDrawer()', 'function handleStepClick('), 'toggleReferencesDrawer']
        : [block(documentSource, 'const referBoxSwitch =', 'const toggleGroup ='), 'referBoxSwitch']
    const invoke = evaluate(source, name, context)
    invoke(entry === 'citation' ? { openSource: true } : { tool_call_id: 'tool-C' })
    assert.equal(opened.knowledgeScoped, true)
    assert.equal(opened.messageId, 'persisted-assistant')
    assert.equal(opened.sessionId, 'session-A')
    assert.equal(messageKnowledgeSourcePath({ ...opened, knowledgeId: refs[0].knowledge_id }),
      '/api/v1/sessions/session-A/messages/persisted-assistant/knowledge/doc-C')
  })
}

function toolReferenceBlock() {
  const source = agentSource.replaceAll('\r\n', '\n')
  const blockText = (start: string, end: string) => {
    const from = source.indexOf(start)
    const to = source.indexOf(end, from)
    assert.ok(from >= 0 && to > from, `missing source block ${start}`)
    return source.slice(from, to)
  }
  return blockText('const sessionHasFailureTerminal = () => {', 'const {\n  float: citationFloat,') +
    blockText('const canOpenToolReferences =', 'configureMarkedForChatMarkdown();') +
    blockText('const handleActionCardClick =', 'const isEventExpanded =')
}

test('tool drawer keeps the persisted assistant and scoped source authorization', () => {
  const { context, calls } = toolReferenceTestContext({})
  const { canOpenToolReferences, openToolReferences, handleActionCardClick } = evaluateExports(
    toolReferenceBlock(), context,
    '({ canOpenToolReferences, openToolReferences, handleActionCardClick })',
  )
  const eventObj = { tool_call_id: 'tool-C' }
  assert.equal(canOpenToolReferences(eventObj), true)
  assert.equal(openToolReferences(eventObj), true)
  assert.equal(calls.length, 1)
  handleActionCardClick(eventObj)
  assert.equal(calls.length, 2, 'normal click opens the tool reference drawer')
  assert.equal(calls[1][1].knowledgeScoped, true)
  assert.equal(calls[1][1].messageId, 'persisted-assistant')
  assert.equal(calls[1][1].sessionId, 'session-A')
  assert.equal(messageKnowledgeSourcePath({ ...calls[1][1], knowledgeId: 'doc-C' }),
    '/api/v1/sessions/session-A/messages/persisted-assistant/knowledge/doc-C')
})

for (const [name, session] of [
  ['agentEventStream failure only', { agentEventStream: [{ type: 'failure', terminal: { state: 'failed', code: 'access_denied' } }] }],
  ['agent_steps failure only', { agent_steps: [{ type: 'failure', terminal: { state: 'failed', code: 'coverage_timeout' } }] }],
] as const) {
  test(`tool drawer refuses ${name} on click and keyboard activation`, () => {
    const { context, calls } = toolReferenceTestContext(session)
    const { canOpenToolReferences, openToolReferences, handleActionCardClick } = evaluateExports(
      toolReferenceBlock(), context,
      '({ canOpenToolReferences, openToolReferences, handleActionCardClick })',
    )
    const eventObj = { tool_call_id: 'tool-C' }
    assert.equal(canOpenToolReferences(eventObj), false)
    assert.equal(openToolReferences(eventObj), false)
    assert.equal(calls.length, 0)
    handleActionCardClick(eventObj)
    handleActionCardClick({ ...eventObj, keyboard: true })
    assert.equal(calls.length, 0, 'click and Enter/Space handler must not open failed references')
  })
}

test('the message host supplies its session to quick-answer and document references', () => {
  for (const tag of hostSource.matchAll(/<(RagPipelineProgress|docInfo)\b[^>]*>/g)) {
    assert.match(tag[0], /:session-id="sessionId"/)
  }
})

test('scoped completed answers do not start a legacy suggestion request', async () => {
  let calls = 0
  const context: Record<string, unknown> = {
    resolveAssistantMessageId: (message: any) => message.id,
    session_id: { value: 'session-A' },
    ensureMessageSuggestions: async () => { calls++; return { data: { status: 'ready' } } },
    getMessageSuggestions: async () => { calls++; return { data: { status: 'ready' } } },
    console,
  }
  const invoke = evaluate(block(chatSource, 'const loadFollowUpSuggestions =', 'const recordSuggestionEvent ='),
    'loadFollowUpSuggestions', context)
  const scoped: any = { id: 'scoped', knowledge_scope_bound: true, suggestionLoading: true }
  await invoke(scoped, true)
  assert.equal(calls, 0)
  assert.equal(scoped.suggestionLoading, false)
  assert.equal(scoped.suggestionSet, null)
  const legacy: any = { id: 'legacy' }
  await invoke(legacy, true)
  assert.equal(calls, 1)
  assert.equal(legacy.suggestionSet.status, 'ready')
})
