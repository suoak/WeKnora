import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { after, before, test } from 'node:test'
import vm from 'node:vm'
import ts from 'typescript'
import { computed, reactive, ref } from 'vue'
import { createServer } from 'vite'
import { fileURLToPath } from 'node:url'

const source = readFileSync(new URL('./Input-field.vue', import.meta.url), 'utf8')
const loadKnowledgeBasesCode = source.slice(
  source.indexOf('const loadKnowledgeBases ='),
  source.indexOf('const loadFiles ='),
)
const loadMentionItemsCode = source.slice(
  source.indexOf('const loadMentionItems ='),
  source.indexOf('const loadMoreMentionItems ='),
)

let server
let resolveWebScopeKnowledgeBaseLoadMode
let resolveWebScopeMentionLoadMode
let resolveCatalogWorkspacesForScope

before(async () => {
  server = await createServer({
    configFile: false,
    optimizeDeps: { noDiscovery: true, entries: [] },
    resolve: {
      alias: [{ find: '@', replacement: fileURLToPath(new URL('..', import.meta.url)) }],
    },
    server: { middlewareMode: true, hmr: false },
    appType: 'custom',
  })
  ;({
    resolveWebScopeKnowledgeBaseLoadMode,
    resolveWebScopeMentionLoadMode,
  } = await server.ssrLoadModule('/src/utils/webKnowledgeScopeSubmission.ts'))
  ;({ resolveCatalogWorkspacesForScope } = await server.ssrLoadModule('/src/types/knowledgeScope.ts'))
})

after(async () => {
  await server?.close()
})

function knowledgeBaseHarness({
  initialStatus = 'idle',
  initialEnabled = false,
  workspaces = [],
  selectedKnowledgeBases = [],
  ownKbs = [],
  sharedKbs = [],
  agentKbs = [],
  sourceTenantId = null,
  agentId = 'builtin-smart-reasoning',
  sharedScopeValid = true,
  ensureKnowledgeBases = async () => {},
  ensureCatalogLoaded = async () => {},
} = {}) {
  const store = reactive({
    status: initialStatus,
    scopedRetrievalEnabled: initialEnabled,
    workspaces,
    ensureLoaded: async (force) => { await ensureCatalogLoaded(force) },
  })
  const settingsStore = {
    selectedAgentId: agentId,
    selectedAgentSourceTenantId: sourceTenantId,
    settings: { selectedKnowledgeBases: [...selectedKnowledgeBases] },
    selectKnowledgeBases(ids) {
      this.settings.selectedKnowledgeBases = [...ids]
      this.pruned = true
      this.prunedTo = [...ids]
    },
  }
  const agentCalls = []
  const context = {
    console,
    chatResources: {
      ensureKnowledgeBases: async (force) => { await ensureKnowledgeBases(force) },
      ensureAgentKnowledgeBases: async (id, tenant, force) => {
        agentCalls.push({ id, tenant, force })
        return agentKbs
      },
    },
    knowledgeBases: computed(() => ownKbs),
    resolveWebScopeKnowledgeBaseLoadMode,
    useStrictWebScope: computed(
      () => store.status !== 'ready' || store.scopedRetrievalEnabled,
    ),
    isSharedAgentSelected: computed(
      () => Boolean(settingsStore.selectedAgentSourceTenantId && settingsStore.selectedAgentId),
    ),
    webScopeValidation: computed(() => ({ valid: sharedScopeValid })),
    scopeCatalogStore: store,
    scopedCatalogKbIdSet: computed(
      () => new Set(store.workspaces.flatMap((ws) => ws.knowledge_bases.map((kb) => kb.id))),
    ),
    resolveCatalogWorkspacesForScope,
    activeScopeMemberships: computed(
      () => [{ tenant_id: 1, tenant_name: 'Space A', role: 'admin' }],
    ),
    currentWebTenantId: computed(() => 1),
    settingsStore,
    orgStore: {
      sharedKnowledgeBases: sharedKbs.map((kb) => ({
        knowledge_base: kb,
        org_name: 'Org',
      })),
    },
  }
  const load = vm.runInNewContext(
    ts.transpile(`${loadKnowledgeBasesCode}\n({ loadKnowledgeBases })`),
    context,
  ).loadKnowledgeBases
  return { load, store, settingsStore, agentCalls }
}

test('B2 loadKnowledgeBases uses legacy listing after false capability flips during metadata/catalog await', async () => {
  // Flip during the initial ensureKnowledgeBases await: legacy listing and no catalog call.
  let catalogCalls = 0
  let harness = knowledgeBaseHarness({
    initialStatus: 'idle',
    selectedKnowledgeBases: ['own-1', 'shared-1', 'agent-1'],
    ownKbs: [{ id: 'own-1' }],
    sharedKbs: [{ id: 'shared-1' }],
    agentKbs: [{ id: 'agent-1' }],
    sourceTenantId: '2',
    ensureKnowledgeBases: async () => {
      harness.store.status = 'ready'
      harness.store.scopedRetrievalEnabled = false
      harness.store.workspaces = []
    },
    ensureCatalogLoaded: async () => { catalogCalls++ },
  })
  await harness.load()
  assert.equal(catalogCalls, 0, 'ready+false needs no catalog fetch')
  assert.equal(harness.settingsStore.pruned, undefined, 'legacy selections must be retained')
  assert.deepEqual(harness.settingsStore.settings.selectedKnowledgeBases, ['own-1', 'shared-1', 'agent-1'])

  // Flip during the catalog await: re-read live capability after await and fall through.
  harness = knowledgeBaseHarness({
    initialStatus: 'idle',
    selectedKnowledgeBases: ['own-1', 'shared-1', 'agent-1'],
    ownKbs: [{ id: 'own-1' }],
    sharedKbs: [{ id: 'shared-1' }],
    agentKbs: [{ id: 'agent-1' }],
    sourceTenantId: '2',
    ensureCatalogLoaded: async () => {
      await Promise.resolve()
      harness.store.status = 'ready'
      harness.store.scopedRetrievalEnabled = false
      harness.store.workspaces = []
    },
  })
  await harness.load()
  assert.equal(harness.settingsStore.pruned, undefined)
  assert.deepEqual(harness.settingsStore.settings.selectedKnowledgeBases, ['own-1', 'shared-1', 'agent-1'])
  assert.deepEqual(harness.agentCalls, [{ id: 'builtin-smart-reasoning', tenant: '2', force: false }])

  // Empty false catalog already ready on mount: legacy own/org/shared-agent listing, no prune.
  harness = knowledgeBaseHarness({
    initialStatus: 'ready',
    initialEnabled: false,
    workspaces: [],
    selectedKnowledgeBases: ['own-1', 'shared-1'],
    ownKbs: [{ id: 'own-1' }],
    sharedKbs: [{ id: 'shared-1' }],
  })
  await harness.load()
  assert.equal(harness.settingsStore.pruned, undefined)
  assert.deepEqual(harness.settingsStore.settings.selectedKnowledgeBases, ['own-1', 'shared-1'])

  // Shared-agent invalid scope while capability is unknown learns false first
  // and stays on the legacy agent listing instead of stopping permanently.
  harness = knowledgeBaseHarness({
    initialStatus: 'idle',
    initialEnabled: false,
    selectedKnowledgeBases: ['agent-1'],
    ownKbs: [],
    agentKbs: [{ id: 'agent-1' }],
    sourceTenantId: '2',
    sharedScopeValid: false,
    agentId: 'shared-agent-1',
    ensureCatalogLoaded: async () => {
      await Promise.resolve()
      harness.store.status = 'ready'
      harness.store.scopedRetrievalEnabled = false
      harness.store.workspaces = []
    },
  })
  await harness.load()
  assert.equal(harness.settingsStore.pruned, undefined)
  assert.deepEqual(harness.settingsStore.settings.selectedKnowledgeBases, ['agent-1'])
  assert.deepEqual(harness.agentCalls, [{ id: 'shared-agent-1', tenant: '2', force: false }])
})

test('B2 loadKnowledgeBases keeps strict filtering when enabled=true and stops on catalog error', async () => {
  const workspaces = [
    {
      tenant_id: 1,
      tenant_name: 'Space A',
      knowledge_bases: [
        { id: 'own-1', name: 'Own', type: 'document', tenant_id: 1 },
      ],
    },
  ]
  const strictHarness = knowledgeBaseHarness({
    initialStatus: 'idle',
    selectedKnowledgeBases: ['own-1', 'shared-1'],
    ownKbs: [{ id: 'own-1' }],
    sharedKbs: [{ id: 'shared-1' }],
    workspaces,
    ensureCatalogLoaded: async () => {
      await Promise.resolve()
      strictHarness.store.status = 'ready'
      strictHarness.store.scopedRetrievalEnabled = true
      strictHarness.store.workspaces = workspaces
    },
  })
  await strictHarness.load()
  assert.equal(strictHarness.settingsStore.pruned, true)
  assert.deepEqual(strictHarness.settingsStore.settings.selectedKnowledgeBases, ['own-1'])

  let errorCatalogCalls = 0
  const errorHarness = knowledgeBaseHarness({
    initialStatus: 'idle',
    selectedKnowledgeBases: ['own-1', 'shared-1'],
    ownKbs: [{ id: 'own-1' }],
    sharedKbs: [{ id: 'shared-1' }],
    ensureCatalogLoaded: async () => {
      errorCatalogCalls++
      await Promise.resolve()
      errorHarness.store.status = 'error'
      errorHarness.store.scopedRetrievalEnabled = false
      errorHarness.store.workspaces = []
    },
    ensureKnowledgeBases: async () => {},
  })
  await errorHarness.load()
  assert.equal(errorCatalogCalls, 1)
  assert.equal(errorHarness.settingsStore.pruned, undefined, 'error must not prune selection')
  assert.deepEqual(errorHarness.settingsStore.settings.selectedKnowledgeBases, ['own-1', 'shared-1'])
})

function mentionHarness({
  initialStatus = 'idle',
  initialEnabled = false,
  workspaces = [],
  ownKbs = [],
  sharedKbs = [],
  agentKbs = [],
  sourceTenantId = null,
  agentId = 'builtin-smart-reasoning',
  memberships = [{ tenant_id: 1, tenant_name: 'Space A', role: 'admin' }],
  ensureAuthMe = async () => {},
  ensureCatalogLoaded = async () => {},
  scopeValid = true,
} = {}) {
  const store = reactive({
    status: initialStatus,
    scopedRetrievalEnabled: initialEnabled,
    workspaces,
    ensureLoaded: async () => { await ensureCatalogLoaded() },
  })
  const knowledgeBases = computed(() => ownKbs)
  const useStrictWebScope = computed(
    () => store.status !== 'ready' || store.scopedRetrievalEnabled,
  )
  const activeScopeMemberships = ref([...memberships])
  const currentWebTenantId = ref(1)
  const agentCalls = []
  const mentionItems = ref([])
  const mentionAllowedKbIds = ref(null)
  const sharedAgentKbList = ref([])
  const context = {
    console,
    mentionOffset: ref(0), mentionLoading: ref(false), mentionHasMore: ref(false),
    mentionItems, mentionActiveIndex: ref(0), mentionGroupCounts: ref({}),
    mentionAllowedKbIds,
    settingsStore: { selectedAgentSourceTenantId: sourceTenantId, selectedAgentId: agentId },
    selectedAgentId: ref(agentId),
    resolveWebScopeMentionLoadMode,
    useStrictWebScope,
    webScopeValidation: computed(() => ({ valid: scopeValid })),
    activeScopeMemberships,
    authStore: {
      ensureAuthMe: async () => {
        await ensureAuthMe()
        activeScopeMemberships.value = [{ tenant_id: 1, tenant_name: 'Space A', role: 'admin' }]
      },
    },
    scopeCatalogStore: store,
    sharedAgentKbList,
    knowledgeBases,
    scopedCatalogKbs: computed(() => {
      if (!useStrictWebScope.value || store.status !== 'ready') return []
      return resolveCatalogWorkspacesForScope(
        store.workspaces,
        activeScopeMemberships.value,
        currentWebTenantId.value,
        { mode: 'all_accessible_workspaces' },
      ).flatMap((ws) =>
        ws.knowledge_bases.map((kb) => ({
          ...kb,
          tenant_id: kb.tenant_id || ws.tenant_id,
          workspace_name: ws.tenant_name,
        })),
      )
    }),
    chatResources: {
      ensureAgentKnowledgeBases: async (id, tenant) => {
        agentCalls.push({ id, tenant })
        return agentKbs
      },
      fetchKnowledgeBaseById: async () => null,
    },
    sharedAgentOrgName: computed(() => 'Source Space'),
    orgStore: {
      sharedKnowledgeBases: sharedKbs.map((kb) => ({ knowledge_base: kb, org_name: 'Org' })),
    },
    hasAgentConfig: ref(false),
    agentKBSelectionMode: computed(() => 'all'),
    agentKnowledgeBases: ref([]),
    isKbCompatibleWithAgent: () => true,
    currentWebTenantId,
    showWebWorkspaceScopeSelector: useStrictWebScope,
    listKnowledgeTags: async () => [],
    mcpServices: ref([]),
    agentMCPSelectionMode: computed(() => 'none'),
    isMCPAllowedByAgent: () => false,
    toMCPMentionItem: (x) => x,
    agentSkillsSelectionMode: computed(() => 'none'),
    deploymentCapabilities: { isSupported: () => false, ensureLoaded: async () => {} },
    editorResources: { skills: [], ensureSkills: async () => {} },
    mentionSkillTargetId: () => '', hostSkillsOnly: () => false,
    isSkillAllowedByAgent: () => true,
    currentAgentConfig: ref(null), currentAgentScope: ref(null),
    agentSupportedFileTypes: computed(() => []),
    searchKnowledge: async () => ({ data: [] }),
    MENTION_PAGE_SIZE: 20,
    scopedCatalogKbWorkspaceMap: computed(() => new Map()),
  }
  const loadMentionItems = vm.runInNewContext(
    ts.transpile(`let lastMentionQuery = '';\n${loadMentionItemsCode}\n({ loadMentionItems })`),
    context,
  ).loadMentionItems
  return { loadMentionItems, store, mentionItems, mentionAllowedKbIds, sharedAgentKbList, agentCalls }
}

test('B2 loadMentionItems falls back to legacy own/org/shared-agent mentions after false flip during await', async () => {
  // False flip during auth await: own + org-shared mentions appear, not empty catalog.
  let harness = mentionHarness({
    initialStatus: 'idle',
    initialEnabled: false,
    memberships: [],
    ownKbs: [{ id: 'own-1', name: 'Own' }],
    sharedKbs: [{ id: 'shared-1', name: 'Shared' }],
    workspaces: [],
    ensureAuthMe: async () => {
      harness.store.status = 'ready'
      harness.store.scopedRetrievalEnabled = false
      harness.store.workspaces = []
    },
  })
  await harness.loadMentionItems('', true, false)
  assert.deepEqual(
    Array.from(harness.mentionItems.value.filter((item) => item.type === 'kb'), (item) => item.id),
    ['own-1', 'shared-1'],
  )

  // False flip during catalog await with empty false catalog: legacy mentions survive.
  harness = mentionHarness({
    initialStatus: 'idle',
    initialEnabled: false,
    ownKbs: [{ id: 'own-1', name: 'Own' }],
    sharedKbs: [{ id: 'shared-1', name: 'Shared' }],
    workspaces: [],
    ensureCatalogLoaded: async () => {
      await Promise.resolve()
      harness.store.status = 'ready'
      harness.store.scopedRetrievalEnabled = false
      harness.store.workspaces = []
    },
  })
  await harness.loadMentionItems('', true, false)
  assert.deepEqual(
    Array.from(harness.mentionItems.value.filter((item) => item.type === 'kb'), (item) => item.id),
    ['own-1', 'shared-1'],
  )

  // Shared-agent false flip during catalog await loads legacy agent KB listing.
  harness = mentionHarness({
    initialStatus: 'idle',
    initialEnabled: false,
    sourceTenantId: '2',
    agentId: 'shared-agent-1',
    agentKbs: [{ id: 'agent-kb', name: 'Agent KB', knowledge_count: 1 }],
    ensureCatalogLoaded: async () => {
      await Promise.resolve()
      harness.store.status = 'ready'
      harness.store.scopedRetrievalEnabled = false
      harness.store.workspaces = []
    },
  })
  await harness.loadMentionItems('', true, false)
  assert.deepEqual(harness.agentCalls, [{ id: 'shared-agent-1', tenant: '2' }])
  assert.deepEqual(Array.from(harness.sharedAgentKbList.value, (kb) => kb.id), ['agent-kb'])
  assert.deepEqual(
    Array.from(harness.mentionItems.value.filter((item) => item.type === 'kb'), (item) => item.id),
    ['agent-kb'],
  )
})

test('B2 loadMentionItems keeps strict catalog filtering when enabled=true and stops on catalog error', async () => {
  const workspaces = [
    {
      tenant_id: 1,
      tenant_name: 'Space A',
      knowledge_bases: [
        { id: 'own-1', name: 'Own', type: 'document', tenant_id: 1 },
        { id: 'catalog-2', name: 'Catalog', type: 'document', tenant_id: 1 },
      ],
    },
  ]
  const strictHarness = mentionHarness({
    initialStatus: 'ready',
    initialEnabled: true,
    workspaces,
    ownKbs: [{ id: 'own-1', name: 'Own' }],
    sharedKbs: [{ id: 'shared-1', name: 'Shared' }],
  })
  await strictHarness.loadMentionItems('', true, false)
  const strictIds = Array.from(strictHarness.mentionItems.value
    .filter((item) => item.type === 'kb'), (item) => item.id)
  assert.deepEqual(strictIds, ['own-1', 'catalog-2'])
  assert.ok(!strictIds.includes('shared-1'), 'strict mode must exclude org-shared non-catalog KBs')

  let errorHarness
  errorHarness = mentionHarness({
    initialStatus: 'idle',
    initialEnabled: false,
    ownKbs: [{ id: 'own-1', name: 'Own' }],
    sharedKbs: [{ id: 'shared-1', name: 'Shared' }],
    ensureCatalogLoaded: async () => {
      errorHarness.store.status = 'error'
      errorHarness.store.scopedRetrievalEnabled = false
      errorHarness.store.workspaces = []
    },
  })
  await errorHarness.loadMentionItems('', true, false)
  assert.equal(
    errorHarness.mentionItems.value.filter((item) => item.type === 'kb').length,
    0,
    'catalog error must not silently fall through to legacy mentions',
  )
})
