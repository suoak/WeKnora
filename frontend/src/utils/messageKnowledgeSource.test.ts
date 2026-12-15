import assert from 'node:assert/strict'
import test from 'node:test'
import { messageKnowledgeSourcePath } from './messageKnowledgeSource.ts'

test('source context encodes every selector within its message-bound route', () => {
  assert.equal(messageKnowledgeSourcePath({ sessionId: 's/1', messageId: 'm?2', knowledgeId: 'd#3' }),
    '/api/v1/sessions/s%2F1/messages/m%3F2/knowledge/d%233')
})

test('missing or traversal selectors never fall back to a tenant or KB route', () => {
  for (const field of ['sessionId', 'messageId', 'knowledgeId']) {
    for (const value of ['', ' ', '.', '..']) {
      assert.throws(() => messageKnowledgeSourcePath({ sessionId: 's', messageId: 'm', knowledgeId: 'd',
        [field]: value }), /source context/)
    }
  }
})
