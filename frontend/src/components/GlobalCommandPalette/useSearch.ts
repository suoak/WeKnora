import { ref, watch, onMounted, onBeforeUnmount, computed } from 'vue'
import { knowledgeSemanticSearch, searchKnowledge } from '@/api/knowledge-base'
import { searchWebDocuments, type WebDocument } from '@/api/web-document-search'
import { searchMessages, type MessageSearchGroupItem } from '@/api/chat-history'
import { useOrganizationStore } from '@/stores/organization'
import { useChatResourcesStore } from '@/stores/chatResources'
import { useMenuStore } from '@/stores/menu'
import { useAuthStore } from '@/stores/auth'

export interface CmdkKb {
  id: string
  name: string
  type?: string
}

export interface CmdkAgent {
  id: string
  name: string
  description?: string
  avatar?: string
  isBuiltin: boolean
  source: 'own' | 'shared'
  orgName?: string
}

export interface CmdkSessionItem {
  id: string
  title: string
}

export interface CmdkChunk {
  id: string
  chunk_index: number
  knowledge_id: string
  knowledge_base_id: string
  knowledge_title: string
  kb_name: string
  content: string
  matched_content?: string
  match_type: 'vector' | 'keyword' | string
  score: number
}

export interface CmdkFileGroup {
  knowledgeId: string
  kbId: string
  title: string
  kbName: string
  folderPath?: string
  updatedAt?: string
  workspace?: string
  webDocument?: boolean
  chunks: CmdkChunk[]
}

export interface CmdkMsgGroup {
  sessionId: string
  sessionTitle: string
  items: MessageSearchGroupItem[]
}

/**
 * useCmdkSearch — debounced, cancellable search that fans out to
 *   • /api/v1/knowledge-search (chunks / files)
 *   • /api/v1/messages/search  (chat history)
 * and produces three client-side groups: kbs / files / messages.
 *
 * Cancellation is implemented with a monotonically-increasing request id so
 * that stale responses are dropped (AbortController is not used to keep the
 * backend API untouched).
 *
 * `lockedKbIds` is a getter returning the current scope. When it returns a
 * non-empty array, chunk search is limited to those KBs and message search
 * is skipped. Changes to the getter's return value re-trigger the search.
 */
export function useCmdkSearch(options: {
  /** First-party server-authorized combined document channel. */
  unifiedDocuments?: boolean
  /** When set, scopes knowledge search to these KBs. Re-evaluated on each search. */
  lockedKbIds?: () => string[]
  /** Whether the palette may search; closing it invalidates pending work. */
  enabled?: () => boolean
  /** How many knowledge chunks to keep after grouping; default no-cap. */
  chunkLimit?: number
  /** Debounce delay in ms. */
  debounceMs?: number
  /** 当前部署是否提供智能体路由；不提供时不发起预加载请求。 */
  agentsEnabled?: () => boolean
}) {
  const debounceMs = options.debounceMs ?? 350
  let disposed = false
  const isEnabled = () => options.enabled?.() !== false
  const query = ref('')
  const loading = ref(false)
  const hasSearched = ref(false)
  const searchFailures = ref<Array<'knowledge' | 'messages' | 'files'>>([])
  const partial = ref(false)
  const hasMoreFiles = ref(false)
  const coverageReasons = ref<string[]>([])

  // All KBs the current user can see (own + shared). Scoped per (user, tenant)
  // context generation and synced with authoritative store updates.
  const knowledgeBases = ref<CmdkKb[]>([])
  let kbsLoadingPromise: Promise<boolean> | null = null
  let kbsLoadingGeneration = -1

  // Keep filename-authorized hits separate from semantic/candidate discovery.
  // A failed catalog refresh can revoke semantic rows without erasing the
  // independently authorized filename and message channels.
  const semanticResults = ref<any[]>([])
  const filenameResults = ref<any[]>([])
  const fileGroups = computed(() => buildFileGroups(semanticResults.value, filenameResults.value))
  const messageGroups = ref<CmdkMsgGroup[]>([])
  const totalChunks = ref(0)
  const totalMessages = ref(0)

  // Agents the current user can access (own + builtin + shared via orgs).
  const agents = ref<CmdkAgent[]>([])
  let agentsLoadingPromise: Promise<void> | null = null
  let agentsLoadingGeneration = -1

  const authStore = useAuthStore()
  const chatResources = useChatResourcesStore()
  const orgStore = useOrganizationStore()
  const menuStore = useMenuStore()

  // Monotonic identity/tenant generation; every preload and search captures
  // this value so late responses from an old workspace can never overwrite state.
  let contextGeneration = 0
  let kbGeneration = 0
  let agentGeneration = 0
  const contextKey = () =>
    JSON.stringify([authStore.user?.id, authStore.effectiveTenantId, authStore.isLoggedIn])

  const isAuthenticated = () => authStore.isLoggedIn === true
  const knowledgeScopeReady = computed(() => isAuthenticated() &&
    chatResources.knowledgeBasesStatus.valid && orgStore.sharedKnowledgeBasesStatus.valid)
  const agentsReady = computed(() => isAuthenticated() &&
    chatResources.agentsStatus.valid && orgStore.sharedAgentsStatus.valid)

  const syncKnowledgeBasesFromStores = () => {
    const own: CmdkKb[] = (chatResources.rawKnowledgeBases || []).map((kb: any) => ({
      id: String(kb.id),
      name: kb.name || '',
      type: kb.type,
    }))
    const ownIds = new Set(own.map(k => k.id))
    const sharedList: CmdkKb[] = (orgStore.sharedKnowledgeBases || [])
      .filter((s: any) => s?.knowledge_base != null)
      .map((s: any) => ({
        id: String(s.knowledge_base.id),
        name: s.knowledge_base.name || '',
        type: s.knowledge_base.type,
      }))
      .filter((k: CmdkKb) => {
        if (ownIds.has(k.id)) return false
        ownIds.add(k.id)
        return true
      })
    knowledgeBases.value = [...own, ...sharedList]
  }

  const syncAgentsFromStores = () => {
    const own: CmdkAgent[] = (chatResources.agents || []).map((a: any) => ({
      id: String(a.id),
      name: a.name || '',
      description: a.description,
      avatar: a.avatar,
      isBuiltin: !!a.is_builtin,
      source: 'own',
    }))
    const ownIds = new Set(own.map(a => a.id))
    const sharedList: CmdkAgent[] = (orgStore.sharedAgents || [])
      .filter((s: any) => s?.agent != null)
      .map((s: any) => ({
        id: String(s.agent.id),
        name: s.agent.name || '',
        description: s.agent.description,
        avatar: s.agent.avatar,
        isBuiltin: !!s.agent.is_builtin,
        source: 'shared' as const,
        orgName: s.org_name,
      }))
      .filter((a: CmdkAgent) => {
        if (ownIds.has(a.id)) return false
        ownIds.add(a.id)
        return true
      })
    agents.value = [...own, ...sharedList]
  }

  const ensureKbs = async (): Promise<boolean> => {
    if (disposed || !isAuthenticated()) return false
    const gen = kbGeneration
    const context = contextGeneration
    if (knowledgeScopeReady.value) {
      syncKnowledgeBasesFromStores()
      return true
    }
    if (kbsLoadingPromise && kbsLoadingGeneration === gen) return kbsLoadingPromise
    let promise!: Promise<boolean>
    promise = (async () => {
      try {
        await chatResources.ensureKnowledgeBases(false, true)
        if (disposed || context !== contextGeneration || gen !== kbGeneration || !knowledgeScopeReady.value) return false
        syncKnowledgeBasesFromStores()
        return true
      } catch (e) {
        if (!disposed && context === contextGeneration && gen === kbGeneration) {
          console.error('[cmdk] failed to load knowledge bases', e)
        }
        return false
      } finally {
        if (kbsLoadingPromise === promise) kbsLoadingPromise = null
      }
    })()
    kbsLoadingPromise = promise
    kbsLoadingGeneration = gen
    return promise
  }

  // Derived: KB name lookup
  const getKbName = (kbId: string): string => {
    if (!kbId) return ''
    const kb = knowledgeBases.value.find(k => k.id === kbId)
    return kb?.name || ''
  }

  function buildFileGroups(chunks: any[], files: any[]): CmdkFileGroup[] {
    // Group chunks by knowledge_id.
    const fmap = new Map<string, CmdkFileGroup>()
    for (const item of chunks as any[]) {
      const kid = item.knowledge_id || 'unknown'
      if (!fmap.has(kid)) {
        fmap.set(kid, {
          knowledgeId: kid,
          kbId: item.knowledge_base_id || '',
          title: item.knowledge_title || item.knowledge_filename || kid,
          kbName: getKbName(item.knowledge_base_id),
          folderPath: item.knowledge_folder_path,
          updatedAt: item.content_updated_at,
          chunks: [],
        })
      }
      fmap.get(kid)!.chunks.push({
        id: item.id,
        chunk_index: item.chunk_index,
        knowledge_id: kid,
        knowledge_base_id: item.knowledge_base_id || '',
        knowledge_title: item.knowledge_title || '',
        kb_name: getKbName(item.knowledge_base_id),
        content: item.content || '',
        matched_content: item.matched_content,
        match_type: item.match_type || 'vector',
        score: item.score || 0,
      })
    }
    {
      for (const file of files) {
        const existing = fmap.get(file.id)
        if (existing) {
          existing.folderPath = file.folder_path
          existing.updatedAt = file.content_updated_at || existing.updatedAt
        } else {
          fmap.set(file.id, {
            knowledgeId: file.id, kbId: file.knowledge_base_id,
            title: file.title || file.file_name || file.id,
            kbName: file.knowledge_base_name || getKbName(file.knowledge_base_id),
            workspace: file.workspace, webDocument: file.web_document === true,
            folderPath: file.folder_path, updatedAt: file.content_updated_at,
            chunks: [{ id: file.chunk_id || '', chunk_index: 0, knowledge_id: file.id, knowledge_base_id: file.knowledge_base_id,
              knowledge_title: file.title || file.file_name, kb_name: getKbName(file.knowledge_base_id),
              content: file.snippet || '', match_type: file.match_type || 'filename', score: 0 }],
          })
        }
      }
    }
    return Array.from(fmap.values())

  }

  // KB name hits (client-side, works even before a remote search returns).
  const kbMatches = computed<CmdkKb[]>(() => {
    const q = query.value.trim().toLowerCase()
    if (!q) return []
    return knowledgeBases.value
      .filter(k => k.name.toLowerCase().includes(q))
      .slice(0, 4)
  })

  // Agents (own + shared). Lazily loaded & cached per context generation; no
  // backend search endpoint exists so we always filter client-side.
  const ensureAgents = async (): Promise<void> => {
    if (disposed || !isAuthenticated() || options.agentsEnabled?.() === false) return
    const gen = agentGeneration
    const context = contextGeneration
    if (agentsReady.value) {
      syncAgentsFromStores()
      return
    }
    if (agentsLoadingPromise && agentsLoadingGeneration === gen) return agentsLoadingPromise
    let promise!: Promise<void>
    promise = (async () => {
      try {
        await chatResources.ensureAgents(false, true)
        if (disposed || context !== contextGeneration || gen !== agentGeneration || !agentsReady.value) return
        syncAgentsFromStores()
      } catch (e) {
        if (!disposed && context === contextGeneration && gen === agentGeneration) {
          console.error('[cmdk] failed to load agents', e)
        }
      } finally {
        if (agentsLoadingPromise === promise) agentsLoadingPromise = null
      }
    })()
    agentsLoadingPromise = promise
    agentsLoadingGeneration = gen
    return promise
  }

  const agentMatches = computed<CmdkAgent[]>(() => {
    if (options.agentsEnabled?.() === false) return []
    const q = query.value.trim().toLowerCase()
    if (!q) return []
    return agents.value
      .filter(a => {
        const name = (a.name || '').toLowerCase()
        const desc = (a.description || '').toLowerCase()
        return name.includes(q) || desc.includes(q)
      })
      .slice(0, 5)
  })

  // Sessions: no dedicated list API; we re-use whatever menuStore already has
  // cached (the sidebar already paginates them). Good enough for "jump to a
  // session I've seen recently" — not a substitute for message-content search.
  const sessionList = computed<CmdkSessionItem[]>(() => {
    if (!isAuthenticated() || menuStore.sessionSnapshotContext !== contextKey()) return []
    const chatMenu = (menuStore.menuArr as any[]).find((m: any) => m.path === 'creatChat')
    const children = (chatMenu?.children as any[]) || []
    return children.map((c: any) => ({
      id: String(c.id || ''),
      title: c.title || '',
    }))
  })

  const sessionMatches = computed<CmdkSessionItem[]>(() => {
    const q = query.value.trim().toLowerCase()
    if (!q) return []
    // If a session already appears in the message-content group, suppress it
    // here — showing the same session title twice (once with a message hit,
    // once by title match) is noise. The message-group entry is strictly
    // more informative (it shows which message matched), so it wins.
    const coveredBySession = new Set(messageGroups.value.map(g => g.sessionId))
    return sessionList.value
      .filter(s => s.title && s.title.toLowerCase().includes(q))
      .filter(s => !coveredBySession.has(s.id))
      .slice(0, 5)
  })

  // Monotonic id to drop stale responses.
  let requestSeq = 0
  let semanticSeq = 0
  let debounceTimer: ReturnType<typeof setTimeout> | null = null

  const clearResults = () => {
    coverageReasons.value = []
    partial.value = false
    hasMoreFiles.value = false
    searchFailures.value = []
    semanticResults.value = []
    filenameResults.value = []
    messageGroups.value = []
    totalChunks.value = 0
    totalMessages.value = 0
    hasSearched.value = false
  }

  // Invalidate synchronously: Vue's default batching can hide A -> B -> A changes.
  const invalidateSearch = () => {
    requestSeq++
    semanticSeq++
    if (debounceTimer !== null) clearTimeout(debounceTimer)
    debounceTimer = null
    loading.value = false
    clearResults()
    return requestSeq
  }

  const revokeKnowledgeResults = (accessChanged: boolean, failed = false) => {
    if (options.unifiedDocuments && !accessChanged) return
    semanticSeq++
    semanticResults.value = []
    totalChunks.value = 0
    partial.value = false
    if (accessChanged) {
      filenameResults.value = []
      hasMoreFiles.value = false
    }
    if (failed && query.value.trim() && isEnabled()) {
      hasSearched.value = true
      if (!searchFailures.value.includes('knowledge')) searchFailures.value.unshift('knowledge')
    }
  }

  const isCurrent = (seq: number, gen: number) =>
    !disposed && isAuthenticated() && isEnabled() && seq === requestSeq && gen === contextGeneration

  const runSearch = async (q: string, seq: number, gen: number, retryDiscovery = true) => {
    if (!isCurrent(seq, gen)) return
    loading.value = true
    hasSearched.value = true
    searchFailures.value = []

    // Determine knowledge_base_ids for chunk search. A non-empty lockedKbIds
    // narrows the scope and also disables message search (out of scope).
    const locked = (options.lockedKbIds?.() || []).slice()
    const scoped = locked.length > 0
    if (options.unifiedDocuments) {
      coverageReasons.value = []
      const documents = (async () => {
        if (locked.length > 1) throw new Error('An exact current knowledge base is required')
        const result: any = await searchWebDocuments(q, scoped ? locked[0] : undefined)
        if (!result?.success || !Array.isArray(result.data?.documents) || !result.data?.meta) {
          throw new Error('Invalid document search response')
        }
        return result.data
      })()
      const messages = scoped ? Promise.resolve({ items: [], total: 0 }) : searchMessages({ query: q, mode: 'hybrid', limit: 30 })
        .then((result: any) => {
          if (!result?.success || !result.data || !Array.isArray(result.data.items ?? [])) throw new Error('Invalid message search response')
          return { ...result.data, items: result.data.items ?? [] }
        })
      await Promise.all([
        documents.then(result => {
          if (!isCurrent(seq, gen)) return
          semanticResults.value = []
          filenameResults.value = result.documents.filter((row: WebDocument) => !scoped || row.knowledge_base_id === locked[0])
            .map((row: WebDocument) => ({ ...row, id: row.knowledge_id, web_document: true }))
          totalChunks.value = result.documents.length
          partial.value = result.meta.partial === true || result.meta.truncated === true
          hasMoreFiles.value = result.meta.has_more === true
          coverageReasons.value = [
            ...(Array.isArray(result.meta.reasons) ? result.meta.reasons : []),
            ...(Array.isArray(result.meta.warnings) ? result.meta.warnings : []),
          ]
        }, () => {
          if (!isCurrent(seq, gen)) return
          semanticResults.value = []
          filenameResults.value = []
          partial.value = false
          hasMoreFiles.value = false
          totalChunks.value = 0
          searchFailures.value.push('knowledge')
        }),
        messages.then(result => {
          if (!isCurrent(seq, gen)) return
          const groups = new Map<string, CmdkMsgGroup>()
          for (const item of result.items as MessageSearchGroupItem[]) {
            if (!groups.has(item.session_id)) groups.set(item.session_id, { sessionId: item.session_id, sessionTitle: item.session_title || '', items: [] })
            groups.get(item.session_id)!.items.push(item)
          }
          messageGroups.value = [...groups.values()]
          totalMessages.value = result.total || result.items.length
        }, () => {
          if (!isCurrent(seq, gen)) return
          messageGroups.value = []
          totalMessages.value = 0
          searchFailures.value.push('messages')
        }),
      ])
      if (isCurrent(seq, gen)) loading.value = false
      return
    }
    const semanticGeneration = semanticSeq
    const knowledgePromise = (async () => {
      let kbIds = locked
      if (!scoped) {
        if (!retryDiscovery && !knowledgeScopeReady.value &&
          (chatResources.knowledgeBasesStatus.error || orgStore.sharedKnowledgeBasesStatus.error)) {
          throw new Error('Knowledge base discovery failed')
        }
        if (!await ensureKbs()) throw new Error('Knowledge base discovery failed')
        kbIds = knowledgeBases.value.map(k => k.id)
      }
      if (!isCurrent(seq, gen) || (!scoped && semanticGeneration !== semanticSeq)) throw new Error('Knowledge scope invalidated')
      if (!kbIds.length) return { data: [], partial: false }
      const res: any = await knowledgeSemanticSearch({ query: q, knowledge_base_ids: kbIds })
      // A nil Go slice is serialized as null, which is a valid empty result.
      if (!res?.success || (res.data !== null && !Array.isArray(res.data))) throw new Error('Invalid knowledge search response')
      return { data: res.data || [], partial: res.meta?.partial === true }
    })()

    const filesPromise = searchKnowledge(q, 0, 30, undefined, scoped ? { kb_id: locked[0] } : undefined)
      .then((res: any) => {
        if (!res?.success || (res.data !== null && !Array.isArray(res.data))) throw new Error('Invalid file search response')
        return res
      })

    const messagesPromise = scoped
      ? Promise.resolve({ items: [], total: 0 })
      : searchMessages({ query: q, mode: 'hybrid', limit: 30 })
          .then((res: any) => {
            if (!res?.success || !res.data || (res.data.items !== null && !Array.isArray(res.data.items))) {
              throw new Error('Invalid message search response')
            }
            return { ...res.data, items: res.data.items || [] }
          })

    const channelFailure = (channel: 'knowledge' | 'files' | 'messages', failed: boolean) => {
      searchFailures.value = searchFailures.value.filter(value => value !== channel)
      if (failed) searchFailures.value.push(channel)
      const order = { knowledge: 0, messages: 1, files: 2 }
      searchFailures.value.sort((left, right) => order[left] - order[right])
    }
    // Publish independently. Slow/failed discovery cannot hold healthy filename
    // or message rows behind the semantic channel, and each publication checks
    // the query/context generation before touching visible state.
    const knowledgePublication = knowledgePromise.then(result => {
      if (!isCurrent(seq, gen)) return
      if (!scoped && semanticGeneration !== semanticSeq) {
        channelFailure('knowledge', true)
        return
      }
      semanticResults.value = result.data
      totalChunks.value = result.data.length
      partial.value = result.partial
      channelFailure('knowledge', false)
    }, error => {
      if (!isCurrent(seq, gen)) return
      semanticResults.value = []
      totalChunks.value = 0
      partial.value = false
      channelFailure('knowledge', true)
      console.error('[cmdk] knowledge search failed', error)
    })
    const filesPublication = filesPromise.then(result => {
      if (!isCurrent(seq, gen)) return
      filenameResults.value = (result.data || []).filter((file: any) => !scoped || locked.includes(file.knowledge_base_id))
      hasMoreFiles.value = result.has_more === true
      channelFailure('files', false)
    }, () => {
      if (!isCurrent(seq, gen)) return
      filenameResults.value = []
      hasMoreFiles.value = false
      channelFailure('files', true)
    })
    const messagesPublication = messagesPromise.then(result => {
      if (!isCurrent(seq, gen)) return
      const groups = new Map<string, CmdkMsgGroup>()
      const items: MessageSearchGroupItem[] = result.items || []
      for (const item of items) {
        const id = item.session_id || 'unknown'
        if (!groups.has(id)) groups.set(id, { sessionId: id, sessionTitle: item.session_title || '', items: [] })
        groups.get(id)!.items.push(item)
      }
      messageGroups.value = [...groups.values()]
      totalMessages.value = result.total || items.length
      channelFailure('messages', false)
    }, error => {
      if (!isCurrent(seq, gen)) return
      messageGroups.value = []
      totalMessages.value = 0
      channelFailure('messages', true)
      console.error('[cmdk] message search failed', error)
    })
    await Promise.all([knowledgePublication, filesPublication, messagesPublication])
    if (!isCurrent(seq, gen)) return

    loading.value = false
  }

  // Compare complete scope snapshots independent of order. The sync watcher
  // still sees intermediate values from in-place multi-KB mutations; callers
  // should replace the array atomically when reordering the same set of IDs.
  const lockedSignature = () =>
    (options.lockedKbIds?.() || []).slice().sort().join(',')

  const retrySearch = () => {
    const trimmed = query.value.trim()
    if (disposed || !isAuthenticated() || !isEnabled() || !trimmed || loading.value) return
    if (debounceTimer) clearTimeout(debounceTimer)
    debounceTimer = null
    schedulePreload(false, !agentsReady.value, true)
    void runSearch(trimmed, ++requestSeq, contextGeneration)
  }

  const scheduleSearch = (preserveIndependent = false, retryDiscovery = true) => {
    let seq: number
    if (preserveIndependent) {
      seq = ++requestSeq
      if (debounceTimer !== null) clearTimeout(debounceTimer)
      debounceTimer = null
      loading.value = false
      revokeKnowledgeResults(false)
    } else {
      seq = invalidateSearch()
    }
    const gen = contextGeneration
    const trimmed = query.value.trim()
    if (!trimmed || !isCurrent(seq, gen)) return
    debounceTimer = setTimeout(() => {
      debounceTimer = null
      void runSearch(trimmed, seq, gen, retryDiscovery)
    }, debounceMs)
  }

  let preloadTimer: ReturnType<typeof setTimeout> | null = null
  let preloadKbs = false
  let preloadAgents = false
  let preloadUserInitiated = false
  const schedulePreload = (kbs: boolean, agentList: boolean, userInitiated = false) => {
    preloadKbs ||= kbs
    preloadAgents ||= agentList
    preloadUserInitiated ||= userInitiated
    if (disposed || !isAuthenticated() || !isEnabled() || preloadTimer !== null) return
    preloadTimer = setTimeout(() => {
      preloadTimer = null
      const loadKbs = preloadKbs
      const loadAgents = preloadAgents
      const retryErrors = preloadUserInitiated
      preloadUserInitiated = false
      preloadKbs = preloadAgents = false
      if (disposed || !isAuthenticated() || !isEnabled()) return
      // A nonempty unscoped query owns KB discovery; do not race a second
      // preload retry after that query has already observed a fast failure.
      if (loadKbs && (!query.value.trim() || options.lockedKbIds?.().length) &&
        (retryErrors || (!chatResources.knowledgeBasesStatus.error && !orgStore.sharedKnowledgeBasesStatus.error))) void ensureKbs()
      if (loadAgents && (retryErrors || (!chatResources.agentsStatus.error && !orgStore.sharedAgentsStatus.error))) void ensureAgents()
    }, debounceMs)
  }

  watch(contextKey, () => {
    contextGeneration++
    kbGeneration++
    agentGeneration++
    kbsLoadingPromise = null
    agentsLoadingPromise = null
    knowledgeBases.value = []
    agents.value = []
    if (preloadTimer !== null) clearTimeout(preloadTimer)
    preloadTimer = null
    preloadKbs = preloadAgents = preloadUserInitiated = false
    scheduleSearch()
    schedulePreload(true, true)
  }, { flush: 'sync' })

  watch([() => chatResources.knowledgeBasesStatus.generation, () => orgStore.sharedKnowledgeBasesStatus.generation], () => {
    kbGeneration++
    kbsLoadingPromise = null
    knowledgeBases.value = []
    revokeKnowledgeResults(true)
    scheduleSearch(true, false)
    schedulePreload(true, false)
  }, { flush: 'sync' })
  watch([() => chatResources.agentsStatus.generation, () => orgStore.sharedAgentsStatus.generation], () => {
    agentGeneration++
    agentsLoadingPromise = null
    agents.value = []
    schedulePreload(false, true)
  }, { flush: 'sync' })

  // Only authorized candidate metadata affects search. Progress/count/timestamp
  // refreshes do not discard displayed hits or restart endpoint requests.
  const kbSignature = () => {
    if (!knowledgeScopeReady.value) return ''
    const rows = new Map<string, unknown[]>()
    for (const kb of chatResources.rawKnowledgeBases) rows.set(kb.id, [kb.id, kb.name, kb.type])
    for (const share of orgStore.sharedKnowledgeBases) {
      const kb = share.knowledge_base
      if (kb && !rows.has(kb.id)) rows.set(kb.id, [kb.id, kb.name, kb.type])
    }
    return JSON.stringify([...rows.values()].sort())
  }
  watch(kbSignature, (signature, previous) => {
    if (!signature) {
      knowledgeBases.value = []
      // Explicit KB queries are authorized by their search endpoints, not by
      // this optional discovery catalog (which may omit agent-carried KBs).
      if (!options.lockedKbIds?.().length) revokeKnowledgeResults(false)
      return
    }
    syncKnowledgeBasesFromStores()
    // A local discovery attempt can publish its two stores in either order.
    // Its waiting search consumes the final combined snapshot once, rather
    // than restarting on an intermediate own/shared publication.
    if (kbsLoadingPromise) return
    if (previous && !options.lockedKbIds?.().length) {
      const currentIds = new Set(knowledgeBases.value.map(kb => kb.id))
      const removed = new Set<string>((JSON.parse(previous) as any[][]).map(row => String(row[0])).filter(id => !currentIds.has(id)))
      filenameResults.value = filenameResults.value.filter(file => !removed.has(String(file.knowledge_base_id)))
    }
    if (!options.lockedKbIds?.().length && (previous || (!loading.value && debounceTimer === null))) scheduleSearch(true, false)
  }, { flush: 'sync', immediate: true })
  watch([() => chatResources.knowledgeBasesStatus.error, () => orgStore.sharedKnowledgeBasesStatus.error], ([ownError, sharedError]) => {
    if (!(ownError || sharedError) || !isAuthenticated()) return
    knowledgeBases.value = []
    if (!options.lockedKbIds?.().length) revokeKnowledgeResults(false, true)
  }, { flush: 'sync' })
  watch([agentsReady, () => chatResources.agents, () => orgStore.sharedAgents], () => {
    if (agentsReady.value) syncAgentsFromStores()
    else agents.value = []
  }, { deep: true, immediate: true })

  watch(isEnabled, (enabled) => {
    if (enabled) schedulePreload(!knowledgeScopeReady.value, !agentsReady.value, true)
  })
  watch([query, lockedSignature, isEnabled], () => {
    scheduleSearch()
    if (query.value.trim()) schedulePreload(false, !agentsReady.value, true)
  }, { flush: 'sync' })
  watch(() => options.agentsEnabled?.(), (enabled) => {
    if (enabled !== false && isEnabled()) schedulePreload(false, true, true)
  })

  onBeforeUnmount(() => {
    disposed = true
    if (preloadTimer !== null) clearTimeout(preloadTimer)
    contextGeneration++
    invalidateSearch()
  })

  onMounted(() => {
    // Preload KB and agent lists so name matches show up instantly on first
    // keystroke. Sessions come from the menuStore (already populated by the
    // sidebar) so no extra fetch needed here.
    ensureKbs()
    if (options.agentsEnabled?.() !== false) {
      ensureAgents()
    }
  })

  return {
    coverageReasons,
    query,
    loading,
    hasSearched,
    searchFailures,
    partial,
    hasMoreFiles,
    retrySearch,
    knowledgeBases,
    knowledgeScopeReady,
    fileGroups,
    messageGroups,
    kbMatches,
    agents,
    agentMatches,
    sessionMatches,
    totalChunks,
    totalMessages,
    clearResults,
    ensureKbs,
    ensureAgents,
  }
}
