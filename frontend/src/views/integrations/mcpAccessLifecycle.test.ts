import assert from 'node:assert/strict'
import test from 'node:test'

import type { MCPAccessKey } from '../../api/mcpAccessKeys.ts'
import { createPayloadCapabilities } from '../../api/personalMcpCapabilities.ts'
import {
  credentialLifecycleActions,
  credentialMatchesStatusFilter,
  credentialToReconnectPayload,
  createReconnectAndReveal,
  getCredentialLifecycleState,
} from './mcpAccessLifecycle.ts'

const NOW = Date.parse('2026-09-22T00:00:00Z')

test('reconnect preserves explicit dynamic mode and never upgrades a historical credential', () => {
  const dynamic = credentialToReconnectPayload(credential({ personal_scope_mode: 'dynamic_all', tenant_scopes: [{ tenant_id: 11, kb_scope_mode: 'all', knowledge_bases: [] }], expires_at: undefined }), NOW)
  assert.equal(dynamic.personal_scope_mode, 'dynamic_all')
  const historical = credentialToReconnectPayload(credential({ expires_at: undefined }), NOW)
  assert.equal(historical.personal_scope_mode, undefined)
  assert.equal(historical.tenant_scopes[0].kb_scope_mode, 'selected')
})

function credential(overrides: Partial<MCPAccessKey> = {}): MCPAccessKey {
  return {
    id: 7,
    name: 'Jerry - WorkBuddy',
    scope_type: 'user_mcp',
    client_type: 'workbuddy',
    status: 'revoked',
    token_hint: 'aB3x',
    capabilities: ['retrieve', 'chat'],
    tenant_scopes: [{
      tenant_id: 11,
      kb_scope_mode: 'selected',
      knowledge_bases: [
        { knowledge_base_id: 'owned-1', source_type: 'owned' },
        { knowledge_base_id: 'shared-1', source_type: 'shared', kb_share_id: 'share-1' },
      ],
    }],
    revoked_at: '2026-09-20T00:00:00Z',
    last_used_at: '2026-09-19T00:00:00Z',
    created_at: '2026-08-01T00:00:00Z',
    updated_at: '2026-09-20T00:00:00Z',
    ...overrides,
  }
}

test('one lifecycle helper drives revoked, expired and active states and actions', () => {
  assert.equal(getCredentialLifecycleState(credential(), NOW), 'revoked')
  assert.equal(getCredentialLifecycleState(credential({ status: 'active', revoked_at: undefined, expires_at: '2026-09-21T00:00:00Z' }), NOW), 'expired')
  assert.equal(getCredentialLifecycleState(credential({ status: 'active', revoked_at: undefined, expires_at: '2026-10-01T00:00:00Z' }), NOW), 'active')
  assert.deepEqual(credentialLifecycleActions(credential()), ['reconnect'])
  assert.deepEqual(credentialLifecycleActions(credential({ status: 'expired', revoked_at: undefined })), ['edit', 'rotate', 'revoke'])
})

test('status filter does not misclassify expired credentials as disabled', () => {
  const expired = credential({ status: 'expired', revoked_at: undefined })
  assert.equal(credentialMatchesStatusFilter(expired, 'all'), true)
  assert.equal(credentialMatchesStatusFilter(expired, 'active'), false)
  assert.equal(credentialMatchesStatusFilter(expired, 'revoked'), false)
})

test('reconnect copies exact non-sensitive scope without credential identity or history', () => {
  const original = credential({ expires_at: '2026-10-01T00:00:00Z' })
  const payload = credentialToReconnectPayload(original, NOW)
  assert.deepEqual(payload, {
    name: 'Jerry - WorkBuddy',
    client_type: 'workbuddy',
    capabilities: ['retrieve', 'chat'],
    preserve_capabilities: true,
    tenant_scopes: original.tenant_scopes,
    expires_at_unix: Date.parse('2026-10-01T00:00:00Z') / 1000,
  })
  assert.notEqual(payload.tenant_scopes, original.tenant_scopes)
  assert.notEqual(payload.tenant_scopes[0].knowledge_bases, original.tenant_scopes[0].knowledge_bases)
  assert.equal('id' in payload, false)
  assert.equal('token_hint' in payload, false)
  assert.equal('revoked_at' in payload, false)
  assert.equal('last_used_at' in payload, false)
})

test('reconnect expiry follows create API semantics for never, future, expired and malformed/null', () => {
  const never = credential()
  const future = credential({ expires_at: '2026-10-01T00:00:00Z' })
  const expired = credential({ expires_at: '2026-09-01T00:00:00Z' })
  const malformed = credential({ expires_at: 'not-a-date' })
  const nullable = { ...credential(), expires_at: null }

  assert.deepEqual(credentialToReconnectPayload(never, NOW), {
    name: never.name,
    client_type: never.client_type,
    capabilities: never.capabilities,
    preserve_capabilities: true,
    tenant_scopes: never.tenant_scopes,
    never_expires: true,
  })
  assert.equal(credentialToReconnectPayload(future, NOW).expires_at_unix, Date.parse(future.expires_at!) / 1000)
  assert.equal('expires_at_unix' in credentialToReconnectPayload(expired, NOW), false)
  assert.equal('never_expires' in credentialToReconnectPayload(expired, NOW), false)
  assert.equal('expires_at_unix' in credentialToReconnectPayload(malformed, NOW), false)
  assert.equal('never_expires' in credentialToReconnectPayload(nullable, NOW), false)
})

test('revoked retrieve-only reconnect never regains add_content through create wrapper', () => {
  const payload = credentialToReconnectPayload(credential({
    capabilities: ['retrieve'],
    personal_scope_mode: 'fixed',
  }), NOW)
  assert.equal(payload.preserve_capabilities, true)
  const sent = createPayloadCapabilities(payload)
  assert.deepEqual(sent, ['retrieve'])
  assert.equal(sent.includes('add_content'), false)
  assert.equal(payload.preserve_capabilities, true)
})

test('nullable scopes stay invalid instead of being silently reduced to currently visible grants', () => {
  const payload = credentialToReconnectPayload({
    ...credential(),
    capabilities: null,
    tenant_scopes: null,
  }, NOW)
  assert.deepEqual(payload.capabilities, [])
  assert.deepEqual(payload.tenant_scopes, [])
})

test('reconnect reveals the one-time secret before reload and keeps it visible if reload fails', async () => {
  const events: string[] = []
  const source = credential({ token: 'new-secret' })
  await createReconnectAndReveal(
    credentialToReconnectPayload(source, NOW),
    async () => {
      events.push('create')
      return { success: true, data: source as MCPAccessKey & { token: string } }
    },
    result => {
      events.push(`reveal:${result.token}`)
    },
    async () => {
      events.push('reload')
      throw new Error('network unavailable')
    },
  )
  assert.deepEqual(events, ['create', 'reveal:new-secret', 'reload'])
})
