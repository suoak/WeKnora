import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import { classifyStreamConflict } from './streamConflict'
import { handleStreamConflict } from './streamConflictHandling'

const ACTIVE_TURN_BODY = '{"success":false,"error":{"code":1005,"message":"another turn is already running in this session","details":null}}'
const PENDING_EVIDENCE_BODY = '{"error":"Source evidence unavailable; retry the request"}'

function activeMeta(attemptKey = 'attempt-1') {
  return classifyStreamConflict({
    status: 409, method: 'POST', url: '/api/v1/agent-chat/session-1', bodyText: ACTIVE_TURN_BODY,
    requestId: 'req-1', attemptKey,
  })
}

function pendingMeta(attemptKey = 'attempt-1') {
  return classifyStreamConflict({
    status: 409, method: 'GET', url: '/api/v1/sessions/continue-stream/session-1', bodyText: PENDING_EVIDENCE_BODY,
    requestId: 'req-1', attemptKey,
  })
}

test('strict route anchors reject aliases, prefixes and extra path segments', () => {
  const pendingCases = [
    '/api/v1/sessions/continue-stream/s1/extra',
    '/prefix/api/v1/sessions/continue-stream/s1',
    '/api/v1/sessions/continue-stream/',
    'api/v1/sessions/continue-stream/s1',
  ]
  for (const url of pendingCases) {
    const meta = classifyStreamConflict({
      status: 409, method: 'GET', url, bodyText: PENDING_EVIDENCE_BODY, attemptKey: 'a',
    })
    assert.equal(meta?.kind, 'other', url)
  }
  // The real GET continue-stream URL carries message_id as a query string.
  const withQuery = classifyStreamConflict({
    status: 409, method: 'GET',
    url: '/api/v1/sessions/continue-stream/session-1?message_id=m1',
    bodyText: PENDING_EVIDENCE_BODY, attemptKey: 'a',
  })
  assert.equal(withQuery?.kind, 'scoped_evidence_pending')
  assert.equal(withQuery?.sessionId, 'session-1')
  const activeCases = [
    '/api/v1/agent-chat',
    '/api/v1/agent-chat/',
    '/api/v1/agent-chat/s1/extra',
    '/prefix/api/v1/agent-chat/s1',
    '/api/v1/embed/agent-chat/s1',
    '/api/v1/embed/ch-1/other-chat/s1',
  ]
  for (const url of activeCases) {
    const meta = classifyStreamConflict({
      status: 409, method: 'POST', url, bodyText: ACTIVE_TURN_BODY, attemptKey: 'a',
    })
    assert.equal(meta?.kind, 'other', url)
  }
})

test('matched notice requires the same attempt and active session', () => {
  const active = handleStreamConflict({
    meta: activeMeta('attempt-1'),
    activeSessionId: 'session-1',
    attempt: { attemptKey: 'attempt-1', sessionId: 'session-1' },
  })
  assert.deepEqual(active, {
    kind: 'active_turn',
    messageKey: 'input.messages.activeTurnRunning',
    requestId: 'req-1',
    sessionId: 'session-1',
  })

  const pending = handleStreamConflict({
    meta: pendingMeta('attempt-2'),
    activeSessionId: 'session-1',
    attempt: { attemptKey: 'attempt-2', sessionId: 'session-1' },
  })
  assert.deepEqual(pending, {
    kind: 'scoped_evidence_pending',
    messageKey: 'input.messages.scopedEvidencePending',
    requestId: 'req-1',
    sessionId: 'session-1',
  })
})

test('stale or cross-session metadata always falls back to generic handling', () => {
  const stale = [
    { meta: pendingMeta('old-attempt'), activeSessionId: 'session-1', attempt: { attemptKey: 'new-attempt', sessionId: 'session-1' } },
    { meta: pendingMeta('attempt-1'), activeSessionId: 'session-new', attempt: { attemptKey: 'attempt-1', sessionId: 'session-old' } },
    { meta: pendingMeta('attempt-1'), activeSessionId: 'session-1', attempt: null },
    { meta: activeMeta('attempt-1'), activeSessionId: 'session-2', attempt: { attemptKey: 'attempt-1', sessionId: 'session-1' } },
    { meta: activeMeta(''), activeSessionId: 'session-1', attempt: { attemptKey: '', sessionId: 'session-1' } },
    {
      meta: classifyStreamConflict({ status: 409, method: 'POST', url: '/api/v1/agent-chat/session-1', bodyText: '<html>409</html>' }),
      activeSessionId: 'session-1', attempt: { attemptKey: 'attempt-1', sessionId: 'session-1' },
    },
    { meta: null, activeSessionId: 'session-1', attempt: { attemptKey: 'attempt-1', sessionId: 'session-1' } },
  ]
  for (const input of stale) {
    assert.equal(handleStreamConflict(input), null, JSON.stringify(input))
  }
})

test('post conflict only matches the exact producer envelope and method', () => {
  const base = JSON.parse(ACTIVE_TURN_BODY) as Record<string, unknown>
  const variants = [
    { ...base, extra: 1 },
    { ...base, error: { ...(base.error as Record<string, unknown>), extra: 1 } },
    { ...base, details: 'leaked' },
    { success: false, error: { code: 1005, message: 'another turn is already running in this session', details: null }, methodExtra: true },
  ]
  for (const variant of variants) {
    const meta = classifyStreamConflict({
      status: 409, method: 'POST', url: '/api/v1/agent-chat/session-1',
      bodyText: JSON.stringify(variant), attemptKey: 'a',
    })
    assert.equal(meta?.kind, 'other', JSON.stringify(variant))
  }
  assert.equal(handleStreamConflict({
    meta: { kind: 'active_turn', status: 409, method: 'GET', path: '/api/v1/agent-chat/session-1', sessionId: 'session-1', attemptKey: 'a' },
    activeSessionId: 'session-1', attempt: { attemptKey: 'a', sessionId: 'session-1' },
  }), null)
  assert.equal(handleStreamConflict({
    meta: { kind: 'scoped_evidence_pending', status: 409, method: 'POST', path: '/api/v1/sessions/continue-stream/session-1', sessionId: 'session-1', attemptKey: 'a' },
    activeSessionId: 'session-1', attempt: { attemptKey: 'a', sessionId: 'session-1' },
  }), null)
})

test('handling is non-destructive and UI wiring has no row/draft/history mutation or retry', () => {
  const handlerSource = readFileSync(new URL('./streamConflictHandling.ts', import.meta.url), 'utf8')
  assert.doesNotMatch(handlerSource, /splice|prefill|_notSent|isDraftEmpty|showRefresh|refreshLabel|getMessageList|messagesList/)
  const chat = readFileSync(new URL('../views/chat/index.vue', import.meta.url), 'utf8')
  const embed = readFileSync(new URL('../composables/useEmbedChatSession.ts', import.meta.url), 'utf8')
  assert.doesNotMatch(chat, /refreshScopedPendingStatus|isDraftEmpty|_notSent/)
  assert.doesNotMatch(embed, /refreshScopedPendingStatus/)
  assert.match(chat, /class="chat-stream-conflict" role="status"/)
  assert.match(embed, /streamConflictNotice\.value = \{ \.\.\.notice, text: streamConflictMessage\(notice\.messageKey\) \}/)

  const chatConflictBlock = chat.slice(
    chat.indexOf('const notice = handleStreamConflict('),
    chat.indexOf('MessagePlugin.error(newError);', chat.indexOf('const notice = handleStreamConflict(')),
  )
  assert.ok(chatConflictBlock.length > 0)
  assert.doesNotMatch(chatConflictBlock, /splice|prefill|messagesList|startStream|sendMsg|getMessageList|fetch\(/)
  const embedConflictBlock = embed.slice(
    embed.indexOf('const notice = handleStreamConflict('),
    embed.indexOf('embedToast(newError)', embed.indexOf('const notice = handleStreamConflict(')),
  )
  assert.ok(embedConflictBlock.length > 0)
  assert.doesNotMatch(embedConflictBlock, /splice|prefill|messagesList|startStream|sendMsg|getMessageList|fetch\(/)
})
