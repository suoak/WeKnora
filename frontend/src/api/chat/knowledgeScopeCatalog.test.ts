import assert from 'node:assert/strict'
import { after, before, test } from 'node:test'
import { fileURLToPath } from 'node:url'
import { createServer, type ViteDevServer } from 'vite'

let server: ViteDevServer
let KNOWLEDGE_SCOPE_CATALOG_PATH: string
let KnowledgeScopeCatalogError: typeof import('./knowledgeScopeCatalog').KnowledgeScopeCatalogError
let parseKnowledgeScopeCatalogResponse: typeof import('./knowledgeScopeCatalog').parseKnowledgeScopeCatalogResponse
let getKnowledgeScopeCatalog: typeof import('./knowledgeScopeCatalog').getKnowledgeScopeCatalog
let nextMockResponse: () => Promise<unknown>

before(async () => {
  const mocks: Record<string, string> = {
    '@/utils/request': `
      export async function get(url) {
        return await globalThis.__mockCatalogGet(url);
      }
    `,
  }
  server = await createServer({
    configFile: false,
    plugins: [{
      name: 'catalog-test-mock',
      enforce: 'pre',
      resolveId(id) { if (id.startsWith('\0mock:')) return id },
      load(id) { if (id.startsWith('\0mock:')) return mocks[id.slice(6)] },
    }],
    optimizeDeps: { noDiscovery: true, entries: [] },
    resolve: {
      alias: [
        ...Object.keys(mocks).map((find) => ({ find, replacement: '\0mock:' + find })),
        { find: '@', replacement: fileURLToPath(new URL('../../', import.meta.url)) },
      ],
    },
    server: { middlewareMode: true, hmr: false },
    appType: 'custom',
  })
  const mod = await server.ssrLoadModule('/src/api/chat/knowledgeScopeCatalog.ts')
  KNOWLEDGE_SCOPE_CATALOG_PATH = mod.KNOWLEDGE_SCOPE_CATALOG_PATH
  KnowledgeScopeCatalogError = mod.KnowledgeScopeCatalogError
  parseKnowledgeScopeCatalogResponse = mod.parseKnowledgeScopeCatalogResponse
  getKnowledgeScopeCatalog = mod.getKnowledgeScopeCatalog
  ;(globalThis as Record<string, unknown>).__mockCatalogGet = async () => nextMockResponse()
})

after(async () => {
  await server?.close()
  delete (globalThis as Record<string, unknown>).__mockCatalogGet
})

test('scope rollout capability requires an explicit server boolean true', () => {
  for (const value of [undefined, null, false, 'true', 1]) {
    const parsed = parseKnowledgeScopeCatalogResponse({ workspaces: [], scoped_retrieval_enabled: value })
    assert.equal(parsed.scoped_retrieval_enabled, false)
  }
  assert.equal(parseKnowledgeScopeCatalogResponse({
    success: true, data: { workspaces: [], scoped_retrieval_enabled: true },
  }).scoped_retrieval_enabled, true)
  const earlyFalse = parseKnowledgeScopeCatalogResponse({
    success: true,
    data: { workspaces: [], scoped_retrieval_enabled: false },
  })
  assert.deepEqual(earlyFalse.workspaces, [])
  assert.equal(earlyFalse.scoped_retrieval_enabled, false)
})

test('knowledge scope catalog endpoint uses authenticated session route only', () => {
  assert.equal(KNOWLEDGE_SCOPE_CATALOG_PATH, '/api/v1/sessions/knowledge-scope/catalog')
  assert.ok(!KNOWLEDGE_SCOPE_CATALOG_PATH.includes('portal'))
  assert.ok(!KNOWLEDGE_SCOPE_CATALOG_PATH.includes('spaces'))
})

test('parseKnowledgeScopeCatalogResponse accepts valid wrapped and unwrapped responses with optional capabilities', () => {
  const wrapped = parseKnowledgeScopeCatalogResponse({
    success: true,
    data: {
      workspaces: [
        {
          tenant_id: 1,
          tenant_name: 'Workspace A',
          knowledge_bases: [
            {
              id: 'kb-1',
              name: 'Docs',
              type: 'document',
              tenant_id: 1,
              capabilities: { vector: true, keyword: true, wiki: false, graph: false, faq: false },
              indexing_strategy: { vector_enabled: true, keyword_enabled: true, wiki_enabled: false },
            },
          ],
        },
      ],
    },
  })
  assert.equal(wrapped.workspaces.length, 1)
  assert.equal(wrapped.workspaces[0].knowledge_bases[0].id, 'kb-1')
  assert.deepEqual(wrapped.workspaces[0].knowledge_bases[0].capabilities, {
    vector: true,
    keyword: true,
    wiki: false,
    graph: false,
    faq: false,
  })
  assert.deepEqual(wrapped.workspaces[0].knowledge_bases[0].indexing_strategy, {
    vector_enabled: true,
    keyword_enabled: true,
    wiki_enabled: false,
  })

  const direct = parseKnowledgeScopeCatalogResponse({
    workspaces: [
      {
        tenant_id: 2,
        tenant_name: 'Workspace B',
        knowledge_bases: [],
      },
    ],
  })
  assert.equal(direct.workspaces[0].tenant_id, 2)
})

test('parseKnowledgeScopeCatalogResponse and getKnowledgeScopeCatalog fail closed on errors', async () => {
  assert.throws(() => parseKnowledgeScopeCatalogResponse(null), KnowledgeScopeCatalogError)
  assert.throws(() => parseKnowledgeScopeCatalogResponse({ success: true, data: {} }), KnowledgeScopeCatalogError)
  assert.throws(
    () => parseKnowledgeScopeCatalogResponse({
      workspaces: [{ tenant_id: 0, tenant_name: 'Bad', knowledge_bases: [] }],
    }),
    KnowledgeScopeCatalogError,
  )
  assert.throws(
    () => parseKnowledgeScopeCatalogResponse({
      workspaces: [{
        tenant_id: 1,
        tenant_name: 'A',
        knowledge_bases: [{ id: 'kb-x', name: 'X', type: 'document', tenant_id: 2 }],
      }],
    }),
    KnowledgeScopeCatalogError,
  )

  nextMockResponse = async () => {
    throw new Error('503 Service Unavailable')
  }
  await assert.rejects(() => getKnowledgeScopeCatalog(), KnowledgeScopeCatalogError)
})
