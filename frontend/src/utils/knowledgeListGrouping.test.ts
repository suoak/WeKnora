import assert from 'node:assert/strict'
import test from 'node:test'
import { CANONICAL_KB_SECTION_ORDER, countKnowledgeBaseSections, hydrateAccessiblePinnedKnowledgeBases, isSectionStart, sortKnowledgeBaseGroups, type KnowledgeBaseSectionKey } from './knowledgeListGrouping'
import { mergeAllScopeKnowledgeBases } from '../views/knowledge/kbListMerge'

const sections: KnowledgeBaseSectionKey[] = ['sharedReadonly', 'tenantOthers', 'sharedEditable', 'mine', 'pinned']
const rows = sections.flatMap((section, index) => [
  { id: `${section}-b`, section, name: 'Bravo', content_updated_at: '2026-01-01T00:00:00Z', created_at: '2026-03-01T00:00:00Z', _pinTs: 100 - index },
  { id: `${section}-a`, section, name: 'Alpha', content_updated_at: '2026-02-01T00:00:00Z', created_at: '2026-01-01T00:00:00Z', _pinTs: index },
])
const sectionOf = (item: typeof rows[number]) => item.section
const accessors = { getName: (item: typeof rows[number]) => item.name, getUpdatedAt: (item: typeof rows[number]) => item.content_updated_at, getCreatedAt: (item: typeof rows[number]) => item.created_at }
for (const scope of ['all', 'favorites', 'recents']) {
  for (const sort of ['name_asc', 'updated_desc', 'created_asc'] as const) {
    test(`${scope} has canonical boundaries and preserves selected ${sort} within mixed groups`, () => {
      const sorted = sortKnowledgeBaseGroups(rows, sort, sectionOf, CANONICAL_KB_SECTION_ORDER, accessors)
      const headings = sorted.filter((_, index) => isSectionStart(sorted, index, sectionOf)).map(sectionOf)
      assert.deepEqual(headings, CANONICAL_KB_SECTION_ORDER)
      for (const section of CANONICAL_KB_SECTION_ORDER) {
        assert.ok(sorted.filter(row => row.section === section)[0].id.endsWith('-a'))
      }
      const collapsed = new Set<KnowledgeBaseSectionKey>(['sharedReadonly', 'mine'])
      const visible = sorted.filter(row => !collapsed.has(sectionOf(row)))
      const counts = countKnowledgeBaseSections(sorted, sectionOf)
      assert.equal(visible.length, 6)
      assert.equal(counts.sharedReadonly, 2)
      assert.equal(counts.mine, 2)
      assert.equal(headings.length, 5, 'collapsed sections retain their headings')
    })
  }
}
test('boundaries work even with a shared or teammate predecessor and absent sections', () => {
  const mixed = [rows[0], rows[2], rows[4], rows[6]]
  assert.deepEqual(mixed.map((_, i) => isSectionStart(mixed, i, sectionOf)), [true, true, true, true])
  assert.equal(isSectionStart([], 0, sectionOf), false)
})
test('All and pin counts use unique accessible hydrated resources and retain ghost pins in storage', () => {
  const owned = [{ id: 'own', name: 'Own' }]
  const shared = [
    { knowledge_base: { id: 'own' }, permission: 'viewer', shared_at: '', share_id: 's1' },
    { knowledge_base: { id: 'share' }, permission: 'viewer', shared_at: '', share_id: 's2' },
    { knowledge_base: { id: 'share' }, permission: 'editor', shared_at: '', share_id: 's3' },
    { knowledge_base: null, permission: 'viewer', shared_at: '', share_id: 'deleted' },
  ]
  const index = new Map(mergeAllScopeKnowledgeBases(owned, shared, 'user').map(kb => [kb.id, kb]))
  assert.equal(index.size, 2)
  const pins = [
    { type: 'kb', id: 'share', ts: 4 }, { type: 'kb', id: 'own', ts: 3 },
    { type: 'kb', id: 'own', ts: 2 }, { type: 'kb', id: 'deleted', ts: 1 },
    { type: 'kb', id: '', ts: 1 }, { type: 'kb', id: 'unknown', ts: 1 },
    { type: 'agent', id: 'own', ts: 1 },
  ]
  const snapshot = JSON.stringify(pins)
  const hydrated = hydrateAccessiblePinnedKnowledgeBases(pins, index)
  assert.deepEqual(hydrated.map(kb => kb.id), ['share', 'own'])
  assert.equal(hydrated[0].permission, 'editor')
  assert.equal(JSON.stringify(pins), snapshot)
})
