import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import vm from 'node:vm'
import ts from 'typescript'
import { isKnownPreviewableFile } from '../utils/filePreview.ts'

const source = readFileSync(new URL('./ChatReferenceSourceView.vue', import.meta.url), 'utf8')
const block = (start: string, end: string) => source.slice(source.indexOf(start), source.indexOf(end, source.indexOf(start)))

function fixture(scoped: boolean, data: Record<string, unknown>, denied = false) {
  let messageCalls = 0
  let legacyCalls = 0
  const read = async () => {
    if (denied) throw new Error('Forbidden')
    return { data }
  }
  const context: Record<string, any> = {
    props: { target: { knowledgeScoped: scoped, knowledgeId: 'manual-C' } },
    meta: {}, sourceHash: { value: '' }, canDownloadOriginal: { value: false },
    loadVersion: 1, sourceAccessFailed: false, messageSource: () => ({ knowledgeId: 'manual-C' }),
    getMessageKnowledgeSource: async () => { messageCalls++; return read() },
    getKnowledgeDetails: async () => { legacyCalls++; return read() },
    isKnownPreviewableFile, isWebUrl: (value: string) => /^https?:\/\//i.test(value),
  }
  const code = block('async function loadMeta(', 'async function loadChunk(') +
    block('function resolveMode()', 'function buildLocate()') +
    '\nglobalThis.readMeta = loadMeta; globalThis.previewMode = resolveMode;'
  vm.runInNewContext(ts.transpileModule(code, {
    compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.None },
  }).outputText, context)
  return { context, counts: () => ({ messageCalls, legacyCalls }) }
}

test('scoped manual knowledge uses message-authorized Markdown preview without an uploaded filename', async () => {
  const { context, counts } = fixture(true, { type: 'manual', source: 'manual', title: 'CYGNUS policy' })
  await context.readMeta(1)
  assert.equal(context.meta.fileType, 'md')
  assert.equal(context.meta.fileName, 'CYGNUS policy.md')
  assert.equal(context.previewMode(), 'file')
  assert.equal(context.canDownloadOriginal.value, false)
  assert.deepEqual(counts(), { messageCalls: 1, legacyCalls: 0 })
})

test('legacy manual knowledge keeps its existing reference-list behavior', async () => {
  const { context, counts } = fixture(false, { type: 'manual', source: 'manual', title: 'Legacy policy' })
  await context.readMeta(1)
  assert.equal(context.meta.fileType, '')
  assert.equal(context.previewMode(), 'none')
  assert.deepEqual(counts(), { messageCalls: 0, legacyCalls: 1 })
})

test('FAQ knowledge is not converted into a manual file preview', async () => {
  const { context } = fixture(true, { type: 'faq', source: 'manual', title: 'FAQ' })
  await context.readMeta(1)
  assert.equal(context.meta.fileType, '')
  assert.equal(context.previewMode(), 'none')
})

test('denied scoped metadata retains the access failure and never retries a legacy endpoint', async () => {
  const { context, counts } = fixture(true, {}, true)
  await context.readMeta(1)
  assert.equal(context.sourceAccessFailed, true)
  assert.equal(context.canDownloadOriginal.value, false)
  assert.deepEqual(counts(), { messageCalls: 1, legacyCalls: 0 })
})
