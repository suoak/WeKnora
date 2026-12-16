import assert from 'node:assert/strict'
import { after, before, test } from 'node:test'
import { readFileSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'
import { createServer, type ViteDevServer } from 'vite'

let server: ViteDevServer
let prepareWebKnowledgeScopeForAction: typeof import('./webKnowledgeScopeSubmission').prepareWebKnowledgeScopeForAction
let resolveWebScopeKnowledgeBaseLoadMode: typeof import('./webKnowledgeScopeSubmission').resolveWebScopeKnowledgeBaseLoadMode
let resolveWebScopeMentionLoadMode: typeof import('./webKnowledgeScopeSubmission').resolveWebScopeMentionLoadMode
let snapshotWebKnowledgeScopeForNavigation: typeof import('./webKnowledgeScopeSubmission').snapshotWebKnowledgeScopeForNavigation
let restoreWebKnowledgeScopeForNavigation: typeof import('./webKnowledgeScopeSubmission').restoreWebKnowledgeScopeForNavigation
let BUILTIN_WIKI_FIXER_ID: string

before(async () => {
  server = await createServer({
    configFile: false,
    optimizeDeps: { noDiscovery: true, entries: [] },
    resolve: {
      alias: [
        { find: '@', replacement: fileURLToPath(new URL('..', import.meta.url)) },
      ],
    },
    server: { middlewareMode: true, hmr: false },
    appType: 'custom',
  })
  ;({
    prepareWebKnowledgeScopeForAction,
    resolveWebScopeKnowledgeBaseLoadMode,
    resolveWebScopeMentionLoadMode,
    snapshotWebKnowledgeScopeForNavigation,
    restoreWebKnowledgeScopeForNavigation,
  } = await server.ssrLoadModule('/src/utils/webKnowledgeScopeSubmission.ts'))
  ;({ BUILTIN_WIKI_FIXER_ID } = await server.ssrLoadModule('/src/types/knowledgeScope.ts'))
})

after(async () => {
  await server?.close()
})

test('disabled server rollout keeps new chat legacy and never drops explicit user or session scopes', async () => {
  const base = {
    storeScope: { mode: 'all_accessible_workspaces' as const },
    rawMemberships: () => [{ tenant_id: 1, tenant_name: 'Space A', role: 'admin' }],
    currentTenantId: 1,
    scopedRetrievalEnabled: () => false,
    catalogStatus: () => 'ready' as const,
    catalogWorkspaces: () => [],
    ensureCatalogLoaded: async () => {},
  }
  const legacy = await prepareWebKnowledgeScopeForAction(base)
  assert.equal(legacy.ok, true)
  if (legacy.ok) {
    assert.equal(legacy.excluded, true)
    assert.equal(legacy.scope, undefined)
    assert.equal(legacy.allowedKbIds, null)
  }
  for (const extra of [
    { storeScopeExplicit: true },
    { explicitScope: { mode: 'current_workspace' as const } },
    { explicitScope: { mode: 'selected' as const, tenant_ids: [1] } },
  ]) {
    const blocked = await prepareWebKnowledgeScopeForAction({ ...base, ...extra })
    assert.equal(blocked.ok, false, 'an explicit scope cannot become a legacy nil request')
  }
  const catalogError = await prepareWebKnowledgeScopeForAction({ ...base, catalogStatus: () => 'error' })
  assert.equal(catalogError.ok, false)
  const legacySharedAgent = await prepareWebKnowledgeScopeForAction({
    ...base, agentId: 'shared-agent', sharedAgentSourceTenantId: '2',
  })
  assert.equal(legacySharedAgent.ok, true, 'disabled rollout retains legacy server authorization for shared agents')
  if (legacySharedAgent.ok) assert.equal(legacySharedAgent.scope, undefined)
  const enabledScope = await prepareWebKnowledgeScopeForAction({
    ...base, scopedRetrievalEnabled: () => true,
    catalogWorkspaces: () => [{ tenant_id: 1, tenant_name: 'Space A', knowledge_bases: [] }],
  })
  assert.equal(enabledScope.ok, true)
  if (enabledScope.ok) {
    assert.equal(enabledScope.excluded, false)
    assert.deepEqual(enabledScope.scope, { mode: 'all_accessible_workspaces' })
  }
})

test('shared agent Web submission preserves knowledge_scope and intersects member catalog with agent boundaries', async () => {
  let catalogCalls = 0
  const memberships = [
    { tenant_id: 1, tenant_name: 'Space A', role: 'admin' },
    { tenant_id: 2, tenant_name: 'Space B', role: 'viewer' },
  ]
  const catalogWorkspaces = [
    {
      tenant_id: 1,
      tenant_name: 'Space A',
      knowledge_bases: [
        { id: 'kb-a1', name: 'A1', type: 'document', tenant_id: 1, capabilities: { vector: true, keyword: true } },
      ],
    },
    {
      tenant_id: 2,
      tenant_name: 'Space B',
      knowledge_bases: [
        { id: 'kb-b-rag', name: 'B RAG', type: 'document', tenant_id: 2, capabilities: { vector: true, keyword: true } },
        { id: 'kb-b-wiki', name: 'B Wiki', type: 'document', tenant_id: 2, capabilities: { wiki: true } },
        { id: 'kb-b-other', name: 'B Other', type: 'document', tenant_id: 2, capabilities: { vector: true } },
      ],
    },
  ]

  // Shared agent in workspace 2 with kb_selection_mode='selected' allows only kb-b-rag, never Space A or kb-b-other.
  const selectedAgentRes = await prepareWebKnowledgeScopeForAction({
    embeddedMode: false,
    agentId: 'shared-1',
    sharedAgentSourceTenantId: '2',
    agentConfig: {
      agent_mode: 'smart-reasoning',
      kb_selection_mode: 'selected',
      knowledge_bases: ['kb-b-rag', 'kb-outside-member'],
      allowed_tools: ['knowledge_search'],
    },
    storeScope: { mode: 'all_accessible_workspaces' },
    rawMemberships: () => memberships,
    currentTenantId: 1,
    catalogStatus: () => 'ready',
    catalogWorkspaces: () => catalogWorkspaces,
    ensureCatalogLoaded: async () => { catalogCalls++ },
  })
  assert.equal(selectedAgentRes.ok, true)
  if (selectedAgentRes.ok && !selectedAgentRes.excluded) {
    assert.deepEqual(selectedAgentRes.scope, { mode: 'selected', tenant_ids: [2] })
    assert.deepEqual([...selectedAgentRes.allowedKbIds], ['kb-b-rag'])
  }

  // Shared agent with kb_selection_mode='all' filters by tool capability compatibility (no wiki-only KB for RAG agent).
  const allAgentRes = await prepareWebKnowledgeScopeForAction({
    embeddedMode: false,
    agentId: 'shared-2',
    sharedAgentSourceTenantId: '2',
    agentConfig: {
      agent_mode: 'smart-reasoning',
      kb_selection_mode: 'all',
      allowed_tools: ['knowledge_search'],
    },
    storeScope: { mode: 'selected', tenant_ids: [2] },
    rawMemberships: () => memberships,
    currentTenantId: 1,
    catalogStatus: () => 'ready',
    catalogWorkspaces: () => catalogWorkspaces,
    ensureCatalogLoaded: async () => { catalogCalls++ },
  })
  assert.equal(allAgentRes.ok, true)
  if (allAgentRes.ok && !allAgentRes.excluded) {
    assert.deepEqual(allAgentRes.scope, { mode: 'selected', tenant_ids: [2] })
    assert.deepEqual([...allAgentRes.allowedKbIds], ['kb-b-rag', 'kb-b-other'])
  }
  assert.equal(catalogCalls, 0)
})

test('unauthorized shared source workspace and stale member IDs block before send without catalog expansion', async () => {
  let catalogFetches = 0
  const memberships = [
    { tenant_id: 1, tenant_name: 'Space A', role: 'admin' },
    { tenant_id: 2, tenant_name: 'Space B', role: 'viewer' },
  ]

  // Shared agent from non-member tenant 3 must block before calling ensureCatalogLoaded.
  const nonMemberShared = await prepareWebKnowledgeScopeForAction({
    embeddedMode: false,
    agentId: 'shared-nonmember',
    sharedAgentSourceTenantId: '3',
    agentConfig: { kb_selection_mode: 'all', agent_mode: 'smart-reasoning' },
    storeScope: { mode: 'all_accessible_workspaces' },
    rawMemberships: () => memberships,
    currentTenantId: 1,
    catalogStatus: () => 'idle',
    catalogWorkspaces: () => [],
    ensureCatalogLoaded: async () => { catalogFetches++ },
  })
  assert.equal(nonMemberShared.ok, false)
  if (!nonMemberShared.ok) {
    assert.equal(nonMemberShared.errorCode, 'shared_agent_unauthorized_workspace')
  }
  assert.equal(catalogFetches, 0, 'must not expand catalog or metadata on unauthorized shared workspace')

  // Stale/outside member IDs on send/steer/retry fail closed instead of dropping to remaining spaces.
  const staleRes = await prepareWebKnowledgeScopeForAction({
    embeddedMode: false,
    agentId: 'builtin-smart-reasoning',
    explicitScope: { mode: 'selected', tenant_ids: [1, 99] },
    rawMemberships: () => memberships,
    currentTenantId: 1,
    catalogStatus: () => 'idle',
    catalogWorkspaces: () => [],
    ensureCatalogLoaded: async () => { catalogFetches++ },
  })
  assert.equal(staleRes.ok, false)
  if (!staleRes.ok) {
    assert.equal(staleRes.errorCode, 'unauthorized_workspace')
  }
  assert.equal(catalogFetches, 0)

  // Filtering a KB outside the shared agent's boundary fails closed.
  const outKbRes = await prepareWebKnowledgeScopeForAction({
    embeddedMode: false,
    agentId: 'shared-1',
    sharedAgentSourceTenantId: '2',
    agentConfig: { kb_selection_mode: 'selected', knowledge_bases: ['kb-b-rag'], agent_mode: 'smart-reasoning', allowed_tools: ['knowledge_search'] },
    explicitScope: { mode: 'selected', tenant_ids: [2], knowledge_base_ids: ['kb-b-other'] },
    rawMemberships: () => memberships,
    currentTenantId: 1,
    catalogStatus: () => 'ready',
    catalogWorkspaces: () => [
      { tenant_id: 2, tenant_name: 'Space B', knowledge_bases: [{ id: 'kb-b-rag', name: 'RAG', type: 'document', tenant_id: 2, capabilities: { vector: true } }, { id: 'kb-b-other', name: 'Other', type: 'document', tenant_id: 2, capabilities: { vector: true } }] },
    ],
    ensureCatalogLoaded: async () => {},
  })
  assert.equal(outKbRes.ok, false)
  if (!outKbRes.ok) {
    assert.equal(outKbRes.errorCode, 'unauthorized_kb')
  }
})

test('Embed and locked embedded Wiki fixer retain nil scope without touching catalog', async () => {
  let catalogFetches = 0
  let authFetches = 0
  for (const ctx of [
    { embeddedMode: true, agentId: 'builtin-quick-answer' },
    { embeddedMode: true, agentId: BUILTIN_WIKI_FIXER_ID },
    { embeddedMode: false, agentId: BUILTIN_WIKI_FIXER_ID },
  ]) {
    const res = await prepareWebKnowledgeScopeForAction({
      embeddedMode: ctx.embeddedMode,
      agentId: ctx.agentId,
      sharedAgentSourceTenantId: '99',
      rawMemberships: () => [],
      ensureAuthMe: async () => { authFetches++ },
      currentTenantId: 0,
      catalogStatus: () => 'idle',
      catalogWorkspaces: () => [],
      ensureCatalogLoaded: async () => { catalogFetches++ },
    })
    assert.equal(res.ok, true)
    assert.equal(res.excluded, true)
    assert.equal(res.scope, undefined)
  }
  assert.equal(catalogFetches, 0)
  assert.equal(authFetches, 0)
})

test('chat/creatChat/Input-field preserve knowledge_scope for shared agents and never drop to legacy nil', () => {
  const here = dirname(fileURLToPath(import.meta.url))
  const readSrc = (rel: string) => readFileSync(join(here, '..', rel), 'utf8')
  const chatSrc = readSrc('views/chat/index.vue')
  const creatChatSrc = readSrc('views/creatChat/creatChat.vue')
  const inputSrc = readSrc('components/Input-field.vue')

  assert.doesNotMatch(chatSrc, /if\s*\(\s*!props\.embeddedMode\s*&&\s*!selectedAgentSourceTenantId\s*\)/)
  assert.doesNotMatch(creatChatSrc, /if\s*\(\s*!isSharedAgent\s*\)/)
  assert.doesNotMatch(chatSrc, /if\s*\(\s*props\.embeddedMode\s*\|\|\s*isSharedAgent\s*\|\|\s*!sourceScope\s*\)/)
  assert.match(chatSrc, /prepareWebKnowledgeScopeForAction/)
  assert.match(creatChatSrc, /prepareWebKnowledgeScopeForAction/)
  assert.match(inputSrc, /prepareWebKnowledgeScopeForAction/)
  assert.match(inputSrc, /const useStrictWebScope = computed\([\s\S]*!isExcludedLegacyScope\.value &&[\s\S]*scopeCatalogStore\.scopedRetrievalEnabled/)
})

test('B2 post-await scope load helpers choose legacy after a false transition and stop on catalog error', async () => {
  let strict = true
  const events: string[] = []
  const status = { value: 'idle' as 'idle' | 'ready' | 'error' | 'loading' }

  const recheckAfterAwait = await resolveWebScopeKnowledgeBaseLoadMode({
    isStrictNow: () => strict,
    isSharedAgent: false,
    scopeValid: () => true,
    catalogStatus: () => status.value,
    ensureCatalogLoaded: async () => {
      events.push('catalog:start')
      await Promise.resolve()
      // The server response flips rollout off while the caller is awaiting.
      strict = false
      status.value = 'ready'
      events.push('catalog:false')
    },
  })
  assert.equal(recheckAfterAwait, 'legacy')
  assert.deepEqual(events, ['catalog:start', 'catalog:false'])

  // Still strict on catalog error must stop fail-closed, never fall through to legacy.
  strict = true
  status.value = 'error'
  const stopped = await resolveWebScopeKnowledgeBaseLoadMode({
    isStrictNow: () => strict,
    isSharedAgent: false,
    scopeValid: () => true,
    catalogStatus: () => status.value,
    ensureCatalogLoaded: async () => { status.value = 'error' },
  })
  assert.equal(stopped, 'stop')

  // Still strict with ready+true keeps the strict catalog intersection path.
  strict = true
  status.value = 'ready'
  const strictMode = await resolveWebScopeKnowledgeBaseLoadMode({
    isStrictNow: () => strict,
    isSharedAgent: false,
    scopeValid: () => true,
    catalogStatus: () => status.value,
    ensureCatalogLoaded: async () => {},
  })
  assert.equal(strictMode, 'strict')

  // Invalid shared-agent scope in strict mode stops without touching catalog/legacy listing.
  let sharedCatalogCalls = 0
  const sharedStopped = await resolveWebScopeKnowledgeBaseLoadMode({
    isStrictNow: () => true,
    isSharedAgent: true,
    scopeValid: () => false,
    catalogStatus: () => 'ready',
    ensureCatalogLoaded: async () => { sharedCatalogCalls++ },
  })
  assert.equal(sharedStopped, 'stop')
  assert.equal(sharedCatalogCalls, 0)

  // Unknown capability with shared-invalid state learns false first and uses legacy.
  strict = true
  status.value = 'idle'
  let sharedIdleCatalogCalls = 0
  const sharedIdle = await resolveWebScopeKnowledgeBaseLoadMode({
    isStrictNow: () => strict,
    isSharedAgent: true,
    scopeValid: () => false,
    catalogStatus: () => status.value,
    ensureCatalogLoaded: async () => {
      sharedIdleCatalogCalls++
      await Promise.resolve()
      strict = false
      status.value = 'ready'
    },
  })
  assert.equal(sharedIdle, 'legacy')
  assert.equal(sharedIdleCatalogCalls, 1)

  // Unknown capability staying strict with shared-invalid state still fail-closes after learning enabled.
  strict = true
  status.value = 'idle'
  const sharedInvalidEnabled = await resolveWebScopeKnowledgeBaseLoadMode({
    isStrictNow: () => strict,
    isSharedAgent: true,
    scopeValid: () => false,
    catalogStatus: () => status.value,
    ensureCatalogLoaded: async () => { status.value = 'ready' },
  })
  assert.equal(sharedInvalidEnabled, 'stop')
})

test('B2 mention load helper falls through to legacy after auth/catalog false transition and keeps strict filters when true', async () => {
  let strict = true
  const status = { value: 'idle' as 'idle' | 'ready' | 'error' | 'loading' }

  const viaAuth = await resolveWebScopeMentionLoadMode({
    isStrictNow: () => strict,
    scopeValid: () => true,
    needsMemberships: true,
    ensureMemberships: async () => {
      await Promise.resolve()
      strict = false
    },
    catalogStatus: () => status.value,
    ensureCatalogLoaded: async () => { throw new Error('catalog must not be requested after false flip') },
  })
  assert.equal(viaAuth, 'legacy')

  strict = true
  status.value = 'idle'
  const viaCatalog = await resolveWebScopeMentionLoadMode({
    isStrictNow: () => strict,
    scopeValid: () => true,
    needsMemberships: false,
    ensureMemberships: async () => {},
    catalogStatus: () => status.value,
    ensureCatalogLoaded: async () => {
      await Promise.resolve()
      strict = false
      status.value = 'ready'
    },
  })
  assert.equal(viaCatalog, 'legacy')

  strict = true
  status.value = 'error'
  const errorStop = await resolveWebScopeMentionLoadMode({
    isStrictNow: () => strict,
    scopeValid: () => true,
    needsMemberships: false,
    ensureMemberships: async () => {},
    catalogStatus: () => status.value,
    ensureCatalogLoaded: async () => {},
  })
  assert.equal(errorStop, 'stop')

  strict = true
  status.value = 'ready'
  const strictMode = await resolveWebScopeMentionLoadMode({
    isStrictNow: () => strict,
    scopeValid: () => true,
    needsMemberships: false,
    ensureMemberships: async () => {},
    catalogStatus: () => status.value,
    ensureCatalogLoaded: async () => {},
  })
  assert.equal(strictMode, 'strict')

  // Invalid shared/legacy scope during an unknown capability must learn false
  // and fall through to legacy before strict validation can stop it.
  strict = true
  status.value = 'idle'
  const invalidDuringFalse = await resolveWebScopeMentionLoadMode({
    isStrictNow: () => strict,
    scopeValid: () => false,
    needsMemberships: false,
    ensureMemberships: async () => {},
    catalogStatus: () => status.value,
    ensureCatalogLoaded: async () => {
      await Promise.resolve()
      strict = false
      status.value = 'ready'
    },
  })
  assert.equal(invalidDuringFalse, 'legacy')

  // Enabled true still applies strict validation after catalog await.
  strict = true
  status.value = 'idle'
  const invalidDuringEnabled = await resolveWebScopeMentionLoadMode({
    isStrictNow: () => strict,
    scopeValid: () => false,
    needsMemberships: false,
    ensureMemberships: async () => {},
    catalogStatus: () => status.value,
    ensureCatalogLoaded: async () => { status.value = 'ready' },
  })
  assert.equal(invalidDuringEnabled, 'stop')
})

test('B3 fork/rewind scope snapshots preserve legacy provenance while keeping explicit scopes explicit', () => {
  const base = {
    embeddedMode: false,
    agentId: 'builtin-smart-reasoning',
    sharedAgentSourceTenantId: null,
    storeScope: { mode: 'current_workspace' as const },
    storeScopeExplicit: false,
    storeInvalidReason: '',
    memberships: [{ tenant_id: 1, tenant_name: 'Space A', role: 'admin' }],
    currentTenantId: 1,
  }

  const legacy = snapshotWebKnowledgeScopeForNavigation({ ...base, persistScopeExplicit: false })
  assert.deepEqual(legacy, {
    knowledgeScope: { mode: 'current_workspace' },
    knowledgeScopeExplicit: false,
  })

  const explicitSelected = snapshotWebKnowledgeScopeForNavigation({
    ...base,
    storeScope: { mode: 'selected', tenant_ids: [1], knowledge_base_ids: ['kb-1'] },
    storeScopeExplicit: true,
    persistScopeExplicit: true,
  })
  assert.deepEqual(explicitSelected, {
    knowledgeScope: { mode: 'selected', tenant_ids: [1], knowledge_base_ids: ['kb-1'] },
    knowledgeScopeExplicit: true,
  })

  const explicitCurrent = snapshotWebKnowledgeScopeForNavigation({
    ...base,
    storeScope: { mode: 'current_workspace' },
    storeScopeExplicit: true,
    persistScopeExplicit: true,
  })
  assert.deepEqual(explicitCurrent, {
    knowledgeScope: { mode: 'current_workspace' },
    knowledgeScopeExplicit: true,
  })

  // A real persisted request scope takes precedence over a synthesized store fallback.
  const persisted = snapshotWebKnowledgeScopeForNavigation({
    ...base,
    persistedScope: { mode: 'selected', tenant_ids: [1], knowledge_base_ids: ['kb-persisted'] },
    persistScopeExplicit: true,
  })
  assert.deepEqual(persisted, {
    knowledgeScope: { mode: 'selected', tenant_ids: [1], knowledge_base_ids: ['kb-persisted'] },
    knowledgeScopeExplicit: true,
  })
  const persistedOverLegacyStore = snapshotWebKnowledgeScopeForNavigation({
    ...base,
    storeScope: { mode: 'current_workspace' },
    persistedScope: { mode: 'selected', tenant_ids: [1] },
    persistScopeExplicit: false,
    storeScopeExplicit: false,
  })
  assert.deepEqual(persistedOverLegacyStore, {
    knowledgeScope: { mode: 'selected', tenant_ids: [1] },
    knowledgeScopeExplicit: true,
  })

  // Explicit scopes stay explicit even when catalog is unavailable/error; snapshot
  // does not silently drop, narrow, or widen them.
  const explicitInvalid = snapshotWebKnowledgeScopeForNavigation({
    ...base,
    storeScope: { mode: 'selected', tenant_ids: [1] },
    storeScopeExplicit: true,
    persistScopeExplicit: true,
    memberships: [],
  })
  assert.deepEqual(explicitInvalid, {
    knowledgeScope: { mode: 'selected', tenant_ids: [1] },
    knowledgeScopeExplicit: true,
  })

  // Locked contexts never snapshot a scope.
  assert.deepEqual(
    snapshotWebKnowledgeScopeForNavigation({ ...base, embeddedMode: true, persistScopeExplicit: true }),
    { knowledgeScope: null, knowledgeScopeExplicit: false },
  )

  const calls: string[] = []
  const explicitRestore = restoreWebKnowledgeScopeForNavigation(explicitSelected, {
    setExplicitKnowledgeScope: (scope) => calls.push(`explicit:${scope.mode}`),
    restoreLegacyKnowledgeScope: (scope) => calls.push(`legacy:${scope.mode}`),
  })
  assert.equal(explicitRestore, true)
  const legacyRestore = restoreWebKnowledgeScopeForNavigation(legacy, {
    setExplicitKnowledgeScope: (scope) => calls.push(`explicit:${scope.mode}`),
    restoreLegacyKnowledgeScope: (scope) => calls.push(`legacy:${scope.mode}`),
  })
  assert.equal(legacyRestore, true)
  assert.deepEqual(calls, ['explicit:selected', 'legacy:current_workspace'])
  assert.equal(restoreWebKnowledgeScopeForNavigation(null, {
    setExplicitKnowledgeScope: () => { throw new Error('must not restore null') },
  }), false)

  // Legacy restoration without a legacy callback must fail closed rather than
  // silently promoting the snapshot to explicit.
  let explicitPromotions = 0
  const missingCallback = restoreWebKnowledgeScopeForNavigation(legacy, {
    setExplicitKnowledgeScope: () => { explicitPromotions++ },
  })
  assert.equal(missingCallback, false)
  assert.equal(explicitPromotions, 0)
})
