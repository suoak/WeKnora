import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test, { type TestContext } from 'node:test'
import * as vue from 'vue'
import { createSSRApp, h } from 'vue'
import { renderToString } from '@vue/server-renderer'
import { compileScript, parse } from '@vue/compiler-sfc'
import { fixture, flush } from '../../test-utils/vueFixture.ts'
import { assetMessagesZh } from '../../i18n/assetMessages.ts'
import * as knowledgeAssetErrors from '../../utils/knowledgeAssetErrors.ts'

const componentUrl = new URL('./KnowledgeRecycleBin.vue', import.meta.url)

function deferred<T = any>() {
  let resolve!: (value: T) => void
  let reject!: (reason?: unknown) => void
  const promise = new Promise<T>((yes, no) => { resolve = yes; reject = no })
  return { promise, resolve, reject }
}

const translate = (key: string, params?: Record<string, unknown>) => {
  const value = (assetMessagesZh as Record<string, string>)[key.replace(/^assets\./, '')] ?? key
  return params ? value.replace(/\{(\w+)\}/g, (_, name) => String(params[name] ?? '')) : value
}

function notApplicable(reason?: string) {
  return {
    status: 403,
    error: {
      code: 1002,
      message: '当前无权操作此个人知识库',
      ...(reason ? { details: { reason } } : {}),
    },
  }
}

interface ApiOverrides {
  listDocs?: (query: any) => Promise<any>
  listPersonal?: (query: any) => Promise<any>
  restoreDoc?: (entries: any[], id: string) => Promise<any>
  restorePersonal?: (id: string, op: string) => Promise<any>
}

function mountBin(t: TestContext, options: {
  query?: Record<string, any>
  role?: string
  tenantId?: number
  isSystemAdmin?: boolean
  api?: ApiOverrides
} = {}) {
  const f = fixture(t)
  const route = vue.reactive({
    query: { ...(options.query || {}) } as Record<string, any>,
    path: '/platform/knowledge-assets',
  })
  const replacements: any[] = []
  const router = {
    replace: async (target: any) => {
      replacements.push(target)
      route.query = target.query ? { ...target.query } : {}
    },
  }
  const auth = vue.reactive({
    effectiveTenantId: options.tenantId ?? 1,
    currentTenantRole: options.role ?? 'owner',
    isSystemAdmin: options.isSystemAdmin ?? false,
  })
  const docCalls: any[] = []
  const personalCalls: any[] = []
  const restoredDocs: any[] = []
  const restoredPersonal: any[] = []
  const messages: Array<{ type: string; text: string }> = []
  const overrides = options.api || {}
  const api = {
    listDocs: async (query: any) => {
      docCalls.push({ ...query })
      return overrides.listDocs
        ? await overrides.listDocs(query)
        : { success: true, data: { items: [], total: 0, page: 1, page_size: 20 } }
    },
    listPersonal: async (query: any) => {
      personalCalls.push({ ...query })
      return overrides.listPersonal
        ? await overrides.listPersonal(query)
        : { success: true, data: { items: [], total: 0, page: 1, page_size: 20 } }
    },
    restoreDoc: async (entries: any[], operationId: string) => {
      restoredDocs.push({ entries, operationId })
      return overrides.restoreDoc ? await overrides.restoreDoc(entries, operationId) : { success: true }
    },
    restorePersonal: async (id: string, operationId: string) => {
      restoredPersonal.push({ id, operationId })
      return overrides.restorePersonal ? await overrides.restorePersonal(id, operationId) : { success: true }
    },
  }
  const harness = f.component(componentUrl, {
    vue,
    'vue-i18n': { useI18n: () => ({ t: translate }) },
    'vue-router': { useRoute: () => route, useRouter: () => router },
    'tdesign-vue-next': {
      MessagePlugin: {
        success: (text: string) => messages.push({ type: 'success', text }),
        error: (text: string) => messages.push({ type: 'error', text }),
      },
    },
    '@/api/knowledge-assets': {
      listRecycledKnowledge: api.listDocs,
      restoreRecycledKnowledge: api.restoreDoc,
      listPersonalKBRecovery: api.listPersonal,
      restorePersonalKB: api.restorePersonal,
    },
    '@/stores/auth': { useAuthStore: () => auth },
    '@/stores/portalEvents': { invalidatePortalAssets: () => {} },
    '@/utils/steerId': { makeSteerClientId: () => 'op-test' },
    '@/utils/knowledgeAssetErrors': knowledgeAssetErrors,
  })
  return { ...harness, route, auth, router, docCalls, personalCalls, restoredDocs, restoredPersonal, messages, replacements }
}

const personalRow = (overrides: Record<string, any> = {}) => ({
  id: 'rec-1', knowledge_base_id: 'personal-kb', tenant_id: 1, name: 'My Personal KB',
  reason: 'cleanup', trashed_at: '2026-12-22T01:00:00Z', document_count: 3,
  status: 'trashed', can_restore: true, ...overrides,
})

test('non-applicable 403 hides the personal tab silently and document scope switches do not refetch recovery-bin', async t => {
  const f = mountBin(t, {
    api: { listPersonal: async () => { throw notApplicable('not_sole_personal_owner') } },
  })
  await flush()
  await flush()
  assert.equal(f.personalCalls.length, 1)
  assert.equal(f.vm.personalTabVisible, false)
  assert.equal(f.vm.personalError, '')
  assert.equal(f.vm.activeScope, 'mine')
  assert.equal(f.docCalls.length, 1)

  f.vm.activeScope = 'space'
  await flush()
  assert.equal(f.route.query.scope, 'space')
  f.vm.activeScope = 'mine'
  await flush()
  assert.equal(f.route.query.scope, 'mine')
  assert.equal(f.personalCalls.length, 1, 'switching document scopes must not re-request recovery-bin')
})

test('applicable personal space shows the personal tab with rows and paginates independently from mine', async t => {
  const f = mountBin(t, {
    api: {
      listDocs: async (query) => {
        return { success: true, data: { items: [{
          id: 'doc-1', knowledge_id: 'k-1', knowledge_base_id: 'kb-1', title: 'Doc One',
          reason: '', trashed_at: '2026-12-22T00:00:00Z', state: 'trashed', metadata_redacted: false,
          can_restore: true, version: 1,
        }], total: 1, page: query.page, page_size: query.page_size } }
      },
      listPersonal: async (query) => (
        { success: true, data: { items: [personalRow()], total: 1, page: query.page, page_size: query.page_size } }
      ),
    },
  })
  await flush()
  await flush()
  assert.equal(f.vm.personalTabVisible, true)
  assert.deepEqual(f.vm.personalItems.map((row: any) => row.name), ['My Personal KB'])
  assert.equal(f.vm.personalItems[0].document_count, 3)
  assert.equal(f.vm.personalTotal, 1)
  assert.equal(f.vm.personalError, '')

  f.vm.activeScope = 'personal-kb'
  await flush()
  assert.equal(f.route.query.scope, 'personal-kb')
  assert.equal(f.vm.isPersonalScope, true)
  assert.equal(f.personalCalls.length, 1, 'activating the loaded tab must not refetch')

  f.vm.personalPage = 2
  await f.vm.loadPersonalRecovery()
  assert.deepEqual(f.personalCalls.at(-1), { page: 2, page_size: 20 })
  assert.equal(f.docCalls[0].scope, 'mine')

  f.vm.activeScope = 'mine'
  await flush()
  await flush()
  assert.equal(f.route.query.scope, 'mine')
  assert.equal(f.vm.page, 1)
  assert.equal(f.vm.items.length, 1)
  assert.equal(f.vm.page, 1)
})

test('genuine 500, network failure and unrelated 403 stay visible errors rather than silently hidden', async t => {
  for (const failure of [
    { status: 500, error: { code: 1007, message: '服务器内部错误' } },
    new Error('Network Error'),
    { status: 403, error: 'Forbidden: not a member of the target workspace' },
    { status: 401, message: '登录或凭据已失效' },
    { status: 403, error: { code: 1002, message: '当前无权操作此个人知识库', details: { reason: 'restore_window_denied' } } },
  ]) {
    await t.test(String((failure as any).status ?? 'network'), async child => {
      const f = mountBin(child, {
        query: { scope: 'personal-kb' },
        api: { listPersonal: async () => { throw failure } },
      })
      await flush()
      await flush()
      assert.equal(f.vm.personalTabVisible, true, 'real failure retains the personal tab')
      assert.ok(f.vm.personalError, 'real failure must surface an error')
      assert.notEqual((failure as any).message, 'network', 'network error is not swallowed')
    })
  }
})

test('legacy applicability 403 without details.reason is silent for the exact fixed message', async t => {
  const silent = mountBin(t, {
    api: { listPersonal: async () => { throw notApplicable() } },
  })
  await flush()
  await flush()
  assert.equal(silent.vm.personalTabVisible, false)
  assert.equal(silent.vm.personalError, '')
})

test('a 403 with the fixed code but a different message stays a visible error', async t => {
  const visible = mountBin(t, {
    api: { listPersonal: async () => { throw { status: 403, error: { code: 1002, message: 'Forbidden: insufficient workspace role' } } } },
  })
  await flush()
  await flush()
  assert.equal(visible.vm.personalTabVisible, true)
  assert.ok(visible.vm.personalError)
})

test('switching workspace clears stale personal rows, pagination, errors and applicability before new results arrive', async t => {
  const oldRows = deferred<any>()
  const newRows = deferred<any>()
  let calls = 0
  const f = mountBin(t, {
    api: {
      listPersonal: async (query) => {
        calls++
        return await (calls === 1 ? oldRows.promise : newRows.promise)
      },
    },
  })
  await flush()
  assert.equal(calls, 1)

  f.vm.personalPage = 3
  f.vm.personalItems = [personalRow({ name: 'Old Tenant KB' })]
  f.vm.personalTotal = 50
  f.vm.personalTabVisible = true

  f.auth.effectiveTenantId = 2
  await flush()
  assert.equal(f.vm.personalPage, 1, 'page resets on tenant switch')
  assert.equal(f.vm.personalItems.length, 0, 'stale rows are cleared')
  assert.equal(f.vm.personalTotal, 0)
  assert.equal(f.vm.personalTabVisible, false, 'applicability resets until the new probe resolves')
  assert.equal(f.vm.personalError, '')
  assert.equal(calls, 2)

  oldRows.resolve({ success: true, data: { items: [personalRow({ name: 'Late Old Tenant KB' })], total: 9 } })
  await flush()
  assert.equal(f.vm.personalItems.length, 0, 'late old-tenant response is ignored')

  newRows.resolve({ success: true, data: { items: [personalRow({ name: 'Second Space KB', tenant_id: 2, document_count: 2 })], total: 1 } })
  await flush()
  assert.equal(f.vm.personalTabVisible, true)
  assert.deepEqual(f.vm.personalItems.map((row: any) => row.name), ['Second Space KB'])
  assert.equal(f.vm.personalItems[0].document_count, 2)
})

test('deep-linked personal tab in an inapplicable workspace falls back to mine without an error', async t => {
  const f = mountBin(t, {
    query: { scope: 'personal-kb', keep: '1' },
    api: { listPersonal: async () => { throw notApplicable('not_personal_home') } },
  })
  await flush()
  await flush()
  await flush()
  assert.equal(f.route.query.scope, 'mine')
  assert.equal(f.route.query.keep, '1')
  assert.equal(f.vm.activeScope, 'mine')
  assert.equal(f.vm.personalTabVisible, false)
  assert.equal(f.vm.personalError, '')
  assert.ok(f.replacements.some(call => call.query?.scope === 'mine'))
  assert.equal(f.docCalls.at(-1).scope, 'mine')
})

test('switching to the personal tab after an inapplicable probe does not retry until explicit refresh', async t => {
  let fail = true
  const f = mountBin(t, {
    query: { scope: 'personal-kb' },
    api: {
      listPersonal: async (query) => {
        if (fail) throw notApplicable('not_personal_home')
        return { success: true, data: { items: [personalRow()], total: 1, page: query.page, page_size: query.page_size } }
      },
    },
  })
  await flush()
  await flush()
  assert.equal(f.route.query.scope, 'mine')
  assert.equal(f.personalCalls.length, 1)

  fail = false
  await f.vm.refreshCurrent()
  await flush()
  assert.equal(f.personalCalls.length, 2, 'refresh re-probes applicability when the personal tab is hidden')
  assert.equal(f.vm.personalTabVisible, true)
  assert.deepEqual(f.vm.personalItems.map((row: any) => row.name), ['My Personal KB'])
})

test('personal KB restore flow sends idempotency key and refreshes both lists', async t => {
  const restorePersonal = deferred<any>()
  const f = mountBin(t, {
    query: { scope: 'personal-kb' },
    api: {
      listPersonal: async (query) => ({
        success: true,
        data: { items: [personalRow()], total: 1, page: query.page, page_size: query.page_size },
      }),
      restorePersonal: async () => restorePersonal.promise,
    },
  })
  await flush()
  await flush()
  const entry = f.vm.personalItems[0]
  f.vm.confirmPersonalRestore(entry)
  assert.equal(f.vm.personalRestoreDialog, true)
  assert.equal(f.vm.personalPending.name, 'My Personal KB')
  const pending = f.vm.restorePersonal()
  assert.equal(f.restoredPersonal[0].id, 'rec-1')
  assert.equal(f.restoredPersonal[0].operationId, 'op-test')
  restorePersonal.resolve({ success: true })
  await pending
  await flush()
  assert.deepEqual(f.messages.at(-1), { type: 'success', text: assetMessagesZh.personalContainerRestored })
  assert.equal(f.vm.personalRestoreDialog, false)
  assert.equal(f.personalCalls.length, 2)
  assert.equal(f.docCalls.length, 0, 'personal restore refreshes only the active personal list')
})

test('template renders personal KB name and document-count headers with no stacked document table', async t => {
  const source = readFileSync(componentUrl, 'utf8')
  const { descriptor, errors } = parse(source, { filename: 'KnowledgeRecycleBin.vue' })
  assert.deepEqual(errors, [])
  const compiled = compileScript(descriptor, { id: 'recycle-bin-test', inlineTemplate: true }).content
  const component = fixture(t).evaluate(compiled, {
    vue,
    'vue-i18n': { useI18n: () => ({ t: translate }) },
    'vue-router': {
      useRoute: () => vue.reactive({ query: { scope: 'personal-kb' }, path: '/platform/knowledge-assets' }),
      useRouter: () => ({ replace: async () => {} }),
    },
    'tdesign-vue-next': { MessagePlugin: { success() {}, error() {} } },
    '@/api/knowledge-assets': {},
    '@/stores/auth': { useAuthStore: () => ({ currentTenantRole: 'owner', effectiveTenantId: 1, isSystemAdmin: false }) },
    '@/stores/portalEvents': { invalidatePortalAssets() {} },
    '@/utils/steerId': { makeSteerClientId: () => 'op' },
    '@/utils/knowledgeAssetErrors': knowledgeAssetErrors,
  }).default
  const passthrough = (name: string) => ({
    name,
    setup(_: unknown, { slots }: any) {
      return () => h('div', { class: name }, [slots.default?.(), slots['prefix-icon']?.()])
    },
  })
  const app = createSSRApp(component)
  for (const name of ['t-card', 't-button', 't-tabs', 't-tab-panel', 't-input', 't-loading', 't-alert', 't-tag', 't-pagination', 't-dialog', 't-icon']) {
    app.component(name, passthrough(name))
  }
  const html = await renderToString(app)
  assert.ok(html.includes('已删个人知识库'), 'personal tab label renders')
  assert.ok(html.includes('知识库名称'), 'personal table uses the knowledge-base name header')
  assert.ok(html.includes('文档数'), 'personal table shows the document count header')
  assert.ok(!html.includes('<th>文档</th>'), 'personal table must not reuse the single-document header')
  assert.ok(!html.includes('recycle-toolbar'), 'personal tab must not stack the single-document toolbar/table')
})
