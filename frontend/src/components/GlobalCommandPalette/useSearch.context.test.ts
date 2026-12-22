import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test, { type TestContext } from 'node:test'
import * as vue from 'vue'
import * as pinia from 'pinia'
import ts from 'typescript'
import { parse } from '@vue/compiler-sfc'
import * as resourceCache from '../../stores/resourceCache'
import * as versionedRequest from '../../stores/versionedRequest'
import * as localizedResourceCache from '../../stores/localizedResourceCache'
import * as organizationState from '../../stores/organizationState'
import * as sequencedRefresh from '../../stores/sequencedRefresh'
import { fixture, flush } from '../../test-utils/vueFixture'

function deferred<T = any>() {
  let resolve!: (value: T) => void
  let reject!: (reason: Error) => void
  const promise = new Promise<T>((done, fail) => { resolve = done; reject = fail })
  return { promise, resolve, reject }
}
const ok = (data: any[] = []) => ({ success: true, data })
const kb = (id = 'own') => ({ id, name: id, type: 'document' })
const shared = (id = 'shared') => ({ knowledge_base: kb(id), permission: 'viewer', share_id: id })
const sharedAgent = (id = 'shared-agent') => ({ agent: { id, name: id }, org_name: 'Org' })
const noop = () => {}

// Execute the real setup-store source in the existing Vue fixture. The auth,
// organization, menu, and chat-resource stores and both request coordinators are
// real; only API calls, storage, i18n and unrelated platform services are mocked.
async function setup(t: TestContext, options: { debounceMs?: number; manual?: boolean } = {}) {
  const f = fixture(t)
  const p = pinia.createPinia(); pinia.setActivePinia(p)
  t.after(() => pinia.disposePinia(p))
  t.mock.method(console, 'error', noop)
  const locale = vue.ref('en')
  const i18n = { global: { locale, t: (key: string) => `${locale.value}:${key}` } }
  const stores: Record<string, any> = {}
  const requests: Record<string, any[]> = { ownKbs: [], sharedKbs: [], ownAgents: [], sharedAgents: [], chunks: [], files: [], messages: [] }
  const manual = new Set(options.manual ? Object.keys(requests) : [])
  const replies: Record<string, any> = { ownKbs: ok([kb()]), sharedKbs: ok([shared()]), ownAgents: ok([{ id: 'agent', name: 'agent' }]), sharedAgents: ok([sharedAgent()]), chunks: ok([]), files: ok([]), messages: { success: true, data: { items: [], total: 0 } } }
  const network = (name: string) => (...args: any[]) => {
    const request = { ...deferred(), args, context: [stores.auth?.user?.id, stores.auth?.effectiveTenantId] }
    requests[name].push(request)
    if (!manual.has(name)) request.resolve(replies[name])
    return request.promise
  }
  const authLink = { useAuthStore: () => stores.auth }
  const orgLink = { useOrganizationStore: () => stores.org }
  const chatLink = { useChatResourcesStore: () => stores.chat }
  const platform = { invalidate: noop, reset: noop, resetKnowledgeScope: noop }
  const common: Record<string, any> = { vue, pinia, '@/i18n': { __esModule: true, default: i18n }, '@/utils/request': { getCurrentLanguage: () => locale.value }, '@/stores/auth': authLink, '@/stores/organization': orgLink, '@/stores/chatResources': chatLink }
  const load = (path: string, deps: Record<string, any>) => f.evaluate(readFileSync(new URL(path, import.meta.url), 'utf8'), { ...common, ...deps })
  const agentApi = { BUILTIN_SMART_REASONING_ID: 'builtin', listAgents: network('ownAgents') }
  const knowledgeApi = { listKnowledgeBases: network('ownKbs'), knowledgeSemanticSearch: network('chunks'), searchKnowledge: network('files') }
  const organizationApi = new Proxy({
    listSharedKnowledgeBases: network('sharedKbs'), listSharedAgents: network('sharedAgents'),
    shareKnowledgeBase: async () => ({ success: true, data: {} }),
    listMyOrganizations: async () => ok([]),
  }, { get(target: any, name) { return target[name] ?? (async () => ok([])) } })
  const authModule = load('../../stores/auth.ts', {
    '@/api/auth': { userInfoFromApi: (value: any) => value }, '@/api/agent': agentApi,
    '@/composables/useFont': { reloadFontFromStorage: noop }, '@/composables/useTheme': { reloadThemeFromStorage: noop },
    '@/composables/preferenceStorage': { resetMigrationLatch: noop },
    '@/stores/editorResources': { useEditorResourcesStore: () => platform }, '@/stores/knowledgeScopeCatalog': { useKnowledgeScopeCatalogStore: () => platform },
    '@/stores/settings': { useSettingsStore: () => platform }, '@/stores/notifications': { useNotificationsStore: () => platform },
    '@/stores/sequencedRefresh': sequencedRefresh, './portalEvents': { invalidatePortalAssets: noop, resetPortalSession: noop },
    '@/utils/portalIntent': { clearPortalIntent: noop }, '@/utils/security': { clearProtectedResourceSessionCache: noop },
  })
  stores.auth = authModule.useAuthStore()
  stores.auth.setUser({ id: 'alice', username: 'Alice' })
  stores.auth.setTenant({ id: 1, name: 'Tenant A' })
  stores.auth.setToken('fixture-token')
  const orgModule = load('../../stores/organization.ts', { '@/api/organization': organizationApi, './versionedRequest': versionedRequest, './organizationState': organizationState })
  stores.org = orgModule.useOrganizationStore()
  const chatModule = load('../../stores/chatResources.ts', {
    '@/api/knowledge-base': knowledgeApi, '@/api/agent': agentApi, './resourceCache': resourceCache, './localizedResourceCache': localizedResourceCache,
    '@/api/model': {}, '@/api/web-search-provider': {}, '@/api/system': {},
  })
  stores.chat = chatModule.useChatResourcesStore()
  const menuModule = load('../../stores/menu.ts', { '@/stores/deploymentCapabilities': { useDeploymentCapabilitiesStore: () => ({ isSupported: () => true }) }, '@/types/knowledgeScope': { cloneKnowledgeScope: (value: any) => value } })
  stores.menu = menuModule.useMenuStore()
  stores.menu.updatemenuArr({ id: 'old-session', title: 'query old session' })
  const module = load('./useSearch.ts', { '@/stores/menu': { useMenuStore: () => stores.menu }, '@/api/knowledge-base': knowledgeApi, '@/api/chat-history': { searchMessages: network('messages') } })
  const scope = vue.ref<string[]>([])
  const mounted = f.mount({ setup: () => module.useCmdkSearch({ debounceMs: options.debounceMs ?? 100, lockedKbIds: () => scope.value }) })
  await flush()
  const advance = async (ms = options.debounceMs ?? 100) => { t.mock.timers.tick(ms); await flush() }
  return { ...mounted, auth: stores.auth, org: stores.org, chat: stores.chat, menu: stores.menu, locale, requests, replies, manual, advance, scope, fixture: f }
}

for (const change of ['user', 'tenant'] as const) {
  test(`real stores reject ${change}-old retained preloads, searches and late sidebar publications`, async t => {
    const f = await setup(t)
    f.vm.query = 'query'; await f.advance()
    assert.equal(f.vm.sessionMatches.length, 1)
    for (const name of ['ownKbs', 'sharedKbs', 'ownAgents', 'sharedAgents', 'chunks']) f.manual.add(name)
    const oldKbs = f.chat.ensureKnowledgeBases(true, true).catch(noop)
    const oldAgents = f.chat.ensureAgents(true, true).catch(noop)
    f.vm.retrySearch(); await flush()
    const oldSearch = f.requests.chunks.at(-1)
    const sidebar = deferred()
    void sidebar.promise.then(row => f.menu.updatemenuArr(row))
    assert.equal(f.chat.rawKnowledgeBases[0].id, 'own')
    if (change === 'tenant') f.auth.setSelectedTenant(2)
    else f.auth.setUser({ id: 'bob', username: 'Bob' })
    assert.equal(f.vm.knowledgeBases.length, 0)
    assert.equal(f.vm.sessionMatches.length, 0)
    const calls = f.requests.sharedKbs.length
    await f.advance(99)
    assert.equal(f.requests.sharedKbs.length, calls)
    await f.advance(1)
    // Invalidated in-flight requests queue exactly one current-context request.
    for (const name of ['ownKbs', 'sharedKbs', 'ownAgents', 'sharedAgents']) f.requests[name].at(-1).resolve(ok(name === 'sharedKbs' ? [shared('old-shared')] : name === 'sharedAgents' ? [sharedAgent('old-shared-agent')] : [kb('old')]))
    await flush(); await flush()
    assert.equal(f.vm.knowledgeBases.length, 0)
    for (const name of ['ownKbs', 'sharedKbs', 'ownAgents', 'sharedAgents']) {
      assert.equal(f.requests[name].length, 3, `${name}: initial, old refresh, new context`)
      f.requests[name].at(-1).resolve(ok(name === 'sharedKbs' ? [shared('new-shared')] : name === 'sharedAgents' ? [sharedAgent('new-shared-agent')] : [kb('new')]))
    }
    await oldKbs; await oldAgents; await flush(); await flush()
    assert.deepEqual(Array.from(f.vm.knowledgeBases, (row: any) => row.id), ['new', 'new-shared'])
    const newSearch = f.requests.chunks.at(-1)
    newSearch.resolve(ok([{ knowledge_id: 'new-result' }]))
    await flush()
    oldSearch.resolve(ok([{ knowledge_id: 'old-result' }]))
    sidebar.resolve({ id: 'late-old', title: 'query late old session' })
    f.locale.value = 'zh'
    await flush()
    assert.equal(f.vm.fileGroups[0].knowledgeId, 'new-result')
    assert.equal(f.vm.sessionMatches.length, 0)
    assert.equal(f.vm.agents.some((row: any) => row.id === 'old'), false)
  })
}

for (const name of ['sharedKbs', 'sharedAgents']) {
  for (const response of [{ success: false, data: [] }, { success: true }, { success: true, data: {} }]) {
    test(`real ${name} rejects logical envelope ${JSON.stringify(response)} and retains no valid search scope`, async t => {
      const f = await setup(t)
      f.replies[name] = response
      const agents = name === 'sharedAgents'
      await assert.rejects(agents ? f.org.fetchSharedAgents({ force: true }) : f.org.fetchSharedKnowledgeBases({ force: true }))
      await flush()
      assert.equal(agents ? f.org.sharedAgentsStatus.valid : f.org.sharedKnowledgeBasesStatus.valid, false)
      assert.equal(agents ? f.vm.agents.length : f.vm.knowledgeBases.length, 0)
      assert.equal(agents ? f.org.sharedAgents.length : f.org.sharedKnowledgeBases.length, 1, 'other consumers retain the previous snapshot')
      f.replies[name] = ok([])
      await (agents ? f.org.fetchSharedAgents() : f.org.fetchSharedKnowledgeBases())
      await flush()
      assert.equal(agents ? f.org.sharedAgentsStatus.valid : f.org.sharedKnowledgeBasesStatus.valid, true)
    })
  }
}

test('initial strict discovery joins one in-flight read, and invalidation has one bounded shared follow-up', async t => {
  const f = await setup(t, { manual: true })
  const join1 = f.vm.ensureKbs(); const join2 = f.vm.ensureKbs()
  assert.equal(f.requests.sharedKbs.length, 1)
  f.org.invalidateOrganizationData({ sharedKnowledgeBases: true })
  await f.advance()
  assert.equal(f.requests.sharedKbs.length, 1)
  f.requests.sharedKbs[0].resolve(ok([shared('invalidated')]))
  f.requests.ownKbs[0].resolve(ok([kb()]))
  f.requests.ownAgents[0].resolve(ok([])); f.requests.sharedAgents[0].resolve(ok([]))
  await join1; await join2; await flush(); await flush()
  assert.equal(f.requests.sharedKbs.length, 2)
  f.requests.sharedKbs[1].resolve(ok([]))
  // A fresh own read is allowed; shared discovery must not queue a third read.
  f.requests.ownKbs.at(-1).resolve(ok([kb()]))
  await flush(); await f.advance()
  assert.equal(f.requests.sharedKbs.length, 2)
  assert.equal(f.vm.knowledgeScopeReady, true)
})

test('a real share action invalidates synchronously through its local function and failed refresh revokes scope', async t => {
  const f = await setup(t)
  f.vm.query = 'query'; await f.advance()
  f.manual.add('sharedKbs')
  await f.org.shareKnowledgeBase('own', { organization_id: 'org' })
  assert.equal(f.org.sharedKnowledgeBasesStatus.valid, false)
  assert.equal(f.vm.knowledgeBases.length, 0)
  f.requests.sharedKbs.at(-1).reject(new Error('Share refresh failed'))
  await flush()
  assert.equal(f.vm.hasSearched, true)
  assert.deepEqual(Array.from(f.vm.searchFailures), ['knowledge'])
  assert.equal(f.org.sharedKnowledgeBasesStatus.valid, false)
  const count = f.requests.sharedKbs.length
  await f.advance(1000)
  assert.equal(f.requests.sharedKbs.length, count, 'failed refresh does not start an automatic retry loop')
  assert.deepEqual(Array.from(f.vm.searchFailures), ['knowledge'])
})

test('background progress updates and agent-only invalidation preserve completed KB hits and requests', async t => {
  const f = await setup(t)
  f.replies.chunks = ok([{ knowledge_id: 'result' }])
  f.vm.query = 'query'; await f.advance()
  assert.equal(f.vm.fileGroups[0].knowledgeId, 'result')
  const calls = f.requests.chunks.length
  f.replies.ownKbs = ok([{ ...kb(), processing_count: 9, content_updated_at: '2026-12-01T00:00:00Z' }])
  await f.chat.ensureKnowledgeBases(true, true); await flush()
  f.chat.invalidate('agents'); await f.advance()
  assert.equal(f.vm.fileGroups[0].knowledgeId, 'result')
  assert.equal(f.requests.chunks.length, calls)
  f.chat.rawKnowledgeBases[0].name = 'Renamed'
  await flush(); await f.advance()
  assert.equal(f.requests.chunks.length, calls + 1)
})

test('logout while open cancels debounce and all queued authenticated endpoint calls', async t => {
  const f = await setup(t)
  f.vm.query = 'query'
  f.auth.logout()
  const counts = JSON.stringify(Object.fromEntries(Object.entries(f.requests).map(([key, values]) => [key, (values as any[]).length])))
  await f.vm.ensureKbs(); await f.vm.ensureAgents(); f.vm.retrySearch()
  await f.advance(1000)
  assert.equal(JSON.stringify(Object.fromEntries(Object.entries(f.requests).map(([key, values]) => [key, (values as any[]).length]))), counts)
  assert.equal(f.vm.knowledgeBases.length, 0)
  assert.equal(f.vm.agents.length, 0)
})

test('current-scope endpoint authorization failures remain visible without broadening discovery', async t => {
  const f = await setup(t)
  f.scope.value = ['restricted']
  f.manual.add('chunks'); f.manual.add('files')
  f.vm.query = 'query'; await f.advance()
  f.requests.chunks.at(-1).reject(new Error('403 forbidden'))
  f.requests.files.at(-1).reject(new Error('403 forbidden'))
  await flush()
  assert.deepEqual(Array.from(f.vm.searchFailures).sort(), ['files', 'knowledge'])
  assert.equal(f.requests.messages.length, 0)
  assert.deepEqual(Array.from(f.requests.chunks.at(-1).args[0].knowledge_base_ids), ['restricted'])
})


test('logout prevents API calls from queued forced real-store follow-ups', async t => {
  const f = await setup(t)
  for (const name of ['ownKbs', 'sharedKbs', 'ownAgents', 'sharedAgents']) f.manual.add(name)
  const oldKb = f.chat.ensureKnowledgeBases(true, true).catch(noop)
  const oldAgents = f.chat.ensureAgents(true, true).catch(noop)
  f.chat.invalidate('knowledgeBases', 'agents')
  f.org.invalidateOrganizationData({ sharedKnowledgeBases: true, sharedAgents: true })
  const queuedKb = f.vm.ensureKbs()
  const queuedAgents = f.vm.ensureAgents()
  f.auth.logout()
  const counts = Object.fromEntries(Object.entries(f.requests).map(([key, values]) => [key, (values as any[]).length]))
  for (const name of ['ownKbs', 'sharedKbs', 'ownAgents', 'sharedAgents']) f.requests[name].at(-1).resolve(ok([]))
  await oldKb; await oldAgents; await queuedKb; await queuedAgents
  await flush(); await f.advance(1000)
  assert.deepEqual(Object.fromEntries(Object.entries(f.requests).map(([key, values]) => [key, (values as any[]).length])), counts)
})

test('KB-only invalidation preserves agents, and an access change rejects pending old-scope search results', async t => {
  const f = await setup(t)
  f.manual.add('chunks')
  f.vm.query = 'query'; await f.advance()
  const old = f.requests.chunks.at(-1)
  f.chat.invalidate('knowledgeBases')
  assert.equal(f.vm.agents.length, 2)
  f.replies.ownKbs = ok([kb('new-access')])
  await f.advance()
  old.resolve(ok([{ knowledge_id: 'revoked-result' }]))
  await flush()
  assert.equal(f.vm.fileGroups.length, 0)
  const current = f.requests.chunks.at(-1)
  assert.ok(current !== old)
  assert.deepEqual(Array.from(current.args[0].knowledge_base_ids), ['new-access', 'shared'])
  current.resolve(ok([{ knowledge_id: 'current-result' }]))
  await flush()
  assert.equal(f.vm.fileGroups[0].knowledgeId, 'current-result')
})

for (const resource of ['sharedKbs', 'sharedAgents']) {
  test(`new-context logical ${resource} failure cannot republish retained old refs`, async t => {
    const f = await setup(t)
    f.replies[resource] = { success: false }
    f.auth.setSelectedTenant(2)
    f.vm.query = 'query'
    await f.advance(); await flush()
    if (resource === 'sharedKbs') {
      assert.equal(f.vm.knowledgeBases.length, 0)
      assert.equal(f.org.sharedKnowledgeBasesStatus.valid, false)
      assert.deepEqual(Array.from(f.vm.searchFailures), ['knowledge'])
      assert.equal(f.requests.chunks.length, 0)
    } else {
      assert.equal(f.vm.agents.length, 0)
      assert.equal(f.org.sharedAgentsStatus.valid, false)
    }
  })
}


for (const name of ['ownKbs', 'ownAgents']) {
  test(`real ${name} rejects malformed owned snapshots and accepts an explicit empty array`, async t => {
    const f = await setup(t)
    f.replies[name] = { success: false, data: [] }
    await assert.rejects(name === 'ownKbs' ? f.chat.ensureKnowledgeBases(true, true) : f.chat.ensureAgents(true, true))
    await flush()
    assert.equal(name === 'ownKbs' ? f.chat.knowledgeBasesStatus.valid : f.chat.agentsStatus.valid, false)
    assert.equal(name === 'ownKbs' ? f.vm.knowledgeBases.length : f.vm.agents.length, 0)
    f.replies[name] = ok([])
    await (name === 'ownKbs' ? f.chat.ensureKnowledgeBases(false, true) : f.chat.ensureAgents(false, true))
    await flush()
    assert.equal(name === 'ownKbs' ? f.chat.knowledgeBasesStatus.valid : f.chat.agentsStatus.valid, true)
  })
}

test('actual palette guards retain temporary scope, clear authoritative revocation, and close source/settings only on identity changes', async t => {
  const f = await setup(t)
  const { descriptor } = parse(readFileSync(new URL('../GlobalCommandPalette.vue', import.meta.url), 'utf8'))
  const script = descriptor.scriptSetup!.content
  const ast = ts.createSourceFile('palette.ts', script, ts.ScriptTarget.Latest, true, ts.ScriptKind.TS)
  const guards = ast.statements.filter(node => ts.isExpressionStatement(node) && ts.isCallExpression(node.expression) && node.expression.expression.getText(ast) === 'watch' &&
    (node.getText(ast).includes('knowledgeScopeReady') || node.getText(ast).includes('sourceTarget.value = null'))).map(node => node.getText(ast)).join('\n')
  const state = {
    authStore: f.auth, activeKbScope: vue.ref<any>({ id: 'shared', name: 'Shared' }), selectedKey: vue.ref<string | null>('selected'),
    sourceTarget: vue.ref<any>({ knowledgeId: 'old' }), settingsVisible: vue.ref(true),
    knowledgeBases: vue.computed(() => f.vm.knowledgeBases), knowledgeScopeReady: vue.computed(() => f.vm.knowledgeScopeReady),
  }
  const effect = vue.effectScope(); t.after(() => effect.stop())
  effect.run(() => f.fixture.evaluate(`import { watch } from 'vue'; import { authStore, activeKbScope, selectedKey, sourceTarget, settingsVisible, knowledgeBases, knowledgeScopeReady } from 'guard-state'; ${guards}`, { vue, 'guard-state': state }))
  f.chat.invalidate('knowledgeBases')
  assert.equal(state.activeKbScope.value.id, 'shared', 'temporary preload emptiness does not revoke scope')
  f.replies.sharedKbs = ok([])
  await f.advance(); await flush()
  assert.equal(state.activeKbScope.value, null, 'loaded authoritative catalog clears revoked scope')
  f.auth.setUser({ id: 'alice', username: 'Renamed Alice' })
  assert.equal(state.sourceTarget.value.knowledgeId, 'old', 'same-identity auth refresh preserves source panel')
  assert.equal(state.settingsVisible.value, true)
  f.auth.setSelectedTenant(2)
  assert.equal(state.sourceTarget.value, null)
  assert.equal(state.settingsVisible.value, false)
  assert.equal(state.selectedKey.value, null)
})
