import assert from 'node:assert/strict'
import test from 'node:test'
import {
  BUILTIN_WIKI_FIXER_ID,
  MAX_KNOWLEDGE_SCOPE_KNOWLEDGE_BASES,
  MAX_KNOWLEDGE_SCOPE_TENANTS,
  cloneKnowledgeScope,
  createDefaultWebKnowledgeScope,
  intersectCatalogKBsWithAgentBoundary,
  intersectFileSelection,
  intersectKnowledgeBaseSelection,
  intersectTagSelection,
  isLockedLegacyWebContext,
  normalizeActiveMemberships,
  parsePositiveTenantId,
  resolveCatalogWorkspacesForScope,
  resolveTargetTenantIdsForScope,
  resolveWebKnowledgeScopeForSubmission,
  validateKnowledgeScope,
  validateKnowledgeScopeAgainstMemberships,
  validateScopeKbFilterAgainstCatalog,
  type KnowledgeScope,
  type KnowledgeScopeCatalogWorkspace,
} from './knowledgeScope.ts'

test('validateKnowledgeScope treats null/undefined as explicit legacy and rejects invalid modes', () => {
  assert.deepEqual(validateKnowledgeScope(undefined), { valid: true, normalized: undefined })
  assert.deepEqual(validateKnowledgeScope(null), { valid: true, normalized: undefined })

  const emptyMode = validateKnowledgeScope({ mode: '' as never })
  assert.equal(emptyMode.valid, false)
  assert.equal(emptyMode.errorCode, 'invalid_mode')

  const bogusMode = validateKnowledgeScope({ mode: 'all' as never })
  assert.equal(bogusMode.valid, false)
  assert.equal(bogusMode.errorCode, 'invalid_mode')
})

test('validateKnowledgeScope enforces selected non-empty tenant_ids, zero IDs, and caps', () => {
  for (const ids of [undefined, []]) {
    const res = validateKnowledgeScope({ mode: 'selected', tenant_ids: ids })
    assert.equal(res.valid, false)
    assert.equal(res.errorCode, 'selected_empty')
  }

  assert.equal(
    validateKnowledgeScope({ mode: 'selected', tenant_ids: [1, 0] }).errorCode,
    'invalid_tenant_id',
  )
  assert.equal(
    validateKnowledgeScope({ mode: 'current_workspace', tenant_ids: [1] }).errorCode,
    'unexpected_tenant_ids',
  )
  assert.equal(
    validateKnowledgeScope({ mode: 'all_accessible_workspaces', tenant_ids: [1] }).errorCode,
    'unexpected_tenant_ids',
  )
  assert.equal(
    validateKnowledgeScope({ mode: 'current_workspace', knowledge_base_ids: [''] }).errorCode,
    'invalid_kb_id',
  )
  assert.equal(
    validateKnowledgeScope({ mode: 'current_workspace', knowledge_base_ids: [' kb-1'] }).errorCode,
    'invalid_kb_id',
  )

  const tooManyTenants = Array.from({ length: MAX_KNOWLEDGE_SCOPE_TENANTS + 1 }, () => 1)
  assert.equal(
    validateKnowledgeScope({ mode: 'selected', tenant_ids: tooManyTenants }).errorCode,
    'too_many_tenants',
  )

  const tooManyKBs = Array.from({ length: MAX_KNOWLEDGE_SCOPE_KNOWLEDGE_BASES + 1 }, () => 'kb-dup')
  assert.equal(
    validateKnowledgeScope({ mode: 'current_workspace', knowledge_base_ids: tooManyKBs }).errorCode,
    'too_many_kbs',
  )

  const ok = validateKnowledgeScope({
    mode: 'selected',
    tenant_ids: [2, 1, 2],
    knowledge_base_ids: ['kb-a', 'kb-b', 'kb-a'],
  })
  assert.equal(ok.valid, true)
  assert.deepEqual(ok.normalized, {
    mode: 'selected',
    tenant_ids: [2, 1],
    knowledge_base_ids: ['kb-a', 'kb-b'],
  })
})

test('cloneKnowledgeScope and default scope isolate array mutations', () => {
  const def = createDefaultWebKnowledgeScope()
  assert.equal(def.mode, 'all_accessible_workspaces')

  const original: KnowledgeScope = {
    mode: 'selected',
    tenant_ids: [1, 2],
    knowledge_base_ids: ['kb-1'],
  }
  const copy = cloneKnowledgeScope(original)!
  original.tenant_ids![0] = 99
  original.knowledge_base_ids![0] = 'kb-evil'
  assert.deepEqual(copy, {
    mode: 'selected',
    tenant_ids: [1, 2],
    knowledge_base_ids: ['kb-1'],
  })
})

test('catalog workspace filtering and mention intersections exclude non-member and out-of-scope resources', () => {
  const memberships = normalizeActiveMemberships([
    { tenant_id: 1, tenant_name: 'Space A', role: 'admin' },
    { tenant_id: 2, tenant_name: 'Space B', role: 'viewer' },
    { tenant_id: 0, tenant_name: 'Invalid', role: 'viewer' },
  ])
  assert.equal(memberships.length, 2)

  const catalog: KnowledgeScopeCatalogWorkspace[] = [
    {
      tenant_id: 1,
      tenant_name: 'Space A',
      knowledge_bases: [
        { id: 'kb-a1', name: 'KB A1', type: 'document', tenant_id: 1 },
        { id: 'kb-a2', name: 'KB A2', type: 'faq', tenant_id: 1 },
      ],
    },
    {
      tenant_id: 2,
      tenant_name: 'Space B',
      knowledge_bases: [{ id: 'kb-b1', name: 'KB B1', type: 'document', tenant_id: 2 }],
    },
    {
      tenant_id: 4,
      tenant_name: 'Space D Org/Public',
      knowledge_bases: [{ id: 'kb-d1', name: 'KB D1', type: 'document', tenant_id: 4 }],
    },
  ]

  const allScoped = resolveCatalogWorkspacesForScope(catalog, memberships, 1, {
    mode: 'all_accessible_workspaces',
  })
  assert.deepEqual(
    allScoped.map((w) => w.tenant_id),
    [1, 2],
    'non-member org/public workspace 4 must be excluded',
  )

  const selectedScoped = resolveCatalogWorkspacesForScope(catalog, memberships, 1, {
    mode: 'selected',
    tenant_ids: [2],
    knowledge_base_ids: ['kb-b1', 'kb-a1'],
  })
  assert.equal(selectedScoped.length, 1)
  assert.deepEqual(
    selectedScoped[0].knowledge_bases.map((k) => k.id),
    ['kb-b1'],
  )

  const allowed = new Set(['kb-b1'])
  assert.deepEqual(intersectKnowledgeBaseSelection(['kb-a1', 'kb-b1', 'kb-d1'], allowed), ['kb-b1'])
  assert.deepEqual(
    intersectTagSelection(
      [
        { id: 't1', kbId: 'kb-a1' },
        { id: 't2', kbId: 'kb-b1' },
      ],
      allowed,
    ),
    [{ id: 't2', kbId: 'kb-b1' }],
  )
  assert.deepEqual(
    intersectFileSelection(['f1', 'f2', 'f3'], { f1: 'kb-a1', f2: 'kb-b1' }, allowed),
    ['f2'],
  )
})

test('validateKnowledgeScopeAgainstMemberships fails closed without synthesized fallback or stale workspace drop', () => {
  const emptyCheck = validateKnowledgeScopeAgainstMemberships(
    { mode: 'current_workspace' },
    [],
    1,
  )
  assert.equal(emptyCheck.valid, false)
  assert.equal(emptyCheck.errorCode, 'no_active_memberships')
  assert.deepEqual(resolveTargetTenantIdsForScope({ mode: 'current_workspace' }, [], 1), [])

  const memberships = normalizeActiveMemberships([
    { tenant_id: 1, tenant_name: 'Space A', role: 'admin' },
    { tenant_id: 2, tenant_name: 'Space B', role: 'viewer' },
  ])

  const nonMemberCurrent = validateKnowledgeScopeAgainstMemberships(
    { mode: 'current_workspace' },
    memberships,
    99,
  )
  assert.equal(nonMemberCurrent.valid, false)
  assert.equal(nonMemberCurrent.errorCode, 'current_workspace_not_member')
  assert.deepEqual(resolveTargetTenantIdsForScope({ mode: 'current_workspace' }, memberships, 99), [])

  const staleMixedSelected: KnowledgeScope = { mode: 'selected', tenant_ids: [1, 99] }
  const staleCheck = validateKnowledgeScopeAgainstMemberships(staleMixedSelected, memberships, 1)
  assert.equal(staleCheck.valid, false)
  assert.equal(staleCheck.errorCode, 'unauthorized_workspace')
  assert.deepEqual(resolveTargetTenantIdsForScope(staleMixedSelected, memberships, 1), [])

  const catalog: KnowledgeScopeCatalogWorkspace[] = [
    { tenant_id: 1, tenant_name: 'Space A', knowledge_bases: [{ id: 'kb-a', name: 'A', type: 'document', tenant_id: 1 }] },
    { tenant_id: 2, tenant_name: 'Space B', knowledge_bases: [{ id: 'kb-b', name: 'B', type: 'document', tenant_id: 2 }] },
  ]
  assert.deepEqual(resolveCatalogWorkspacesForScope(catalog, memberships, 1, staleMixedSelected), [])
})

test('resolveWebKnowledgeScopeForSubmission preserves shared-agent scope and rejects unauthorized/stale workspaces', () => {
  const memberships = normalizeActiveMemberships([
    { tenant_id: 1, tenant_name: 'Space A', role: 'admin' },
    { tenant_id: 2, tenant_name: 'Space B', role: 'viewer' },
  ])

  assert.equal(parsePositiveTenantId('2'), 2)
  assert.equal(parsePositiveTenantId('0'), null)
  assert.equal(parsePositiveTenantId('2abc'), null)

  // Only Embed and locked embedded Wiki fixer retain excluded nil scope.
  assert.equal(isLockedLegacyWebContext(true, 'builtin-smart-reasoning'), true)
  assert.equal(isLockedLegacyWebContext(false, BUILTIN_WIKI_FIXER_ID), true)
  assert.equal(isLockedLegacyWebContext(false, 'builtin-smart-reasoning'), false)

  const embedRes = resolveWebKnowledgeScopeForSubmission({
    embeddedMode: true,
    agentId: 'builtin-quick-answer',
    sharedAgentSourceTenantId: '99',
    memberships,
    currentTenantId: 1,
  })
  assert.deepEqual(embedRes, { excluded: true, valid: true, scope: undefined })

  const fixerRes = resolveWebKnowledgeScopeForSubmission({
    embeddedMode: false,
    agentId: BUILTIN_WIKI_FIXER_ID,
    sharedAgentSourceTenantId: '99',
    memberships,
    currentTenantId: 1,
  })
  assert.deepEqual(fixerRes, { excluded: true, valid: true, scope: undefined })

  // Normal shared agent in active member workspace 2 submits selected:[2] even when store is default all.
  const validShared = resolveWebKnowledgeScopeForSubmission({
    embeddedMode: false,
    agentId: 'shared-agent-1',
    sharedAgentSourceTenantId: '2',
    storeScope: { mode: 'all_accessible_workspaces', knowledge_base_ids: ['kb-b1'] },
    memberships,
    currentTenantId: 1,
  })
  assert.deepEqual(validShared, {
    excluded: false,
    valid: true,
    scope: { mode: 'selected', tenant_ids: [2], knowledge_base_ids: ['kb-b1'] },
  })

  // Shared agent in non-member workspace 3 fails closed before send (no legacy nil fallback).
  const unauthorizedShared = resolveWebKnowledgeScopeForSubmission({
    embeddedMode: false,
    agentId: 'shared-agent-2',
    sharedAgentSourceTenantId: '3',
    storeScope: { mode: 'all_accessible_workspaces' },
    memberships,
    currentTenantId: 1,
  })
  assert.equal(unauthorizedShared.excluded, false)
  assert.equal(unauthorizedShared.valid, false)
  assert.equal(unauthorizedShared.errorCode, 'shared_agent_unauthorized_workspace')
  assert.equal(unauthorizedShared.scope, undefined)

  // Malformed source tenant ID fails closed instead of falling back to no-source-scope.
  const badSource = resolveWebKnowledgeScopeForSubmission({
    embeddedMode: false,
    agentId: 'shared-agent-2',
    sharedAgentSourceTenantId: 'not-a-number',
    memberships,
    currentTenantId: 1,
  })
  assert.equal(badSource.valid, false)
  assert.equal(badSource.errorCode, 'invalid_tenant_id')

  // Stale or mismatched explicit snapshot tenant IDs are rejected fail-closed.
  const staleSnap = resolveWebKnowledgeScopeForSubmission({
    embeddedMode: false,
    agentId: 'shared-agent-1',
    sharedAgentSourceTenantId: '2',
    explicitScope: { mode: 'selected', tenant_ids: [2, 999] },
    memberships,
    currentTenantId: 1,
  })
  assert.equal(staleSnap.valid, false)
  assert.equal(staleSnap.errorCode, 'unauthorized_workspace')

  const mismatchSnap = resolveWebKnowledgeScopeForSubmission({
    embeddedMode: false,
    agentId: 'shared-agent-1',
    sharedAgentSourceTenantId: '2',
    explicitScope: { mode: 'selected', tenant_ids: [1] },
    memberships,
    currentTenantId: 1,
  })
  assert.equal(mismatchSnap.valid, false)
  assert.equal(mismatchSnap.errorCode, 'shared_agent_scope_mismatch')
})

test('intersectCatalogKBsWithAgentBoundary and validateScopeKbFilterAgainstCatalog enforce agent KB bounds', () => {
  const kbs = [
    { id: 'kb-rag', name: 'RAG', type: 'document', tenant_id: 2, capabilities: { vector: true, keyword: true } },
    { id: 'kb-wiki', name: 'Wiki', type: 'document', tenant_id: 2, capabilities: { wiki: true } },
  ]
  assert.deepEqual(intersectCatalogKBsWithAgentBoundary(kbs, { kbSelectionMode: 'none' }), [])
  assert.deepEqual(
    intersectCatalogKBsWithAgentBoundary(kbs, { kbSelectionMode: 'selected', knowledgeBases: ['kb-wiki'] }).map((k) => k.id),
    ['kb-wiki'],
  )
  assert.deepEqual(
    intersectCatalogKBsWithAgentBoundary(kbs, {
      kbSelectionMode: 'all',
      isKbCompatible: (kb) => Boolean(kb.capabilities?.vector),
    }).map((k) => k.id),
    ['kb-rag'],
  )

  const kbCheckFail = validateScopeKbFilterAgainstCatalog(
    { mode: 'selected', tenant_ids: [2], knowledge_base_ids: ['kb-wiki'] },
    new Set(['kb-rag']),
  )
  assert.equal(kbCheckFail.valid, false)
  assert.equal(kbCheckFail.errorCode, 'unauthorized_kb')
})
