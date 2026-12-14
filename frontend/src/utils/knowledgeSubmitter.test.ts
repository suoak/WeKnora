import assert from 'node:assert/strict'
import test from 'node:test'
import { knowledgeSubmitterName, knowledgePersonSummary } from './knowledgeSubmitter'

test('uses only validated server attribution for current and historical uploads', () => {
  assert.equal(knowledgeSubmitterName({ submitter: { kind: 'user', name: 'Alice' } }, 'System sync'), 'Alice')
  assert.equal(knowledgeSubmitterName({ metadata: { submitter: { name: 'Bob' } } }, 'System sync'), '')
  assert.equal(knowledgeSubmitterName({ submitter: { kind: 'system_sync' } }, 'System sync'), '')
  assert.equal(knowledgeSubmitterName({}, 'System sync'), '')
  assert.equal(knowledgeSubmitterName({ submitter: { kind: 'unknown', name: 'invented' } }, 'System sync'), '')
  assert.equal(knowledgeSubmitterName({
    submitter: { kind: 'system_sync' }, metadata: { submitter: { name: 'wrong owner' } },
  }, 'System sync'), '')
  assert.equal(knowledgeSubmitterName({
    submitter: { kind: 'unknown' }, metadata: { submitter: { name: 'wrong owner' } },
  }, 'System sync'), '')
})

test('shows confirmed people with accurate roles and only confirmed sync triggers', () => {
  const original = { submitter: { kind: 'user', name: 'Original' } }
  assert.deepEqual(knowledgePersonSummary({ ...original, ingestion: { method: 'datasource_sync', trigger: 'manual',
    initiator: { kind: 'user', name: 'Actual' }, owner: { name: 'Owner' } } }),
    { name: 'Actual', role: 'submitter', sync: 'manual' })
  assert.deepEqual(knowledgePersonSummary({ ...original, ingestion: { method: 'datasource_sync', trigger: 'schedule',
    initiator: { kind: 'user', name: 'Must not trigger' }, owner: { name: 'Owner' } } }),
    { name: 'Original', role: 'submitter', sync: 'auto' })
  assert.deepEqual(knowledgePersonSummary({ ingestion: { trigger: 'schedule', owner: { name: 'Owner' } } }),
    { name: 'Owner', role: 'owner', sync: 'auto' })
  assert.deepEqual(knowledgePersonSummary({ ingestion: { trigger: 'unknown', historical_owner: { name: 'Historical' } } }),
    { name: 'Historical', role: 'owner', sync: undefined })
  assert.deepEqual(knowledgePersonSummary({ ingestion: { method: 'feishu_personal_oauth', trigger: 'system', authorized_user: { name: 'OAuth' } } }),
    { name: 'OAuth', role: 'authorizer', sync: undefined })
  assert.deepEqual(knowledgePersonSummary({ ...original, ingestion: { method: 'manual_upload', trigger: 'manual' } }),
    { name: 'Original', role: 'submitter', sync: undefined })
  assert.deepEqual(knowledgePersonSummary({ ingestion: { method: 'api_mcp', trigger: 'api',
    initiator: { kind: 'unknown', name: 'Tenant compatibility account' } }, metadata: { submitter: { name: 'Spoof' } } }),
    { name: '', role: 'submitter', sync: undefined })
  assert.equal(knowledgePersonSummary({ ...original, ingestion: { trigger: 'document_reparse' } }).name, 'Original')
  assert.equal(knowledgePersonSummary({ ...original, ingestion: { trigger: 'unknown', historical_owner: { name: 'Owner' } } }).name, 'Original')
})
