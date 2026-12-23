import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import { assetMessagesEn, assetMessagesZh } from '../i18n/assetMessages.ts'
import { knowledgeAssetErrorMessage, knowledgeAssetErrorReason } from './knowledgeAssetErrors.ts'

const source = readFileSync(new URL('./knowledgeAssetErrors.ts', import.meta.url), 'utf8')
const reasonKey = (reason: string) => reason.split('_').map(part => part === 'kb' ? 'KB' : part.charAt(0).toUpperCase() + part.slice(1)).join('')

test('extracts fixed reasons from nested and flattened error envelopes', () => {
  assert.equal(knowledgeAssetErrorReason({ error: { details: { reason: 'organization_workspace' } } }), 'organization_workspace')
  assert.equal(knowledgeAssetErrorReason({ details: { reason: 'document_limit_exceeded' } }), 'document_limit_exceeded')
  assert.equal(knowledgeAssetErrorReason({ response: { data: { error: { details: { reason: 'restore_window_denied' } } } } }), 'restore_window_denied')
})

test('maps every fixed backend reason to localized friendly text without technical approval text', () => {
  const reasons = [
    'not_personal_home', 'not_sole_personal_owner', 'ambiguous_home_ownership', 'not_kb_creator',
    'other_private_owner', 'unsupported_kb_type', 'organization_workspace', 'shared_kb_or_agent',
    'published_or_policy_bound', 'managed_or_protected_source', 'core_protected_or_other_owner',
    'document_limit_exceeded', 'deleting_in_progress', 'lifecycle_conflict', 'document_not_recoverable', 'embedding_model_unavailable', 'restore_window_denied',
    'restoring_incomplete', 'incomplete_manifest', 'rebuild_required', 'conflict', 'protected_container',
    'document_batch_restricted', 'clear_contents_unavailable',
  ]
  for (const messages of [assetMessagesEn, assetMessagesZh]) {
    for (const reason of reasons) {
      const key = reasonKey(reason)
      const value = (messages as Record<string, string>)[`personalReason${key}`]
      assert.equal(typeof value, 'string', `personalReason${key} must be localized`)
      assert.ok(!value.includes('error code'), `personalReason${key} leaks technical code text`)
      assert.ok(!/approval/i.test(value) && !/审批/.test(value), `personalReason${key} must not fabricate approvals`)
    }
  }
  for (const reason of reasons) {
    const pascal = reasonKey(reason)
    assert.ok(source.includes(`case '${reason}': return t('assets.personalReason${pascal}'`), `${reason} must be mapped`)
  }
  const err = { error: { details: { reason: 'document_limit_exceeded' } }, message: 'error code: 1005' }
  const en = knowledgeAssetErrorMessage(err, 'fallback', key => (assetMessagesEn as Record<string, string>)[key.replace('assets.', '')])
  const zh = knowledgeAssetErrorMessage(err, 'fallback', key => (assetMessagesZh as Record<string, string>)[key.replace('assets.', '')])
  assert.match(en, /200 documents/)
  assert.match(zh, /200 份文档/)
  assert.equal(knowledgeAssetErrorMessage({ message: 'friendly fallback' }, 'fallback', key => (assetMessagesEn as Record<string, string>)[key]), 'friendly fallback')
})
