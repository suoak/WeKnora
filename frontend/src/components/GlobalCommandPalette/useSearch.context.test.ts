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
async function setup(t: TestContext, options: { debounceMs?: number; manual?: boolean; componentLinkage?: boolean; unifiedDocuments?: boolean; agentsEnabled?: boolean } = {}) {
  const f = fixture(t)
  const p = pinia.createPinia(); pinia.setActivePinia(p)
  t.after(() => pinia.disposePinia(p))
  t.mock.method(console, 'error', noop)
  const locale = vue.ref('en')
  const i18n = { global: { locale, t: (key: string) => `${locale.value}:${key}` } }
  const stores: Record<string, any> = {}
  const requests: Record<string, any[]> = { ownKbs: [], sharedKbs: [], ownAgents: [], sharedAgents: [], chunks: [], files: [], messages: [], documents: [] }
  const manual = new Set(options.manual ? Object.keys(requests) : [])
  const replies: Record<string, any> = { ownKbs: ok([kb()]), sharedKbs: ok([shared()]), ownAgents: ok([{ id: 'agent', name: 'agent' }]), sharedAgents: ok([sharedAgent()]), chunks: ok([]), files: ok([]), messages: { success: true, data: { items: [], total: 0 } } }
  const network = (name: string) => (...args: any[]) => {
    const request = { ...deferred(), args, context: [stores.auth?.user?.id, stores.auth?.effectiveTenantId] }
    requests[name].push(request)
    if (!manual.has(name)) {
      if (replies[name] instanceof Error) request.reject(replies[name])
      else request.resolve(replies[name])
    }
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
  const module = load('./useSearch.ts', { '@/stores/menu': { useMenuStore: () => stores.menu }, '@/api/knowledge-base': knowledgeApi, '@/api/web-document-search': { searchWebDocuments: network('documents') }, '@/api/chat-history': { searchMessages: network('messages') } })
  const scope = vue.ref<string[]>([])
  const enabled = vue.ref(true)
  const agentsEnabled = vue.ref(options.agentsEnabled ?? true)
  const mounted = f.mount({ setup: () => {
    if (!options.componentLinkage) return module.useCmdkSearch({ unifiedDocuments: options.unifiedDocuments, debounceMs: options.debounceMs ?? 100, lockedKbIds: () => scope.value, enabled: () => enabled.value, agentsEnabled: () => agentsEnabled.value })
    // Execute the real component scope ref, useCmdkSearch options, label watcher
    // and explicit clear action together; the composable and endpoints are real.
    const { descriptor } = parse(readFileSync(new URL('../GlobalCommandPalette.vue', import.meta.url), 'utf8'))
    const ast = ts.createSourceFile('palette.ts', descriptor.scriptSetup!.content, ts.ScriptTarget.Latest, true, ts.ScriptKind.TS)
    const statements = ast.statements.filter(node => {
      if (ts.isVariableStatement(node)) return node.declarationList.declarations.some(decl => ['activeKbScope', 'scopeDismissed', 'clearKbScope', 'webDocumentId', 'webDocumentHitId', 'closeWebDocumentPreview'].includes(decl.name.getText(ast)) || (decl.initializer && ts.isCallExpression(decl.initializer) && decl.initializer.expression.getText(ast) === 'useCmdkSearch'))
      return ts.isExpressionStatement(node) && node.getText(ast).startsWith('watch(') && node.getText(ast).includes('list.find((k) => k.id === activeKbScope')
    }).map(node => node.getText(ast)).join('\n')
    const linked = f.evaluate(`import { ref, watch, nextTick } from 'vue'; const inputRef = ref(null); import { useCmdkSearch, open, deploymentCapabilities } from 'link'; ${statements}; export const state = { query, loading, hasSearched, searchFailures, retrySearch, partial, hasMoreFiles, fileGroups, messageGroups, knowledgeBases, agentMatches, sessionMatches, totalChunks, totalMessages, clearResults, activeKbScope, clearKbScope, webDocumentId, webDocumentHitId, closeWebDocumentPreview };`, { vue, link: { useCmdkSearch: (input: any) => module.useCmdkSearch({ ...input, unifiedDocuments: options.unifiedDocuments ?? false }), open: enabled, deploymentCapabilities: { isSupported: () => agentsEnabled.value } } })
    return linked.state
  } })
  await flush()
  const advance = async (ms = options.componentLinkage ? 350 : options.debounceMs ?? 100) => { t.mock.timers.tick(ms); await flush() }
  return { ...mounted, auth: stores.auth, org: stores.org, chat: stores.chat, menu: stores.menu, locale, requests, replies, manual, advance, scope, enabled, agentsEnabled, fixture: f }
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
      await assert.rejects(agents ? f.org.fetchSharedAgents({ force: true, strict: true }) : f.org.fetchSharedKnowledgeBases({ force: true, strict: true }))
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

test('actual palette guards retain explicit scope and close source/settings only on identity changes', async t => {
  const f = await setup(t)
  const { descriptor } = parse(readFileSync(new URL('../GlobalCommandPalette.vue', import.meta.url), 'utf8'))
  const script = descriptor.scriptSetup!.content
  const ast = ts.createSourceFile('palette.ts', script, ts.ScriptTarget.Latest, true, ts.ScriptKind.TS)
  const guards = ast.statements.filter(node => ts.isExpressionStatement(node) && ts.isCallExpression(node.expression) && node.expression.expression.getText(ast) === 'watch' &&
    (node.getText(ast).includes('list.find((k) => k.id === activeKbScope') || node.getText(ast).includes('sourceTarget.value = null'))).map(node => node.getText(ast)).join('\n')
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
  assert.equal(state.activeKbScope.value.id, 'shared', 'a discovery omission never clears an explicit scope')
  f.auth.setUser({ id: 'alice', username: 'Renamed Alice' })
  assert.equal(state.sourceTarget.value.knowledgeId, 'old', 'same-identity auth refresh preserves source panel')
  assert.equal(state.settingsVisible.value, true)
  f.auth.setSelectedTenant(2)
  assert.equal(state.sourceTarget.value, null)
  assert.equal(state.settingsVisible.value, false)
  assert.equal(state.selectedKey.value, null)
})


test('actual component chip keeps agent-carried/missing scoped IDs and 403s locked until the user clears it', async t => {
  const f = await setup(t, { componentLinkage: true })
  f.vm.activeKbScope = { id: 'carried-kb', name: 'Agent carried KB' }
  f.manual.add('chunks'); f.manual.add('files')
  f.vm.query = 'query'; await f.advance()
  assert.equal(f.vm.activeKbScope.id, 'carried-kb')
  assert.deepEqual(Array.from(f.requests.chunks.at(-1).args[0].knowledge_base_ids), ['carried-kb'])
  assert.equal(f.requests.files.at(-1).args[4].kb_id, 'carried-kb')
  assert.equal(f.requests.messages.length, 0)
  f.requests.chunks.at(-1).reject(new Error('403 forbidden'))
  f.requests.files.at(-1).reject(new Error('403 forbidden'))
  await flush()
  assert.equal(f.vm.activeKbScope.id, 'carried-kb')
  assert.deepEqual(Array.from(f.vm.searchFailures).sort(), ['files', 'knowledge'])
  const calls = f.requests.chunks.length
  f.chat.rawKnowledgeBases[0].name = 'Unrelated renamed KB'
  await flush(); await f.advance()
  assert.equal(f.requests.chunks.length, calls)
  assert.equal(f.requests.messages.length, 0)
  f.manual.delete('chunks'); f.manual.delete('files')
  f.vm.clearKbScope(); await f.advance()
  assert.equal(f.vm.activeKbScope, null)
  assert.equal(f.requests.messages.length, 1)
  assert.deepEqual(Array.from(f.requests.chunks.at(-1).args[0].knowledge_base_ids), ['own', 'shared'])
  assert.equal(f.requests.files.at(-1).args[4], undefined)
})

for (const name of ['sharedKbs', 'sharedAgents']) {
  for (const failure of [{ success: false, data: [] }, new Error('Network unavailable')]) {
    test(`${name} concurrent strict and list consumers preserve individual failure semantics (${failure instanceof Error ? 'network' : 'logical'})`, async t => {
      const f = await setup(t)
      f.manual.add(name)
      const read = (strict: boolean) => name === 'sharedKbs' ? f.org.fetchSharedKnowledgeBases({ strict }) : f.org.fetchSharedAgents({ strict })
      const before = f.requests[name].length
      const best = read(false)
      const strict = assert.rejects(read(true))
      // Representative KB-list and creator-filtered AgentList callers use real
      // stores, preserving their successful owned list despite optional shares.
      const list = name === 'sharedKbs' ? f.chat.fetchKnowledgeBasesForList({ creator: 'all' }) : f.chat.fetchAgentsForList({ creator: 'mine' })
      assert.equal(f.requests[name].length, before + 1)
      if (failure instanceof Error) f.requests[name].at(-1).reject(failure)
      else f.requests[name].at(-1).resolve(failure)
      const retained = await best
      await strict
      const owned = await list
      assert.equal(retained.length, 1)
      assert.equal(name === 'sharedKbs' ? owned[0].id : owned.data[0].id, name === 'sharedKbs' ? 'own' : 'agent')
      assert.equal(name === 'sharedKbs' ? f.org.sharedKnowledgeBasesStatus.valid : f.org.sharedAgentsStatus.valid, false)
    })
  }
}

test('strict/best-effort shared consumers remain distinct across an invalidated in-flight read', async t => {
  const f = await setup(t)
  f.manual.add('sharedKbs')
  const oldBest = f.org.fetchSharedKnowledgeBases()
  const oldStrict = assert.rejects(f.org.fetchSharedKnowledgeBases({ strict: true }))
  f.org.invalidateOrganizationData({ sharedKnowledgeBases: true })
  const freshBest = f.org.fetchSharedKnowledgeBases()
  const freshStrict = assert.rejects(f.org.fetchSharedKnowledgeBases({ strict: true }))
  const first = f.requests.sharedKbs.at(-1)
  first.resolve(ok([shared('obsolete')]))
  await oldBest; await oldStrict; await flush()
  assert.equal(f.requests.sharedKbs.length, 3)
  f.requests.sharedKbs.at(-1).reject(new Error('Fresh follow-up unavailable'))
  await freshBest; await freshStrict
  assert.equal(f.org.sharedKnowledgeBases[0].knowledge_base.id, 'shared')
  assert.equal(f.org.sharedKnowledgeBasesStatus.valid, false)
})

for (const failureKind of ['owned', 'shared']) {
  for (const action of ['new query', 'reopen', 'retry']) {
    test(`${failureKind} discovery recovers KB and agent results on ${action} without retry loops`, async t => {
      const f = await setup(t)
      f.vm.query = 'first'; await f.advance()
      const failed = failureKind === 'owned' ? ['ownKbs', 'ownAgents'] : ['sharedKbs', 'sharedAgents']
      for (const name of failed) f.replies[name] = { success: false, data: [] }
      await Promise.allSettled([f.chat.ensureKnowledgeBases(true, true), f.chat.ensureAgents(true, true)])
      await flush()
      assert.equal(f.vm.knowledgeBases.length, 0)
      assert.equal(f.vm.agentMatches.length, 0)
      f.replies.ownKbs = ok([kb('recovered-kb')]); f.replies.sharedKbs = ok([])
      f.replies.ownAgents = ok([{ id: 'recovered-agent', name: 'recovered agent' }]); f.replies.sharedAgents = ok([])
      const counts = Object.fromEntries(['ownKbs', 'sharedKbs', 'ownAgents', 'sharedAgents'].map(name => [name, f.requests[name].length]))
      if (action === 'new query') f.vm.query = 'recovered'
      if (action === 'reopen') { f.enabled.value = false; await flush(); f.enabled.value = true }
      if (action === 'retry') f.vm.retrySearch()
      await flush(); await f.advance(); await flush()
      assert.equal(f.vm.knowledgeBases[0].id, 'recovered-kb')
      assert.equal(f.chat.agents[0].id, 'recovered-agent')
      assert.deepEqual(Array.from(f.vm.searchFailures), [])
      for (const name of Object.keys(counts)) assert.equal(f.requests[name].length, counts[name] + 1, name)
      const stable = JSON.stringify(Object.fromEntries(Object.entries(f.requests).map(([name, values]) => [name, values.length])))
      await f.advance(1000)
      assert.equal(JSON.stringify(Object.fromEntries(Object.entries(f.requests).map(([name, values]) => [name, values.length]))), stable)
    })
  }
}

test('failed discovery still returns independently authorized filename/message hits with explicit failure and truncation flags', async t => {
  const f = await setup(t)
  f.replies.sharedKbs = { success: false }
  await f.org.fetchSharedKnowledgeBases({ force: true })
  f.replies.files = { success: true, has_more: true, data: [{ id: 'filename', knowledge_base_id: 'own', title: 'query file' }] }
  f.replies.messages = { success: true, data: { items: [{ session_id: 'chat', session_title: 'query chat' }], total: 5 } }
  f.vm.query = 'query'; await f.advance()
  assert.equal(f.vm.fileGroups[0].knowledgeId, 'filename')
  assert.equal(f.vm.fileGroups[0].chunks[0].match_type, 'filename')
  assert.equal(f.vm.messageGroups[0].sessionId, 'chat')
  assert.equal(f.vm.totalMessages, 5)
  assert.equal(f.vm.hasMoreFiles, true)
  assert.deepEqual(Array.from(f.vm.searchFailures), ['knowledge'])
  assert.equal(f.requests.chunks.length, 0)
  const calls = f.requests.sharedKbs.length
  await f.advance(1000)
  assert.equal(f.requests.sharedKbs.length, calls)
})

test('background discovery failure drops semantic-only content but preserves independent rows and late channel completions', async t => {
  const f = await setup(t)
  f.replies.chunks = { success: true, meta: { partial: true }, data: [{ id: 'body', knowledge_id: 'semantic', knowledge_base_id: 'own', content: 'body' }, { id: 'body-file', knowledge_id: 'filename', knowledge_base_id: 'own', content: 'body in file' }] }
  f.replies.files = { success: true, has_more: true, data: [{ id: 'filename', knowledge_base_id: 'own', title: 'query file' }] }
  f.replies.messages = { success: true, data: { items: [{ session_id: 'chat' }], total: 3 } }
  f.vm.query = 'query'; await f.advance()
  assert.equal(f.vm.fileGroups.length, 2)
  f.replies.sharedKbs = new Error('Background unavailable')
  await f.org.fetchSharedKnowledgeBases({ force: true }); await flush()
  assert.deepEqual(Array.from(f.vm.fileGroups, (row: any) => row.knowledgeId), ['filename'])
  assert.equal(f.vm.fileGroups[0].chunks[0].match_type, 'filename')
  assert.equal(f.vm.fileGroups[0].kbName, '')
  assert.equal(f.vm.totalChunks, 0)
  assert.equal(f.vm.messageGroups[0].sessionId, 'chat')
  assert.equal(f.vm.totalMessages, 3)
  assert.equal(f.vm.hasMoreFiles, true)
  assert.deepEqual(Array.from(f.vm.searchFailures), ['knowledge'])
  // A second query starts independent endpoints while discovery is pending;
  // its failed discovery must not cancel those still-valid completions.
  f.manual.add('sharedKbs'); f.manual.add('files'); f.manual.add('messages')
  f.vm.query = 'later'; await f.advance()
  f.requests.sharedKbs.at(-1).reject(new Error('Still unavailable'))
  await flush()
  f.requests.files.at(-1).resolve(ok([{ id: 'late-file', knowledge_base_id: 'own' }]))
  f.requests.messages.at(-1).resolve({ success: true, data: { items: [{ session_id: 'late-chat' }], total: 1 } })
  await flush()
  assert.equal(f.vm.fileGroups[0].knowledgeId, 'late-file')
  assert.equal(f.vm.messageGroups[0].sessionId, 'late-chat')
  assert.deepEqual(Array.from(f.vm.searchFailures), ['knowledge'])
})

for (const resource of ['ownKbs', 'sharedKbs'] as const) {
  for (const phase of ['initial', 'background'] as const) {
    test(`locked component search survives ${phase} ${resource} discovery failure`, async t => {
      const f = await setup(t, { componentLinkage: true, manual: phase === 'initial' })
      f.manual.delete('chunks')
      f.manual.delete('files')
      f.replies.chunks = {
        success: true, meta: { partial: true },
        data: [{ id: 'locked-chunk', knowledge_id: 'locked-doc', knowledge_base_id: 'carried-kb', content: 'scoped body' }],
      }
      f.vm.activeKbScope = { id: 'carried-kb', name: 'Agent carried KB' }
      f.vm.query = 'query'
      await f.advance()
      assert.equal(f.vm.fileGroups[0].knowledgeId, 'locked-doc')
      const calls = f.requests.chunks.length
      if (phase === 'initial') {
        f.requests[resource][0].reject(new Error('Catalog unavailable'))
        await flush()
      } else {
        f.replies[resource] = new Error('Catalog unavailable')
        await assert.rejects(f.chat.ensureKnowledgeBases(true, true))
        await flush()
      }
      assert.equal(f.vm.activeKbScope.id, 'carried-kb')
      assert.equal(f.vm.fileGroups[0]?.knowledgeId, 'locked-doc')
      assert.equal(f.vm.fileGroups[0].chunks[0].content, 'scoped body')
      assert.equal(f.vm.totalChunks, 1)
      assert.equal(f.vm.partial, true)
      assert.deepEqual(Array.from(f.vm.searchFailures), [])
      assert.equal(f.requests.messages.length, 0)
      await f.advance(1000)
      assert.equal(f.requests.chunks.length, calls)
    })
  }
}

test('agent invalidation clears in-flight locale and only a current-locale queued read can publish', async t => {
  const f = await setup(t)
  f.manual.add('ownAgents')
  const old = f.chat.ensureAgents(true, true).catch(noop)
  await flush()
  f.chat.invalidate('agents')
  const generation = f.chat.agentsStatus.generation
  f.locale.value = 'zh'
  assert.equal(f.chat.agentsStatus.generation, generation, 'cleared in-flight locale does not trigger a spurious own invalidation')
  const current = f.chat.ensureAgents(false, true)
  f.requests.ownAgents.at(-1).resolve(ok([{ id: 'old-locale' }]))
  await old; await flush()
  assert.equal(f.chat.agentsStatus.valid, false)
  f.requests.ownAgents.at(-1).resolve(ok([{ id: 'current-locale' }]))
  await current; await flush()
  assert.equal(f.chat.agents[0].id, 'current-locale')
  assert.equal(f.chat.agentsStatus.valid, true)
})

test('agents capability becoming available while open loads once without restarting KB search', async t => {
  const f = await setup(t, { agentsEnabled: false })
  f.vm.query = 'query'; await f.advance()
  assert.equal(f.requests.ownAgents.length, 0)
  const searches = f.requests.chunks.length
  f.agentsEnabled.value = true; await flush(); await f.advance()
  assert.equal(f.requests.ownAgents.length, 1)
  assert.equal(f.requests.sharedAgents.length, 1)
  assert.equal(f.requests.chunks.length, searches)
})


test('independent channels publish while discovery waits and obsolete semantic completion cannot resurrect content', async t => {
  const f = await setup(t)
  f.manual.add('chunks')
  f.replies.files = { success: true, has_more: true, data: [{ id: 'independent-file', knowledge_base_id: 'own' }] }
  f.replies.messages = { success: true, data: { items: [{ session_id: 'independent-chat' }], total: 7 } }
  f.vm.query = 'query'; await f.advance()
  assert.equal(f.vm.fileGroups[0].knowledgeId, 'independent-file')
  assert.equal(f.vm.messageGroups[0].sessionId, 'independent-chat')
  assert.equal(f.vm.loading, true)
  f.replies.sharedKbs = new Error('Background discovery failed')
  await f.org.fetchSharedKnowledgeBases({ force: true })
  f.requests.chunks.at(-1).resolve(ok([{ knowledge_id: 'obsolete-semantic', knowledge_base_id: 'own', content: 'stale' }]))
  await flush()
  assert.deepEqual(Array.from(f.vm.fileGroups, (row: any) => row.knowledgeId), ['independent-file'])
  assert.equal(f.vm.totalMessages, 7)
  assert.equal(f.vm.hasMoreFiles, true)
  assert.deepEqual(Array.from(f.vm.searchFailures), ['knowledge'])
  // A user may retry when the current catalog is failed; independent rows do
  // not need to wait for a pending discovery request to finish.
  f.manual.add('sharedKbs'); f.manual.delete('chunks')
  f.vm.query = 'new query'; await f.advance()
  assert.equal(f.vm.fileGroups[0].knowledgeId, 'independent-file')
  assert.equal(f.vm.messageGroups[0].sessionId, 'independent-chat')
  assert.equal(f.vm.loading, true)
  f.requests.sharedKbs.at(-1).reject(new Error('Discovery unavailable'))
  await flush()
  assert.deepEqual(Array.from(f.vm.searchFailures), ['knowledge'])
})

test('authoritative access removal drops a known old filename hit before its debounced refresh', async t => {
  const f = await setup(t)
  f.replies.files = ok([{ id: 'shared-file', knowledge_base_id: 'shared' }])
  f.vm.query = 'query'; await f.advance()
  assert.equal(f.vm.fileGroups[0].knowledgeId, 'shared-file')
  f.org.sharedKnowledgeBases = []
  assert.equal(f.vm.fileGroups.length, 0)
})


test('forced KB create/duplicate reload and all-agent list flows keep owned successes when optional shares fail', async t => {
  const f = await setup(t)
  f.replies.ownKbs = ok([kb('created-or-duplicated')])
  f.replies.sharedKbs = new Error('Optional KB shares unavailable')
  const [owned] = await Promise.all([
    f.chat.fetchKnowledgeBasesForList({ creator: 'all' }, true),
    f.org.fetchSharedKnowledgeBases({ force: true }),
  ])
  assert.equal(owned[0].id, 'created-or-duplicated')
  assert.equal(f.org.sharedKnowledgeBasesStatus.valid, false)
  f.replies.ownAgents = ok([{ id: 'new-agent', name: 'New agent' }])
  f.replies.sharedAgents = { success: false }
  const agents = await f.chat.fetchAgentsForList({ creator: 'all' }, true)
  assert.equal(agents.data[0].id, 'new-agent')
  assert.equal(f.org.sharedAgentsStatus.valid, false)
})

test('background discovery error preserves an existing message failure and filename truncation state', async t => {
  const f = await setup(t)
  f.replies.chunks = { success: true, meta: { partial: true }, data: [{ knowledge_id: 'body', knowledge_base_id: 'own' }] }
  f.replies.files = { success: true, has_more: true, data: [{ id: 'filename', knowledge_base_id: 'own' }] }
  f.replies.messages = new Error('Messages unavailable')
  f.vm.query = 'query'; await f.advance()
  assert.equal(f.vm.partial, true)
  assert.deepEqual(Array.from(f.vm.searchFailures), ['messages'])
  f.replies.sharedKbs = { success: false }
  await f.org.fetchSharedKnowledgeBases({ force: true })
  assert.equal(f.vm.fileGroups[0].knowledgeId, 'filename')
  assert.equal(f.vm.hasMoreFiles, true)
  assert.equal(f.vm.partial, false, 'discarded semantic data no longer supplies a successful partial body result')
  assert.deepEqual(Array.from(f.vm.searchFailures), ['knowledge', 'messages'])
})

const documentReply = (id: string, partial = false) => ({ success: true, data: {
  documents: [{ knowledge_id: id, knowledge_base_id: 'outside-catalog', knowledge_base_name: 'Server authorized',
    workspace: 'Another workspace', title: '<script>original text</script>', snippet: 'original body', chunk_id: 'hit' }],
  meta: { partial, truncated: partial, reasons: partial ? ['candidate_cap'] : [], has_more: partial },
} })

test('unified document channel uses server scope independently of catalog and keeps partial coverage', async t => {
  const f = await setup(t, { unifiedDocuments: true })
  f.replies.documents = documentReply('permitted', true)
  f.replies.sharedKbs = new Error('Optional catalog unavailable')
  await f.org.fetchSharedKnowledgeBases({ force: true })
  f.vm.query = 'query'; await f.advance()
  assert.deepEqual(f.requests.documents.at(-1).args, ['query', undefined])
  assert.equal(f.requests.chunks.length, 0)
  assert.equal(f.requests.files.length, 0)
  assert.equal(f.vm.fileGroups[0].knowledgeId, 'permitted')
  assert.equal(f.vm.fileGroups[0].workspace, 'Another workspace')
  assert.equal(f.vm.fileGroups[0].webDocument, true)
  assert.equal(f.vm.fileGroups[0].chunks[0].content, 'original body')
  assert.equal(f.vm.partial, true)
  assert.equal(f.vm.hasMoreFiles, true)
  assert.deepEqual(Array.from(f.vm.coverageReasons), ['candidate_cap'])
})

test('unified real-store responses reject old identities and recover through retry', async t => {
  const f = await setup(t, { unifiedDocuments: true })
  f.manual.add('documents')
  f.vm.query = 'old'; await f.advance()
  const old = f.requests.documents.at(-1)
  f.auth.setSelectedTenant(2)
  old.resolve(documentReply('old-secret'))
  await flush()
  assert.equal(f.vm.fileGroups.length, 0)
  await f.advance()
  f.requests.documents.at(-1).reject(new Error('Forbidden'))
  await flush()
  assert.ok(f.vm.searchFailures.includes('knowledge'))
  f.vm.retrySearch(); await flush()
  f.requests.documents.at(-1).resolve(documentReply('current'))
  await flush()
  assert.equal(f.vm.fileGroups[0].knowledgeId, 'current')
  assert.equal(f.vm.searchFailures.length, 0)
})

test('unified actual component current KB stays locked through 403 and missing catalogs', async t => {
  const f = await setup(t, { componentLinkage: true, unifiedDocuments: true })
  f.vm.activeKbScope = { id: 'missing-but-explicit', name: 'Selected' }
  f.replies.documents = new Error('Forbidden')
  f.vm.query = 'query'; await f.advance()
  assert.deepEqual(f.requests.documents.at(-1).args, ['query', 'missing-but-explicit'])
  assert.equal(f.vm.activeKbScope.id, 'missing-but-explicit')
  assert.equal(f.requests.messages.length, 0)
  f.vm.clearKbScope(); await f.advance()
  assert.deepEqual(f.requests.documents.at(-1).args, ['query', undefined])
})

test('unified index coverage stays a status without a failure banner', async t => {
  const f = await setup(t, { unifiedDocuments: true })
  const reply = documentReply('permitted')
  f.replies.documents = { ...reply, data: { ...reply.data, meta: { ...reply.data.meta, warnings: ['index_not_ready'] } } }
  f.vm.query = 'query'; await f.advance()
  assert.equal(f.vm.partial, false)
  assert.deepEqual(Array.from(f.vm.searchFailures), [])
  assert.deepEqual(Array.from(f.vm.coverageReasons), ['index_not_ready'])
})

test('actual palette close action clears the preview hit locator', async t => {
  const linked = await setup(t, { componentLinkage: true, unifiedDocuments: true })
  linked.vm.webDocumentId = 'document'
  linked.vm.webDocumentHitId = 'old-hit'
  linked.vm.closeWebDocumentPreview()
  assert.equal(linked.vm.webDocumentId, '')
  assert.equal(linked.vm.webDocumentHitId, '')
})
