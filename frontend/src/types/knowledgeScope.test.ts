import assert from 'node:assert/strict'
import test from 'node:test'
import {
  MAX_KNOWLEDGE_SCOPE_KNOWLEDGE_BASES,
  MAX_KNOWLEDGE_SCOPE_TENANTS,
  cloneKnowledgeScope,
  createDefaultWebKnowledgeScope,
  intersectFileSelection,
  intersectKnowledgeBaseSelection,
  intersectTagSelection,
  normalizeActiveMemberships,
  resolveCatalogWorkspacesForScope,
  resolveTargetTenantIdsForScope,
  validateKnowledgeScope,
  validateKnowledgeScopeAgainstMemberships,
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
