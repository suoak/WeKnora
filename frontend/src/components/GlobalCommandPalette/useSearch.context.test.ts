import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test, { type TestContext } from 'node:test'
import * as vue from 'vue'
import { createPinia, defineStore, setActivePinia } from 'pinia'
import { fixture, flush } from '../../test-utils/vueFixture'

function deferred<T>() {
  let resolve!: (value: T) => void
  let reject!: (reason: Error) => void
  const promise = new Promise<T>((done, fail) => { resolve = done; reject = fail })
  return { promise, resolve, reject }
}
const source = readFileSync(new URL('./useSearch.ts', import.meta.url), 'utf8')
async function setup(t: TestContext) {
  const f = fixture(t)
  setActivePinia(createPinia())
  t.mock.method(console, 'error', () => {})
  const auth = vue.reactive({ user: { id: 'alice' }, effectiveTenantId: 'tenant-a' })
  const preloads: Array<ReturnType<typeof deferred<any[]>>> = []
  const agentPreloads: Array<ReturnType<typeof deferred<any[]>>> = []
  const searches: Array<ReturnType<typeof deferred<any>>> = []
  const resources = defineStore('context-resources', {
    state: () => ({ rawKnowledgeBases: [] as any[], agents: [] as any[], loaded: true }),
    actions: {
      async ensureKnowledgeBases() {
        const request = deferred<any[]>(); preloads.push(request)
        this.rawKnowledgeBases = await request.promise
      },
      async ensureAgents() {
        const request = deferred<any[]>(); agentPreloads.push(request)
        this.agents = await request.promise
      },
      invalidate(..._keys: string[]) { this.loaded = false },
      isLoaded(_key: string) { return this.loaded },
    },
  })()
  const menu = vue.reactive({ menuArr: [{ path: 'creatChat', children: [{ id: 'old', title: 'query old session' }] }] })
  const org = vue.reactive({
    sharedKnowledgeBases: [] as any[], sharedAgents: [] as any[],
    fetchSharedKnowledgeBases: async () => [], fetchSharedAgents: async () => [],
  })
  const mod = f.evaluate(source, {
    vue,
    '@/stores/auth': { useAuthStore: () => auth },
    '@/stores/chatResources': { useChatResourcesStore: () => resources },
    '@/stores/organization': { useOrganizationStore: () => org },
    '@/stores/menu': { useMenuStore: () => menu },
    '@/api/knowledge-base': {
      searchKnowledge: async () => ({ success: true, data: [] }),
      knowledgeSemanticSearch() { const request = deferred<any>(); searches.push(request); return request.promise },
    },
    '@/api/chat-history': { searchMessages: async () => ({ success: true, data: { items: [], total: 0 } }) },
  })
  const mounted = f.mount({ setup: () => mod.useCmdkSearch({ debounceMs: 0 }) })
  const advance = async () => { t.mock.timers.tick(1); await flush() }
  const load = async (index: number, name: string) => {
    resources.loaded = true
    preloads[index].resolve([{ id: name, name }])
    agentPreloads[index].resolve([{ id: name, name }])
    await flush()
  }
  await flush()
  return { ...mounted, auth, resources, org, menu, preloads, agentPreloads, searches, advance, load }
}
for (const change of ['user', 'tenant'] as const) {
  test(`${change} switch rejects old KB and agent preloads and accepts the new context`, async t => {
    const f = await setup(t)
    if (change === 'user') f.auth.user.id = 'bob'
    else f.auth.effectiveTenantId = 'tenant-b'
    await flush()
    assert.equal(f.preloads.length, 2)
    await f.load(0, 'old')
    assert.equal(f.vm.knowledgeBases.length, 0)
    assert.equal(f.vm.agents.length, 0)
    await f.load(1, 'new')
    assert.equal(f.vm.knowledgeBases[0].name, 'new')
    assert.equal(f.vm.agents[0].name, 'new')
  })
  test(`${change} switch clears results and rejects old search completion`, async t => {
    const f = await setup(t)
    await f.load(0, 'old')
    f.vm.query = 'query'; await f.advance()
    assert.equal(f.searches.length, 1)
    assert.equal(f.vm.sessionMatches.length, 1)
    if (change === 'user') f.auth.user.id = 'bob'
    else f.auth.effectiveTenantId = 'tenant-b'
    assert.equal(f.vm.fileGroups.length, 0)
    assert.equal(f.vm.sessionMatches.length, 0)
    f.menu.menuArr[0].children = [{ id: 'new', title: 'query new session' }]
    assert.equal(f.vm.sessionMatches[0].id, 'new')
    await flush()
    f.searches[0].resolve({ success: true, data: [{ knowledge_id: 'old' }] })
    await flush()
    assert.equal(f.vm.fileGroups.length, 0)
    await f.load(1, 'new'); await f.advance()
    f.searches[1].resolve({ success: true, data: [{ knowledge_id: 'new' }] })
    await flush()
    assert.equal(f.vm.fileGroups[0].knowledgeId, 'new')
  })
}
test('authoritative KB and agent mutations update cached names, additions, deletions and shares without reload loops', async t => {
  const f = await setup(t)
  await f.load(0, 'original')
  f.resources.rawKnowledgeBases[0].name = 'renamed'
  f.resources.agents[0].name = 'renamed agent'
  f.org.sharedKnowledgeBases = [{ knowledge_base: { id: 'shared', name: 'Shared' } }]
  await flush()
  assert.equal(f.vm.knowledgeBases[0].name, 'renamed')
  assert.equal(f.vm.agents[0].name, 'renamed agent')
  assert.equal(f.vm.knowledgeBases.length, 2)
  f.resources.rawKnowledgeBases = []
  f.org.sharedKnowledgeBases = []
  await flush()
  assert.equal(f.vm.knowledgeBases.length, 0)
  f.resources.invalidate('knowledgeBases')
  await flush()
  assert.equal(f.preloads.length, 2)
  await f.load(1, 'created')
  assert.equal(f.vm.knowledgeBases[0].name, 'created')
  await f.advance()
  assert.equal(f.preloads.length, 2)
})
test('shared discovery failures are not silently treated as a complete knowledge scope', async t => {
  const f = await setup(t)
  await f.load(0, 'original')
  f.org.fetchSharedKnowledgeBases = async () => { throw new Error('Shared unavailable') }
  f.resources.invalidate('knowledgeBases'); await flush()
  f.vm.query = 'query'; await f.advance()
  await f.load(1, 'own-only')
  await flush()
  assert.deepEqual(Array.from(f.vm.searchFailures), ['knowledge'])
  assert.equal(f.searches.length, 0)
})
