import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'
import test from 'node:test'
import vm from 'node:vm'
import { computed, reactive } from 'vue'
import { isAssistantTurnComplete } from '../../../utils/steerStreamFork.ts'

const here = dirname(fileURLToPath(import.meta.url))
const source = readFileSync(join(here, 'AgentStreamDisplay.vue'), 'utf8')

test('streamed responses do not mount a hidden Wiki drawer that steals composer focus', () => {
  assert.match(source, /<t-drawer v-if="wikiDrawerVisible" v-model:visible="wikiDrawerVisible"/)
})

test('steer seals animation while keeping the preceding timeline open without completion', () => {
  const stateBlock = source.slice(source.indexOf('const isConversationDone ='), source.indexOf('const streamingMermaidSvgCache ='))
  const collapseBlock = source.slice(source.indexOf('const shouldShowCollapsedSteps ='), source.indexOf('// Once the steps collapse'))
  const props = reactive({ ragMode: false, session: { steerForked: true, is_completed: true } })
  const state = vm.runInNewContext(`${stateBlock}\n${collapseBlock}\n({ isConversationDone, isSegmentDone, shouldShowCollapsedSteps })`, {
    props, computed, isAssistantTurnComplete, intermediateStepsCount: { value: 2 },
  })
  assert.equal(state.isSegmentDone.value, true)
  assert.equal(state.isConversationDone.value, false)
  assert.equal(state.shouldShowCollapsedSteps.value, false)
  props.session.steerForked = false
  assert.equal(state.isConversationDone.value, true)
  assert.equal(state.shouldShowCollapsedSteps.value, true)
})

test('agent steps use compact muted timeline styling', () => {
  assert.match(source, /--agent-step-text-size:\s*14px/)
  assert.match(source, /--agent-step-summary-size:\s*13px/)
  assert.match(source, /--agent-step-icon-color:\s*var\(--td-text-color-placeholder\)/)
  assert.match(source, /max-height:\s*none/)
  assert.match(source, /overflow-y:\s*visible/)
  assert.match(source, /\.tree-root \.action-name\s*\{[\s\S]*font-size:\s*(?:14px|var\(--app-text-base\))/)
  assert.match(source, /\.tree-child \.action-title-icon\s*\{[\s\S]*position:\s*absolute/)
  assert.match(source, /function maskIconStyle\(src: string, size = 18\)/)
  assert.match(source, /\.icon-mask\s*\{[\s\S]*background-color:\s*var\(--agent-step-icon-color\)/)
  assert.doesNotMatch(source, /\.action-title \.action-title-icon,\s*\n\s*\.icon-mask\s*\{/)
})

test('expanded agent step log keeps model thinking in the tool timeline', () => {
  assert.match(source, /visibleIntermediateEvents\s*=\s*computed\(\(\) => intermediateEvents\.value\)/)
  assert.match(source, /v-for="\(event, index\) in visibleIntermediateEvents"/)
})

test('streaming log renders reasoning alongside tool calls', () => {
  assert.match(source, /if \(!isConversationDone\.value\)\s*\{\s*return result;\s*\}/)
})

test('expanded model reasoning stays inline without a separate thinking title', () => {
  assert.match(source, /class="thinking-inline-content markdown-content"/)
  assert.match(source, /class="thinking-inline-markdown" v-html="renderMarkdownContent\(event\.content\)"/)
  assert.match(source, /event\.title && event\.content && isEventExpanded\(event\.event_id\)/)
  assert.match(source, /\.thinking-inline-title\s*\{[\s\S]*align-items:\s*flex-start/)
  assert.match(source, /\.thinking-inline-content\s*\{[\s\S]*margin-top:\s*0/)
  assert.doesNotMatch(source, /\.thinking-inline-title > \.action-title-icon/)
  assert.match(source, /\.tree-child \.thinking-event-card \.action-title\s*\{[\s\S]*position:\s*static/)
})

test('streaming tool log uses the same timeline structure', () => {
  assert.match(source, /'is-streaming-timeline': showStreamingTimeline/)
  assert.match(source, /'tree-child': isStreamingTimelineEvent\(event\)/)
  assert.match(source, /class="tree-child tree-child-last streaming-loading-node"/)
  assert.match(source, /chat-timeline-loading\.less/)
  assert.match(source, /lastStreamingTimelineEventIndex\s*=\s*computed/)
})

test('final done row uses an existing common translation key', () => {
  assert.match(source, /t\('common\.finish'\)/)
  assert.doesNotMatch(source, /\$t\('common\.done'\)/)
  assert.match(source, /'tree-child-last': !isSegmentDone && index === visibleIntermediateEvents\.length - 1/)
})

test('tool rows use line icon names instead of legacy asset masks', () => {
  assert.match(source, /getAgentToolIconName/)
  assert.match(source, /:name="getToolIconName\(event\.tool_name\)"/)
  assert.match(source, /wiki_search: 'agentEditor\.tools\.wikiSearch'/)
  assert.match(source, /wiki_read_page: 'agentEditor\.tools\.wikiReadPage'/)
  assert.match(source, /wiki_read_source_doc: 'agentStream\.tools\.wikiReadSourceDoc'/)
  assert.match(source, /list_sandbox_files: 'agentStream\.tools\.listSandboxFiles'/)
  assert.match(source, /read_sandbox_file: 'agentStream\.tools\.readSandboxFile'/)
  assert.match(source, /write_sandbox_file: 'agentStream\.tools\.writeSandboxFile'/)
  assert.match(source, /edit_sandbox_file: 'agentStream\.tools\.editSandboxFile'/)
  assert.match(source, /getReadSkillTarget/)
  assert.match(source, /tool_name === 'list_sandbox_files'/)
  assert.match(source, /toolName === 'get_document_content' \|\| toolName === 'wiki_read_source_doc'/)
  assert.doesNotMatch(source, /getToolIcon\(event\.tool_name\)/)
})

test('rag mode delegates pre-answer loading to pipeline and adds no row after answer starts', () => {
  assert.match(source, /if \(props\.ragMode \|\| hasAnswerStarted\.value\) return false/)
  assert.match(source, /v-if="displayEvents\.length > 0 \|\| showMemoryRow \|\| showAgentActivityIndicator"/)
  assert.doesNotMatch(source, /ChatActivityIndicator/)
})

test('rag mode keeps model thinking out of the answer stream component', () => {
  const displayEventsBlock = source.slice(
    source.indexOf('const displayEvents = computed'),
    source.indexOf('// Get unique key for event'),
  )
  assert.match(displayEventsBlock, /if \(props\.ragMode\)\s*\{[\s\S]*e\.type === 'answer'/)
  assert.doesNotMatch(
    displayEventsBlock,
    /attachment_parsing/,
  )
  assert.doesNotMatch(
    displayEventsBlock,
    /if \(props\.ragMode\)\s*\{[\s\S]*e\.type === 'answer' \|\| e\.type === 'thinking'/,
  )
})

test('only the collapsed root summary shows an expand chevron', () => {
  assert.match(source, /tree-root-summary[\s\S]*class="action-show-icon"/)
  assert.match(source, /showIntermediateSteps \? 'chevron-down' : 'chevron-right'/)
  assert.doesNotMatch(source, /isEventExpanded\(event\.tool_call_id\) \? 'chevron/)
  assert.doesNotMatch(source, /isEventExpanded\(event\.event_id\) \? 'chevron/)
})

// Recalled memory is one more thing the turn did before answering, so it rides
// the same timeline as the steps instead of sitting in a card above them. It has
// to travel into the collapsed tree with them, and appear exactly once.
test('recalled memory rides the agent timeline as its leading row', () => {
  const template = source.split('<script')[0]
  assert.equal((template.match(/<ChatMemoryStep/g) || []).length, 2)
  assert.match(template, /<div v-if="showIntermediateSteps" class="tree-children">\s*\n\s*<ChatMemoryStep/)
  assert.match(template, /<ChatMemoryStep\s*\n\s*v-if="showMemoryRow"/)
  assert.match(template, /<ChatMemoryStep[\s\S]*?:is-last="memoryIsLast"/)
  assert.match(source, /!props\.ragMode && hasMemory\.value && !shouldShowCollapsedSteps\.value/)
  assert.match(
    source,
    /const memoryIsLast = computed\([\s\S]*lastStreamingTimelineEventIndex\.value === -1/,
  )
})

test('pending tool rows do not render an extra axis dot', () => {
  assert.doesNotMatch(source, /&\.action-pending\s*\{[\s\S]*&::after/)
})

test('agent mode shows a native placeholder before answer whenever nothing is pending', () => {
  assert.match(source, /if \(isSegmentDone\.value\) return false/)
  assert.match(source, /return !hasPendingStreamingActivity\.value/)
  assert.match(source, /const hasPendingStreamingActivity = computed/)
  assert.match(source, /event\.thinking === true \|\| isThinkingActive\(event\.event_id\)/)
  assert.match(source, /event\.type === 'tool_approval_required' \|\| event\.type === 'mcp_oauth_required'/)
  assert.match(source, /class="action-card action-pending"/)
  assert.match(source, /t\('chat\.thinkingAlt'\)/)
  assert.match(source, /chat-timeline-loading\.less/)
})

test('failure terminal state suppresses the successful done row and marks unknown usage', () => {
  const failureBlock = source.slice(
    source.indexOf('const failureTerminal = computed'),
    source.indexOf('const streamingMermaidSvgCache ='),
  )
  const props = reactive({ session: { execution_terminal: { state: 'failed', usage_complete: false } } })
  const state = vm.runInNewContext(
    `${failureBlock};\n({ failureTerminal, failureUsageUnknown })`,
    { props, computed, eventStream: computed(() => props.session?.agentEventStream || []) },
  )
  assert.equal(state.failureTerminal.value.state, 'failed')
  assert.equal(state.failureUsageUnknown.value, true)
  props.session.execution_terminal.usage_complete = true
  assert.equal(state.failureUsageUnknown.value, false)
  props.session.execution_terminal = null
  props.session.agentEventStream = [{ type: 'failure', terminal: { state: 'failed', usage: { total_tokens: 9 } } }]
  assert.equal(state.failureTerminal.value.state, 'failed')
  assert.equal(state.failureUsageUnknown.value, false)
  assert.match(source, /v-if="isConversationDone && !failureTerminal" class="tree-child tree-child-last agent-step-done"/)
  assert.match(source, /v-if="failureTerminal" class="execution-failure-note" role="alert"/)
})

test('coverage_timeout failure shows an actionable timeout detail without the success row', () => {
  const failureBlock = source.slice(
    source.indexOf('const failureTerminal = computed'),
    source.indexOf('const streamingMermaidSvgCache ='),
  )
  const props = reactive({
    session: { execution_terminal: { state: 'failed', code: 'coverage_timeout', usage_complete: true } },
  })
  const state = vm.runInNewContext(
    `${failureBlock};\n({ failureTerminal, failureCoverageTimeout })`,
    { props, computed, eventStream: computed(() => props.session?.agentEventStream || []) },
  )
  assert.equal(state.failureTerminal.value.code, 'coverage_timeout')
  assert.equal(state.failureCoverageTimeout.value, true)
  assert.match(source, /v-if="failureCoverageTimeout" class="execution-failure-detail">\{\{ t\('chat\.executionCoverageTimeout'\) \}\}/)
  assert.match(source, /v-if="failureTerminal" class="execution-failure-note" role="alert"/)
  props.session.execution_terminal.code = 'access_denied'
  assert.equal(state.failureCoverageTimeout.value, false, 'other failure codes keep the generic detail')
})

test('all supported failure codes map to actionable details while generic or unknown codes fall back safely', () => {
  const failureBlock = source.slice(
    source.indexOf('const failureTerminal = computed'),
    source.indexOf('const streamingMermaidSvgCache ='),
  )
  const props = reactive({ session: { execution_terminal: { state: 'failed', code: 'coverage_timeout' } } })
  const state = vm.runInNewContext(
    `${failureBlock};\n({ failureDetailKey, failureCoverageTimeout })`,
    { props, computed, eventStream: computed(() => props.session?.agentEventStream || []) },
  )
  for (const code of ['coverage_timeout', 'access_denied', 'synthesis_failed', 'deadline_exceeded', 'cancelled']) {
    props.session.execution_terminal.code = code
    assert.equal(state.failureDetailKey.value, code)
  }
  assert.equal(state.failureCoverageTimeout.value, false)
  for (const code of ['execution_error', 'persistence_error', 'unknown', 'future_code', '', null]) {
    props.session.execution_terminal.code = code
    assert.equal(state.failureDetailKey.value, 'unknown')
    assert.equal(state.failureCoverageTimeout.value, false)
  }
  for (const [code, key] of [
    ['access_denied', 'chat.executionAccessDenied'],
    ['synthesis_failed', 'chat.executionSynthesisFailed'],
    ['deadline_exceeded', 'chat.executionDeadlineExceeded'],
    ['cancelled', 'chat.executionCancelled'],
  ]) {
    assert.match(source, new RegExp(`failureDetailKey === '${code}'[^>]*>\\{\\{ t\\('${key.replace('.', '\\.')}'\\) \\}\\}`))
  }
  assert.match(source, /v-else class="execution-failure-detail">\{\{ t\('chat\.executionUnknownError'\) \}\}/)
  assert.match(source, /v-if="failureTerminal" class="execution-failure-detail">\{\{ t\('chat\.executionFailedUnverified'\) \}\}/)
})

test('failure display retains the incomplete-output notice and hides verified references', () => {
  const template = source.split('<script')[0]
  const botmsg = readFileSync(join(here, 'botmsg.vue'), 'utf8')
  const embed = readFileSync(join(here, '../../embed/EmbedBotMessage.vue'), 'utf8')
  assert.match(template, /v-if="failureTerminal" class="execution-failure-note" role="alert"/)
  assert.match(template, /executionFailedUnverified/)
  assert.match(source, /if \(sessionHasFailureTerminal\(\)\) \{\s*return \[\];\s*\}/)
  assert.match(source, /isDisabled: sessionHasFailureTerminal/)
  assert.match(source, /canOpenToolReferences = \(event: any\): boolean => \{\s*if \(props\.session\?\.execution_terminal/)
  assert.match(source, /openToolReferences = \(event: any\): boolean => \{\s*if \(props\.session\?\.execution_terminal/)
  assert.match(botmsg, /getKnowledgeReferences: \(\) => hasFailureTerminal\(\) \? \[\] : props\.session\?\.knowledge_references/)
  assert.match(botmsg, /isDisabled: hasFailureTerminal/)
  assert.match(embed, /getKnowledgeReferences: \(\) => hasFailureTerminal\(\) \? \[\] : props\.session\?\.knowledge_references/)
  assert.match(embed, /isDisabled: hasFailureTerminal/)
  assert.match(botmsg, /hasFailureTerminal\(\) && target\?\.closest\?\.\('a\[href\], \.citation-kb, \.citation-web, \.citation-wiki'\)/)
  assert.match(embed, /const handleRootClick = \(event: Event\) => \{/)
})

test('successful turn without a failure terminal keeps the normal finish presentation', () => {
  const failureBlock = source.slice(
    source.indexOf('const failureTerminal = computed'),
    source.indexOf('const streamingMermaidSvgCache ='),
  )
  const props = reactive({ session: { is_completed: true, code: 'coverage_timeout' } })
  const state = vm.runInNewContext(
    `${failureBlock};\n({ failureTerminal, failureDetailKey })`,
    { props, computed, eventStream: computed(() => props.session?.agentEventStream || []) },
  )
  assert.equal(state.failureTerminal.value, null)
  assert.equal(state.failureDetailKey.value, 'unknown')
  assert.match(source, /v-if="isConversationDone && !failureTerminal" class="tree-child tree-child-last agent-step-done"/)
})



test('failed rows block citation navigation and reference drawers in every chat host', () => {
  const docInfo = readFileSync(join(here, 'docInfo.vue'), 'utf8')
  const botmsg = readFileSync(join(here, 'botmsg.vue'), 'utf8')
  const embed = readFileSync(join(here, '../../embed/EmbedBotMessage.vue'), 'utf8')
  const rag = readFileSync(join(here, 'RagPipelineProgress.vue'), 'utf8')
  assert.match(docInfo, /v-if="session\.knowledge_references && session\.knowledge_references\.length && !\(session\.execution_terminal && typeof session\.execution_terminal === 'object'\)"/)
  assert.match(botmsg, /<docInfo v-if="session\.knowledge_references\?\.length && !\(session\.execution_terminal && typeof session\.execution_terminal === 'object'\)"/)
  assert.match(embed, /<DocInfo v-if="session\?\.knowledge_references\?\.length && !\(session\?\.execution_terminal && typeof session\.execution_terminal === 'object'\)"/)
  assert.match(rag, /const referencesSuppressed = computed\(\s*\(\) => Boolean\(props\.session\?\.execution_terminal/)
  assert.match(rag, /const visibleReferences = computed\(\s*\(\) => \(referencesSuppressed\.value \? \[\] : props\.session\?\.knowledge_references \?\? \[\]\)/)
  assert.match(source, /if \(failureTerminal\.value && target\.closest\?\.\('\.citation-kb, \.citation-web, \.citation-wiki, a\[href\]'\)\)/)
})
