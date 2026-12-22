import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import test from 'node:test'
import { parse as parseSfc, compileStyleAsync } from '@vue/compiler-sfc'
import { parse, NodeTypes, type ElementNode } from '@vue/compiler-dom'
import { createSSRApp } from 'vue'
import { renderToString } from '@vue/server-renderer'
import { CANONICAL_KB_SECTION_ORDER, isSectionStart, sortKnowledgeBaseGroups, countKnowledgeBaseSections, type KnowledgeBaseSectionKey } from '../../utils/knowledgeListGrouping'

const { descriptor } = parseSfc(readFileSync(new URL('./KnowledgeBaseList.vue', import.meta.url), 'utf8'))
const root = parse(descriptor.template!.content)
function findCards(nodes: readonly any[]): ElementNode | undefined {
  for (const node of nodes) {
    if (node.type !== NodeTypes.ELEMENT) continue
    if (node.props.some((p: any) => p.name === 'if' && p.exp?.content.includes("spaceSelection === 'all'"))) return node
    const result = findCards(node.children)
    if (result) return result
  }
}
const template = findCards(root.children)!.loc.source
const sectionOf = (kb: any): KnowledgeBaseSectionKey => kb.is_pinned ? 'pinned' : kb.isMine ? kb.creator_id === 'user' ? 'mine' : 'tenantOthers' : kb.permission === 'editor' ? 'sharedEditable' : 'sharedReadonly'
for (const scope of ['all', 'favorites', 'recents']) {
  test(`${scope} renders one heading per mixed section and collapse hides only its cards`, async () => {
    const rows = [
      { id: 'readonly', isMine: false, permission: 'viewer' },
      { id: 'teammate', isMine: true, creator_id: 'other' },
      { id: 'editor', isMine: false, permission: 'editor' },
      { id: 'mine', isMine: true, creator_id: 'user' },
      { id: 'pin', isMine: true, is_pinned: true },
    ].map(kb => ({ ...kb, name: kb.id, summary_model_id: 'llm', embedding_model_id: 'emb' }))
    const sorted = sortKnowledgeBaseGroups(rows, 'name_asc', sectionOf, CANONICAL_KB_SECTION_ORDER, { getName: k => k.name, getUpdatedAt: () => '', getCreatedAt: () => '' })
    const app = createSSRApp({
      template,
      data: () => ({
        spaceSelection: scope, filteredKnowledgeBases: sorted, authStore: { isLiteMode: true },
        filteredKbSectionCounts: countKnowledgeBaseSections(sorted, sectionOf),
        highlightedKbId: null, tenantSectionIconName: 'usergroup', tenantSectionLabelKey: 'tenantOthers',
      }),
      methods: {
        $t: (key: string) => key,
        kbSectionOf: sectionOf, isSectionStart,
        isKbSectionCollapsed: (key: string) => key === 'tenantOthers',
        toggleKbSection() {}, isInitialized: () => true, isWikiKb: () => false,
        handleCardClick() {}, isKbFavorited: () => false, canDuplicateKBCard: () => false,
        canManageKBCard: () => false, shouldShowResourceOriginBadge: () => false,
        kbOwnerSpaceName: () => 'Workspace', kbAccessLabel: () => 'Access',
      },
    })
    app.config.warnHandler = () => {}
    for (const name of ['TIcon', 'TPopup', 'TTooltip', 'ResourceOriginBadge', 'KnowledgeBaseContentTime', 'KbWikiBadge']) app.component(name, { template: '<span><slot /></span>' })
    const html = await renderToString(app)
    assert.equal((html.match(/role="button"/g) || []).length, 5)
    for (const section of ['pinned', 'mine', 'sharedEditable', 'sharedReadonly']) assert.ok(html.includes(`knowledgeList.sections.${section}`))
    assert.ok(html.includes('tenantOthers'))
    assert.equal((html.match(/display:none/g) || []).length, 1)
    assert.equal((html.match(/aria-expanded="false"/g) || []).length, 1)
  })
}
test('compiled generic list CSS is scoped while explicitly named teleported overlays stay global', async () => {
  for (const style of descriptor.styles) {
    const source = style.content.replaceAll("'@/components/css/", `'${fileURLToPath(new URL('../../components/css/', import.meta.url)).replaceAll('\\', '/')}`)
    const compiled = await compileStyleAsync({ source, filename: 'KnowledgeBaseList.vue', id: 'data-v-kb-test', scoped: style.scoped, preprocessLang: 'less', preprocessOptions: { paths: ['frontend/src/assets'] } })
    assert.deepEqual(compiled.errors, [])
    if (style.scoped) {
      assert.ok(compiled.code.includes('.header[data-v-kb-test]'))
      assert.ok(compiled.code.includes('.kb-card[data-v-kb-test]'))
      continue
    }
    assert.doesNotMatch(compiled.code, /(^|})\s*\.(header|kb-card|shared-kb-card)\s*[{,]/)
    assert.ok(compiled.code.includes('.shared-detail-drawer-overlay'))
  }
})
