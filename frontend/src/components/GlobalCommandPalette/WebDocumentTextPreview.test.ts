import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import * as vue from 'vue'
import { parse } from '@vue/compiler-sfc'
import { renderToString } from '@vue/server-renderer'
import * as contentTime from '../../utils/knowledgeContentTime'
import { fixture, flush } from '../../test-utils/vueFixture'

function deferred() {
  let resolve!: (value: any) => void
  const promise = new Promise<any>(done => { resolve = done })
  return { promise, resolve }
}

test('real parsed preview rejects old-user output, passes the hit locator and clears on logout', async t => {
  const f = fixture(t)
  const auth = vue.reactive({ user: { id: 'alice' }, effectiveTenantId: 1, isLoggedIn: true })
  const requests: Array<ReturnType<typeof deferred> & { args: unknown[] }> = []
  const view = f.component(new URL('./WebDocumentTextPreview.vue', import.meta.url), {
    '@/stores/auth': { useAuthStore: () => auth },
    '@/utils/knowledgeContentTime': contentTime,
    '@/api/web-document-search': { previewWebDocument(...args: unknown[]) {
      const request = { ...deferred(), args }; requests.push(request); return request.promise
    } },
  }, { documentId: 'document', hitId: 'exact-hit' })
  assert.deepEqual(requests[0].args, ['document', 'exact-hit'])
  auth.effectiveTenantId = 2
  requests[0].resolve({ success: true, data: { document: { title: 'old secret' }, chunks: [] } })
  await flush()
  assert.equal(view.vm.document, null)
  const original = '<img src=x onerror=alert(1)> original text'
  requests.at(-1)!.resolve({ success: true, data: {
    document: { knowledge_id: 'document', title: 'Current', content_updated_at: '2026-11-03T04:05:06Z', content_updated_at_source: 'document_added' },
    chunks: [{ chunk_id: 'exact-hit', snippet: original }], meta: { partial: true },
  } })
  await flush()
  assert.equal(view.vm.document.title, 'Current')
  assert.equal(view.vm.chunks[0].snippet, original)
  assert.equal(view.vm.partial, true)
  assert.match(view.vm.contentTime, /文档添加时间.*2026-11-03 12:05/)
  auth.effectiveTenantId = 3
  requests.at(-1)!.resolve({ success: true, data: {
    document: { knowledge_id: 'document', title: 'Current' },
    chunks: [{ chunk_id: 'exact-hit', snippet: original }],
    meta: { partial: true, reasons: ['content_time_unavailable'] },
  } })
  await flush()
  assert.equal(view.vm.partial, false, 'optional clock failure does not claim the original body is incomplete')
  assert.equal(view.vm.clockUnavailable, true)
  assert.equal(view.vm.chunks[0].snippet, original)
  auth.isLoggedIn = false
  assert.equal(view.vm.document, null)
  assert.equal(view.vm.chunks.length, 0)
  assert.equal(view.vm.loading, false)
  assert.equal(view.vm.clockUnavailable, false)
  const source = readFileSync(new URL('./WebDocumentTextPreview.vue', import.meta.url), 'utf8')
  assert.ok(source.includes('v-text="chunk.snippet"'))
  assert.ok(!source.includes('v-html'))
})

test('actual parsed preview template renders known time, workspace and original body as text', async () => {
  const { descriptor } = parse(readFileSync(new URL('./WebDocumentTextPreview.vue', import.meta.url), 'utf8'))
  const app = vue.createSSRApp({
    template: descriptor.template!.content,
    data: () => ({ loading: false, failed: false, clockUnavailable: false, partial: false,
      document: { title: 'Document', workspace: '<img src=x>Workspace', knowledge_base_name: 'KB' },
      contentTime: '文档添加时间：2026-11-03 12:05（北京时间）', hitId: 'hit',
      chunks: [{ chunk_id: 'hit', snippet: '<script>original body</script>' }],
    }),
  })
  app.component('TLoading', { template: '<span />' })
  const html = await renderToString(app)
  assert.ok(html.includes('文档添加时间：2026-11-03 12:05'))
  assert.ok(html.includes('&lt;img src=x&gt;Workspace'))
  assert.ok(html.includes('&lt;script&gt;original body&lt;/script&gt;'))
  assert.ok(!html.includes('<img'))
  assert.ok(!html.includes('<script>'))
})
