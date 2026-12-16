import assert from 'node:assert/strict'
import { after, before, test } from 'node:test'
import { fileURLToPath } from 'node:url'
import { createServer, type ViteDevServer } from 'vite'

let server: ViteDevServer
let createPiniaFn: typeof import('pinia').createPinia
let setActivePiniaFn: typeof import('pinia').setActivePinia
let useSettingsStore: typeof import('./settings').useSettingsStore
let useMenuStore: typeof import('./menu').useMenuStore
let useKnowledgeScopeCatalogStore: typeof import('./knowledgeScopeCatalog').useKnowledgeScopeCatalogStore
let catalogMockImpl: () => Promise<unknown>
const rawStorage = new Map<string, string>()

before(async () => {
  Object.defineProperty(globalThis, 'localStorage', {
    configurable: true,
    value: {
      getItem: (key: string) => (rawStorage.has(key) ? rawStorage.get(key)! : null),
      setItem: (key: string, val: string) => { rawStorage.set(key, String(val)) },
      removeItem: (key: string) => { rawStorage.delete(key) },
      clear: () => { rawStorage.clear() },
    },
  })

  const mocks: Record<string, string> = {
    '@/i18n': `export default { global: { t: (k) => k, locale: { value: 'zh-CN' } } };`,
    '@/stores/auth': `export function useAuthStore() { return { currentUserId: 'u1', effectiveTenantId: 1, isLoggedIn: true }; }`,
    '@/stores/deploymentCapabilities': `export function useDeploymentCapabilitiesStore() { return { isSupported: () => true }; }`,
    '@/config/deploymentCapabilities': `export const ALL_DEPLOYMENT_CAPABILITIES = [];`,
    '@/api/agent': `export const BUILTIN_QUICK_ANSWER_ID = 'builtin-quick-answer'; export const BUILTIN_SMART_REASONING_ID = 'builtin-smart-reasoning';`,
    '@/api/chat/knowledgeScopeCatalog': `
      export class KnowledgeScopeCatalogError extends Error {}
      export async function getKnowledgeScopeCatalog() {
        return await globalThis.__mockSessionCatalog();
      }
    `,
    '@/utils/security': `export const isValidURL = () => true;`,
  }

  server = await createServer({
    configFile: false,
    plugins: [{
      name: 'scope-session-test',
      enforce: 'pre',
      resolveId(id) { if (id.startsWith('\0mock:')) return id },
      load(id) { if (id.startsWith('\0mock:')) return mocks[id.slice(6)] },
    }],
    optimizeDeps: { noDiscovery: true, entries: [] },
    resolve: {
      alias: [
        ...Object.keys(mocks).map((find) => ({ find, replacement: '\0mock:' + find })),
        { find: '@', replacement: fileURLToPath(new URL('..', import.meta.url)) },
      ],
    },
    server: { middlewareMode: true, hmr: false },
    appType: 'custom',
  })

  ;({ createPinia: createPiniaFn, setActivePinia: setActivePiniaFn } = await server.ssrLoadModule('pinia'))
  ;({ useSettingsStore } = await server.ssrLoadModule('/src/stores/settings.ts'))
  ;({ useMenuStore } = await server.ssrLoadModule('/src/stores/menu.ts'))
  ;({ useKnowledgeScopeCatalogStore } = await server.ssrLoadModule('/src/stores/knowledgeScopeCatalog.ts'))
  ;(globalThis as Record<string, unknown>).__mockSessionCatalog = async () => catalogMockImpl()
})

after(async () => {
  await server?.close()
  delete (globalThis as Record<string, unknown>).__mockSessionCatalog
})

test('session last_request_state hydrate, restore, and firstQuery snapshot stay off localStorage', () => {
  rawStorage.clear()
  const pinia = createPiniaFn()
  setActivePiniaFn(pinia)
  const settingsStore = useSettingsStore(pinia)
  const menuStore = useMenuStore(pinia)

  // Web default starts at all_accessible_workspaces and never writes knowledge_scope into localStorage.
  assert.deepEqual(settingsStore.knowledgeScope, { mode: 'all_accessible_workspaces' })
  assert.equal(settingsStore.knowledgeScopeExplicit, false)
  settingsStore.setKnowledgeScope({ mode: 'selected', tenant_ids: [1, 2], knowledge_base_ids: ['kb-1'] })
  assert.equal(settingsStore.knowledgeScopeExplicit, true)
  const persisted = rawStorage.get('WeKnora_settings') || ''
  assert.ok(!persisted.includes('knowledgeScope') && !persisted.includes('knowledge_scope'))

  // Hydrating a session with explicit knowledge_scope preserves the exact snapshot without touching localStorage.
  settingsStore.hydrateSessionInputState(
    {
      agent_id: 'builtin-smart-reasoning',
      knowledge_scope: { mode: 'selected', tenant_ids: [2], knowledge_base_ids: ['kb-2'] },
    },
    false,
  )
  assert.deepEqual(settingsStore.knowledgeScope, {
    mode: 'selected',
    tenant_ids: [2],
    knowledge_base_ids: ['kb-2'],
  })
  assert.equal(settingsStore.knowledgeScopeInvalidReason, '')
  assert.equal(settingsStore.knowledgeScopeExplicit, true)

  // Historical sessions omitting knowledge_scope hydrate cleanly to current_workspace (not all_accessible_workspaces).
  settingsStore.hydrateSessionInputState({ agent_id: 'builtin-quick-answer' }, false)
  assert.deepEqual(settingsStore.knowledgeScope, { mode: 'current_workspace' })
  assert.equal(settingsStore.knowledgeScopeExplicit, false)
  assert.equal(settingsStore.knowledgeScopeInvalidReason, '')

  // Corrupted/invalid last_request_state fails closed instead of falling back.
  settingsStore.hydrateSessionInputState(
    {
      knowledge_scope: { mode: 'selected', tenant_ids: [] },
    },
    false,
  )
  assert.ok(settingsStore.knowledgeScopeInvalidReason)

  // Leaving chat restores default session Web scope cleanly.
  settingsStore.restoreDefaultsIfSnapshotted()
  assert.deepEqual(settingsStore.knowledgeScope, { mode: 'all_accessible_workspaces' })
  assert.equal(settingsStore.knowledgeScopeInvalidReason, '')

  // Mutation isolation in menuStore firstQuery handoff.
  const firstScope = { mode: 'selected' as const, tenant_ids: [3] }
  menuStore.changeFirstQuery('hello', [], 'model-1', [], [], null, firstScope)
  firstScope.tenant_ids[0] = 999
  assert.deepEqual(menuStore.firstKnowledgeScope, { mode: 'selected', tenant_ids: [3] })

  // Switching to a shared agent locks knowledgeScope to its source tenant instead of dropping it,
  // and switching back to an own agent resets to all_accessible_workspaces.
  settingsStore.selectAgent('shared-agent-1', '2')
  assert.deepEqual(settingsStore.knowledgeScope, { mode: 'selected', tenant_ids: [2] })
  assert.equal(settingsStore.knowledgeScopeInvalidReason, '')

  // Malformed shared-agent source tenant ID fails closed cleanly.
  settingsStore.selectAgent('shared-agent-bad', '0')
  assert.deepEqual(settingsStore.knowledgeScope, { mode: 'selected', tenant_ids: [] })
  assert.equal(settingsStore.knowledgeScopeInvalidReason, 'invalid_tenant_id')

  settingsStore.selectAgent('builtin-smart-reasoning', null)
  assert.deepEqual(settingsStore.knowledgeScope, { mode: 'all_accessible_workspaces' })
  assert.equal(settingsStore.knowledgeScopeInvalidReason, '')

  // Legacy session without last_request_state.knowledge_scope under a shared agent binds to its source tenant.
  settingsStore.selectAgent('shared-agent-1', '2')
  settingsStore.hydrateSessionInputState({ agent_id: 'shared-agent-1' }, false)
  assert.deepEqual(settingsStore.knowledgeScope, { mode: 'selected', tenant_ids: [2] })
  assert.equal(settingsStore.knowledgeScopeInvalidReason, '')
})

test('knowledgeScopeCatalogStore fails closed on endpoint error and resets on invalidate', async () => {
  const pinia = createPiniaFn()
  setActivePiniaFn(pinia)
  const catalogStore = useKnowledgeScopeCatalogStore(pinia)

  catalogMockImpl = async () => {
    throw new Error('backend catalog unreachable')
  }
  await catalogStore.ensureLoaded()
  assert.equal(catalogStore.status, 'error')
  assert.equal(catalogStore.verified, false)
  assert.deepEqual(catalogStore.workspaces, [])

  catalogMockImpl = async () => ({
    workspaces: [
      { tenant_id: 1, tenant_name: 'A', knowledge_bases: [{ id: 'kb-1', name: 'KB 1', type: 'document', tenant_id: 1 }] },
    ],
  })
  await catalogStore.ensureLoaded(true)
  assert.equal(catalogStore.status, 'ready')
  assert.equal(catalogStore.verified, true)
  assert.equal(catalogStore.workspaces.length, 1)

  catalogMockImpl = async () => ({ workspaces: [], scoped_retrieval_enabled: false })
  await catalogStore.ensureLoaded(true)
  assert.equal(catalogStore.status, 'ready')
  assert.equal(catalogStore.verified, true)
  assert.equal(catalogStore.scopedRetrievalEnabled, false)
  assert.deepEqual(catalogStore.workspaces, [])

  catalogStore.invalidate()
  assert.equal(catalogStore.status, 'idle')
  assert.equal(catalogStore.verified, false)
  assert.deepEqual(catalogStore.workspaces, [])
})

test('legacy scope restoration after fork/rewind keeps explicit flag false while explicit restoration keeps true', () => {
  const pinia = createPiniaFn()
  setActivePiniaFn(pinia)
  const settingsStore = useSettingsStore(pinia)

  settingsStore.setKnowledgeScope({ mode: 'selected', tenant_ids: [1] })
  assert.equal(settingsStore.knowledgeScopeExplicit, true)
  // Fork/rewind restoring a legacy scope must not promote it to explicit.
  settingsStore.restoreLegacyKnowledgeScope({ mode: 'current_workspace' })
  assert.deepEqual(settingsStore.knowledgeScope, { mode: 'current_workspace' })
  assert.equal(settingsStore.knowledgeScopeExplicit, false)
  assert.equal(settingsStore.knowledgeScopeInvalidReason, '')

  // Explicit restoration remains explicit; invalid values stay fail-closed.
  settingsStore.restoreLegacyKnowledgeScope({ mode: 'selected', tenant_ids: [] })
  assert.equal(settingsStore.knowledgeScopeExplicit, false)
  assert.ok(settingsStore.knowledgeScopeInvalidReason)
  settingsStore.setKnowledgeScope({ mode: 'current_workspace' })
  assert.equal(settingsStore.knowledgeScopeExplicit, true)
  assert.equal(settingsStore.knowledgeScopeInvalidReason, '')
})
