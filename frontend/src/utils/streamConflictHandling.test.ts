import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import { reactive } from 'vue'
import { classifyStreamConflict } from './streamConflict'
import { handleStreamConflict } from './streamConflictHandling'

const ACTIVE_TURN_BODY = '{"success":false,"error":{"code":1005,"message":"another turn is already running in this session","details":null}}'
const PENDING_EVIDENCE_BODY = '{"error":"Source evidence unavailable; retry the request"}'

function activeMeta(requestId = 'req-1') {
  return classifyStreamConflict({
    status: 409, method: 'POST', url: '/api/v1/agent-chat/session-1', bodyText: ACTIVE_TURN_BODY, requestId,
  })
}

function pendingMeta(requestId = 'req-1') {
  return classifyStreamConflict({
    status: 409, method: 'GET', url: '/api/v1/sessions/continue-stream/session-1', bodyText: PENDING_EVIDENCE_BODY, requestId,
  })
}

test('active-turn conflict restores exact optimistic row text when composer is empty', () => {
  const row = { role: 'user', content: 'question' }
  const list = reactive([{ role: 'assistant', content: 'older' }, row])
  const prefills: string[] = []
  const notice = handleStreamConflict({
    meta: activeMeta('req-1'),
    activeSessionId: 'session-1',
    pendingAttempt: { row, sessionId: 'session-1', requestId: 'req-1', content: 'question' },
    messagesList: list,
    inputField: { isDraftEmpty: () => true, prefill: (text) => prefills.push(text) },
  })
  assert.deepEqual(list, [{ role: 'assistant', content: 'older' }])
  assert.deepEqual(prefills, ['question'])
  assert.equal(notice?.kind, 'active_turn')
  assert.equal(notice?.showRefresh, false)
})

test('active-turn conflict keeps row marked not sent and preserves newer draft when composer is not empty', () => {
  const row = { role: 'user', content: 'question' }
  const list = [row]
  const prefills: string[] = []
  const notice = handleStreamConflict({
    meta: activeMeta('req-1'),
    activeSessionId: 'session-1',
    pendingAttempt: { row, sessionId: 'session-1', requestId: 'req-1', content: 'question' },
    messagesList: list,
    inputField: { isDraftEmpty: () => false, prefill: (text) => prefills.push(text) },
  })
  assert.equal(list.includes(row), true)
  assert.equal(row._notSent, true)
  assert.deepEqual(prefills, [])
  assert.equal(notice?.kind, 'active_turn')
})

test('active-turn conflict never removes mismatched request/session or other rows', () => {
  const row = { role: 'user', content: 'question' }
  const list = [row]
  for (const mismatch of [
    { requestId: 'req-other' },
    { sessionId: 'session-other' },
    { requestId: '' },
  ]) {
    const prefills: string[] = []
    const notice = handleStreamConflict({
      meta: activeMeta('req-1'),
      activeSessionId: 'session-1',
      pendingAttempt: { row, sessionId: 'session-1', requestId: 'req-1', content: 'question', ...mismatch },
      messagesList: list,
      inputField: { isDraftEmpty: () => true, prefill: (text) => prefills.push(text) },
    })
    assert.equal(notice, null)
    assert.equal(list.includes(row), true)
    assert.deepEqual(prefills, [])
  }
  assert.equal(row._notSent, undefined)
})

test('active-turn conflict keeps a rich optimistic row visible as not sent instead of dropping attachments', () => {
  const row = { role: 'user', content: 'question', images: [{ url: 'img' }] }
  const list = reactive([row])
  const prefills: string[] = []
  const notice = handleStreamConflict({
    meta: activeMeta('req-1'),
    activeSessionId: 'session-1',
    pendingAttempt: { row, sessionId: 'session-1', requestId: 'req-1', content: 'question' },
    messagesList: list,
    inputField: { isDraftEmpty: () => true, prefill: (text) => prefills.push(text) },
  })
  assert.equal(list.includes(row), true)
  assert.equal(row._notSent, true)
  assert.deepEqual(prefills, [])
  assert.equal(notice?.kind, 'active_turn')
})

test('evidence-pending conflict keeps rows untouched and offers explicit read-only refresh only', () => {
  const row = { role: 'user', content: 'question' }
  const list = [row]
  const notice = handleStreamConflict({
    meta: pendingMeta('req-1'),
    activeSessionId: 'session-1',
    pendingAttempt: null,
    messagesList: list,
    inputField: { isDraftEmpty: () => true, prefill: () => { throw new Error('must not prefill') } },
  })
  assert.equal(notice?.kind, 'scoped_evidence_pending')
  assert.equal(notice?.showRefresh, true)
  assert.equal(notice?.refreshLabelKey, 'common.refresh')
  assert.equal(list.includes(row), true)
})

test('unknown or missing conflict meta preserves generic error handling', () => {
  const row = { role: 'user', content: 'question' }
  const list = [row]
  const other = classifyStreamConflict({
    status: 409, method: 'POST', url: '/api/v1/agent-chat/session-1', bodyText: '<html>409</html>',
  })
  assert.equal(handleStreamConflict({
    meta: other, activeSessionId: 'session-1', pendingAttempt: null, messagesList: list,
  }), null)
  assert.equal(handleStreamConflict({
    meta: null, activeSessionId: 'session-1', pendingAttempt: null, messagesList: list,
  }), null)
})

test('chat and embed conflict wiring never auto-POSTs or retries a query', () => {
  const chat = readFileSync(new URL('../views/chat/index.vue', import.meta.url), 'utf8')
  const embed = readFileSync(new URL('../composables/useEmbedChatSession.ts', import.meta.url), 'utf8')
  const chatRefresh = chat.slice(chat.indexOf('const refreshScopedPendingStatus'), chat.indexOf('// Watch for stream errors'))
  const embedRefresh = embed.slice(embed.indexOf('const refreshScopedPendingStatus'), embed.indexOf('const handleStopGeneration'))
  assert.doesNotMatch(chatRefresh, /startStream|sendMsg|post\(/)
  assert.doesNotMatch(embedRefresh, /startStream|sendMsg|post\(/)
  assert.match(chat, /if \(applyStreamConflict\(conflict\.value\)\)/)
  assert.match(embed, /const notice = handleStreamConflict\(/)
})
