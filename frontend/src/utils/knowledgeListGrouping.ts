import {
  sortResourcesWithinGroups,
  type ResourceSortAccessors,
  type ResourceSortValue,
} from './resourceSorting'

export type KnowledgeBaseSectionKey =
  | 'pinned'
  | 'mine'
  | 'tenantOthers'
  | 'sharedByMe'
  | 'sharedEditable'
  | 'sharedReadonly'

export const CANONICAL_KB_SECTION_ORDER: readonly KnowledgeBaseSectionKey[] = [
  'pinned',
  'mine',
  'tenantOthers',
  'sharedEditable',
  'sharedReadonly',
]

export const CANONICAL_SPACE_KB_SECTION_ORDER: readonly KnowledgeBaseSectionKey[] = [
  'sharedByMe',
  'sharedEditable',
  'sharedReadonly',
]

export interface PinLikeEntry {
  type: string
  id: string
  ts: number
}

/**
 * Determine whether the item at `index` starts a new visual section.
 * Uses explicit boundary comparison against the preceding item rather than
 * assuming a fixed predecessor chain.
 */
export function isSectionStart<T, TSection extends string>(
  items: readonly T[],
  index: number,
  sectionOf: (item: T) => TSection,
): boolean {
  if (index < 0 || index >= items.length) return false
  if (index === 0) return true
  return sectionOf(items[index]) !== sectionOf(items[index - 1])
}

/**
 * Group items in a deterministic canonical section order and apply the user's
 * selected resource sort inside each section.
 */
export function sortKnowledgeBaseGroups<T, TSection extends string>(
  items: readonly T[],
  sortValue: ResourceSortValue,
  sectionOf: (item: T) => TSection,
  sectionOrder: readonly TSection[],
  accessors: ResourceSortAccessors<T>,
): T[] {
  return sortResourcesWithinGroups(items, sortValue, sectionOf, sectionOrder, accessors)
}

/**
 * Count items per canonical knowledge-base section key.
 */
export function countKnowledgeBaseSections<T>(
  items: readonly T[],
  sectionOf: (item: T) => KnowledgeBaseSectionKey,
): Record<KnowledgeBaseSectionKey, number> {
  const counts: Record<KnowledgeBaseSectionKey, number> = {
    pinned: 0,
    mine: 0,
    tenantOthers: 0,
    sharedByMe: 0,
    sharedEditable: 0,
    sharedReadonly: 0,
  }
  for (const item of items) {
    counts[sectionOf(item)]++
  }
  return counts
}

/**
 * Hydrate KB pin entries (favorites or recents) against currently accessible
 * resources. Drops unknown/deleted/revoked ghost pins and duplicate IDs without
 * mutating persisted storage.
 */
export function hydrateAccessiblePinnedKnowledgeBases<T extends Record<string, unknown>>(
  entries: readonly PinLikeEntry[],
  resourceById: ReadonlyMap<string, T>,
): Array<T & { _pinTs: number }> {
  const seen = new Set<string>()
  const hydrated: Array<T & { _pinTs: number }> = []
  for (const entry of entries) {
    if (entry.type !== 'kb' || !entry.id || seen.has(entry.id)) continue
    const resource = resourceById.get(entry.id)
    if (!resource) continue
    seen.add(entry.id)
    hydrated.push({ ...resource, _pinTs: entry.ts })
  }
  return hydrated
}
