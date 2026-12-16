import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { after, before, test } from 'node:test'
import vm from 'node:vm'
import ts from 'typescript'
import { fileURLToPath } from 'node:url'
import { computed, ref } from 'vue'
import { createServer } from 'vite'

const source = readFileSync(new URL('./index.vue', import.meta.url), 'utf8')
const forkCode = source.slice(
  source.indexOf('const FORK_PREFILL_KEY'),
  source.indexOf('async function handleFork'),
)
const rewindScopeCode = source.slice(
  source.indexOf('async function handleRewind'),
  source.indexOf('const sessionArtifacts = computed'),
)
let server
let snapshotWebKnowledgeScopeForNavigation
let restoreWebKnowledgeScopeForNavigation
let resolveWebScopeKnowledgeBaseLoadMode
let resolveWebScopeMentionLoadMode

before(async () => {
  server = await createServer({
    configFile: false,
    optimizeDeps: { noDiscovery: true, entries: [] },
    resolve: {
      alias: [{ find: '@', replacement: fileURLToPath(new URL('../..', import.meta.url)) }],
    },
    server: { middlewareMode: true, hmr: false },
    appType: 'custom',
  })
  ;({
    snapshotWebKnowledgeScopeForNavigation,
    restoreWebKnowledgeScopeForNavigation,
    resolveWebScopeKnowledgeBaseLoadMode,
    resolveWebScopeMentionLoadMode,
  } = await server.ssrLoadModule('/src/utils/webKnowledgeScopeSubmission.ts'))
})

after(async () => {
  await server?.close()
})

test('chat fork payload keeps legacy provenance and explicit scopes are restored explicitly on landing', () => {
  const sessionStorage = {
    store: new Map(),
    getItem(k) { return this.store.get(k) ?? null },
    setItem(k, v) { this.store.set(k, v) },
    removeItem(k) { this.store.delete(k) },
  }
  const settingsCalls = []
  const prefillCalls = []
  const context = {
    computed, ref,
    FORK_PREFILL_KEY: 'weknora:fork-prefill',
    sessionStorage,
    props: { embeddedMode: false, agentId: '' },
    session_id: { value: 'forked-session' },
    currentSession: { value: { last_request_state: {} } },
    inputFieldRef: { value: { prefill(text) { prefillCalls.push(text) } } },
    validateKnowledgeScope: (scope) => ({ valid: true, normalized: scope }),
    isLockedLegacyWebContext: () => false,
    restoreWebKnowledgeScopeForNavigation: (state, actions) => {
      if (!state.knowledgeScope) return false
      if (state.knowledgeScopeExplicit) actions.setExplicitKnowledgeScope(state.knowledgeScope)
      else actions.restoreLegacyKnowledgeScope(state.knowledgeScope)
      return true
    },
    useSettingsStoreInstance: {
      knowledgeScope: { mode: 'selected', tenant_ids: [1] },
      knowledgeScopeExplicit: false,
      setKnowledgeScope: (scope) => settingsCalls.push(['explicit', scope]),
      restoreLegacyKnowledgeScope: (scope) => settingsCalls.push(['legacy', scope]),
    },
  }
  const loadHelpers = (explicit) => {
    const code = forkCode.replace(
      'let forkScopeSnapshotExplicit = false',
      `let forkScopeSnapshotExplicit = ${explicit ? 'true' : 'false'}`,
    )
    return vm.runInNewContext(
      ts.transpile(`(() => {\n${code}\nreturn { stashForkLanding, applyForkLanding };\n})()`),
      context,
    )
  }

  // Legacy untouched fork: landing restores provenance as non-explicit.
  let helpers = loadHelpers(false)
  helpers.stashForkLanding('forked-session', 'legacy question', { mode: 'current_workspace' })
  const storedLegacy = JSON.parse(sessionStorage.getItem('weknora:fork-prefill'))
  assert.equal(storedLegacy.knowledgeScopeExplicit, false)
  assert.equal(helpers.applyForkLanding(), true)
  assert.deepEqual(structuredClone(settingsCalls.pop()), ['legacy', { mode: 'current_workspace' }])
  assert.deepEqual(prefillCalls, ['legacy question'])
  assert.equal(sessionStorage.getItem('weknora:fork-prefill'), null)

  // Explicit selected fork: landing restores explicit and never widens/narrows.
  helpers = loadHelpers(true)
  helpers.stashForkLanding('forked-session', 'explicit question', {
    mode: 'selected', tenant_ids: [2], knowledge_base_ids: ['kb-1'],
  })
  const storedExplicit = JSON.parse(sessionStorage.getItem('weknora:fork-prefill'))
  assert.equal(storedExplicit.knowledgeScopeExplicit, true)
  assert.equal(helpers.applyForkLanding(), true)
  assert.deepEqual(structuredClone(settingsCalls.pop()), [
    'explicit',
    { mode: 'selected', tenant_ids: [2], knowledge_base_ids: ['kb-1'] },
  ])

  // Persisted last_request_state scope wins over fork payload restore.
  helpers = loadHelpers(true)
  helpers.stashForkLanding('forked-session', 'persisted', { mode: 'selected', tenant_ids: [2] })
  context.currentSession.value = { last_request_state: { knowledge_scope: { mode: 'selected', tenant_ids: [3] } } }
  assert.equal(helpers.applyForkLanding(), true)
  assert.equal(settingsCalls.length, 0)
})

test('rewind restores legacy provenance without explicit promotion and keeps explicit scopes explicit', async () => {
  const settingsCalls = []
  const history = {
    forkInFlight: false,
    composerLocked: { value: false },
    currentSession: { value: null },
    messagesList: [],
    created_at: { value: '' },
    limit: { value: 20 },
    session_id: { value: 'session-1' },
    props: { embeddedMode: false, agentId: '' },
    rewindInFlight: { value: false },
    rewindLockSessionId: { value: '' },
    isReplying: { value: false },
    isStreaming: { value: false },
    isImRecovering: { value: false },
    historyLoading: { value: true },
    historyLoadingMore: { value: false },
    hasMoreHistory: { value: true },
    steerQueue: { value: [] },
    inputFieldRef: { value: { prefill() {} } },
    authStore: { memberships: [{ tenant_id: 1, tenant_name: 'A', role: 'admin' }], effectiveTenantId: 1, currentTenantId: 1 },
    useSettingsStoreInstance: {
      selectedAgentId: 'builtin-smart-reasoning',
      selectedAgentSourceTenantId: null,
      knowledgeScope: { mode: 'current_workspace' },
      knowledgeScopeExplicit: false,
      knowledgeScopeInvalidReason: '',
      setKnowledgeScope: (scope) => settingsCalls.push(['explicit', scope]),
      restoreLegacyKnowledgeScope: (scope) => settingsCalls.push(['legacy', scope]),
    },
    snapshotWebKnowledgeScopeForNavigation,
    isLockedLegacyWebContext: () => false,
    hasExplicitHistoricalScope: () => Boolean(
      history.currentSession.value?.last_request_state?.knowledge_scope != null ||
      history.useSettingsStoreInstance.knowledgeScopeExplicit
    ),
    rewindBlockedByOutgoingWork: () => false,
    persistedAssistantId: (m) => m.id,
    rewindSession: async () => ({ data: { workspace_reset: false } }),
    fetchMessageList: async () => ({ data: [] }),
    shouldApplyRewindLocally: () => true,
    keepMessagesThroughRewindPoint: () => [],
    canReplaceRewindTranscript: () => true,
    rewindHistoryHasMore: () => false,
    rewindPrefillText: () => '',
    rewindSkipMessage: () => '',
    rewindHttpConflictCode: () => '',
    rewindConflictI18nKey: () => '',
    handleMsgList: async () => {},
    t: (k) => k,
    console,
    MessagePlugin: { warning() {}, error() {}, success() {}, info() {} },
  }
  const handleRewind = vm.runInNewContext(
    ts.transpile(`${rewindScopeCode}\nhandleRewind`),
    history,
  )
  history.messagesList.push({ id: 'm1', role: 'user', content: 'hi' })

  // Untouched legacy: no persisted scope, explicit false -> restore legacy provenance.
  await handleRewind('m1')
  assert.deepEqual(structuredClone(settingsCalls.pop()), ['legacy', { mode: 'current_workspace' }])

  // Explicit store scope: remains explicit.
  history.useSettingsStoreInstance.knowledgeScope = { mode: 'selected', tenant_ids: [1] }
  history.useSettingsStoreInstance.knowledgeScopeExplicit = true
  history.messagesList.push({ id: 'm1', role: 'user', content: 'hi' })
  await handleRewind('m1')
  assert.deepEqual(structuredClone(settingsCalls.pop()), ['explicit', { mode: 'selected', tenant_ids: [1] }])

  // Persisted historical scope on current session: remains explicit even if store flag false.
  history.useSettingsStoreInstance.knowledgeScope = { mode: 'current_workspace' }
  history.useSettingsStoreInstance.knowledgeScopeExplicit = false
  history.currentSession.value = { last_request_state: { knowledge_scope: { mode: 'selected', tenant_ids: [1] } } }
  history.messagesList.push({ id: 'm1', role: 'user', content: 'hi' })
  await handleRewind('m1')
  assert.deepEqual(structuredClone(settingsCalls.pop()), ['explicit', { mode: 'selected', tenant_ids: [1] }])
})

test('helper edge cases stay fail-closed for known enabled/error and missing legacy callback', async () => {
  const legacyState = { knowledgeScope: { mode: 'current_workspace' }, knowledgeScopeExplicit: false }
  let explicitCalls = 0
  assert.equal(restoreWebKnowledgeScopeForNavigation(legacyState, {
    setExplicitKnowledgeScope: () => { explicitCalls++ },
  }), false)
  assert.equal(explicitCalls, 0)

  let strict = true
  const status = { value: 'idle' }
  let calls = 0
  const enabled = await resolveWebScopeKnowledgeBaseLoadMode({
    isStrictNow: () => strict,
    isSharedAgent: false,
    scopeValid: () => true,
    catalogStatus: () => status.value,
    ensureCatalogLoaded: async () => { calls++; status.value = 'ready' },
  })
  assert.equal(enabled, 'strict')
  assert.equal(calls, 1)
  assert.equal(await resolveWebScopeKnowledgeBaseLoadMode({
    isStrictNow: () => true,
    isSharedAgent: true,
    scopeValid: () => false,
    catalogStatus: () => 'ready',
    ensureCatalogLoaded: async () => { calls++ },
  }), 'stop')
  assert.equal(calls, 1)
  const mentionStop = await resolveWebScopeMentionLoadMode({
    isStrictNow: () => true,
    scopeValid: () => true,
    needsMemberships: false,
    ensureMemberships: async () => {},
    catalogStatus: () => 'error',
    ensureCatalogLoaded: async () => {},
  })
  assert.equal(mentionStop, 'stop')
})
