import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test, { type TestContext } from 'node:test'
import vm from 'node:vm'
import ts from 'typescript'
import * as vue from 'vue'
import * as security from './security.ts'
import * as portalEvents from '../stores/portalEvents.ts'
import {
  clearProtectedFileFailureCache,
  clearProtectedResourceSessionCache,
  hydrateProtectedFileImages,
  protectProviderImageSrcInHTML,
} from './security.ts'
import {
  setDefaultProtectedFileAccess,
  type ProtectedFileAccessContext,
} from './protectedFileAccess.ts'

export type RecordedRequest = { url: string; headers: Record<string, string> }

export function imageRoot(source: string) {
  const root: any = {
    replacement: null,
    removed: false,
    querySelectorAll: () => (root.replacement || root.removed ? [] : [img]),
  }
  const makeLink = (tag: string) => {
    const link: any = {
      tagName: tag.toUpperCase(),
      className: '',
      dataset: {},
      textContent: '',
      title: '',
      download: '',
      addEventListener() {},
      closest(selector: string) {
        return selector === 'a.protected-resource-card' ? link : null
      },
    }
    return link
  }
  const attrs: Record<string, string> = { src: source }
  const img: any = {
    alt: '资料',
    dataset: {},
    style: { display: '' },
    get src() { return attrs.src },
    set src(value: string) { attrs.src = value },
    getAttribute: (key: string) => attrs[key] || '',
    setAttribute: (key: string, value: string) => { attrs[key] = value },
    removeAttribute: (key: string) => { delete attrs[key] },
    replaceWith: (link: any) => { root.replacement = link },
    remove: () => { root.removed = true },
    ownerDocument: { createElement: (tag: string) => makeLink(tag) },
  }
  return { root, img }
}

export function pptxResponse(fileName: string, body: string) {
  return new Response(
    new Blob([body], { type: 'application/vnd.openxmlformats-officedocument.presentationml.presentation' }),
    { status: 200, headers: { 'Content-Disposition': `attachment; filename="${fileName}"` } },
  )
}

export async function flush() {
  await new Promise(resolve => setImmediate(resolve))
  await new Promise(resolve => setImmediate(resolve))
  await new Promise(resolve => setImmediate(resolve))
}

export function clickEvent(target: any, modifiers: Partial<Record<'ctrlKey' | 'metaKey' | 'shiftKey' | 'altKey', boolean>> = {}) {
  return {
    type: 'click',
    target,
    ctrlKey: modifiers.ctrlKey ?? false,
    metaKey: modifiers.metaKey ?? false,
    shiftKey: modifiers.shiftKey ?? false,
    altKey: modifiers.altKey ?? false,
    defaultPrevented: false,
    propagationStopped: false,
    preventDefault() { this.defaultPrevented = true },
    stopPropagation() { this.propagationStopped = true },
  }
}

export function hydrationEnvironment(t: TestContext, initialStorage: { token?: string; tenant?: string } = {}) {
  const originalWindow = (globalThis as any).window
  const originalFetch = globalThis.fetch
  const originalLocalStorage = Object.getOwnPropertyDescriptor(globalThis, 'localStorage')
  const originalCreateObjectURL = URL.createObjectURL
  const originalRevokeObjectURL = URL.revokeObjectURL

  clearProtectedResourceSessionCache()
  setDefaultProtectedFileAccess(null)
  clearProtectedFileFailureCache()

  const storage = new Map<string, string>()
  if (initialStorage.token) storage.set('weknora_token', initialStorage.token)
  if (initialStorage.tenant) storage.set('weknora_selected_tenant_id', initialStorage.tenant)

  Object.defineProperty(globalThis, 'localStorage', {
    configurable: true,
    writable: true,
    value: {
      getItem: (key: string) => (storage.has(key) ? storage.get(key)! : null),
      setItem: (key: string, value: string) => { storage.set(key, String(value)) },
      removeItem: (key: string) => { storage.delete(key) },
      clear: () => { storage.clear() },
    },
  })

  const clickListeners: Array<(event: any) => void> = []
  const previews: CustomEvent[] = []
  const window: any = {
    location: { origin: 'http://localhost' },
    addEventListener(type: string, listener: (event: any) => void) {
      if (type === 'click') clickListeners.push(listener)
    },
    dispatchEvent(event: any) {
      if (event.type === 'weknora:resource-preview') {
        previews.push(event)
        return true
      }
      if (event.type === 'click') {
        for (const listener of clickListeners) listener(event)
        return !event.defaultPrevented
      }
      return true
    },
  }
  ;(globalThis as any).window = window

  const createdURLs: string[] = []
  const revokedURLs: string[] = []
  URL.createObjectURL = (blob: any) => {
    const url = originalCreateObjectURL.call(URL, blob)
    createdURLs.push(url)
    return url
  }
  URL.revokeObjectURL = (url: string) => {
    revokedURLs.push(String(url))
    return originalRevokeObjectURL.call(URL, url)
  }

  const requests: RecordedRequest[] = []
  const env = {
    window,
    storage,
    createdURLs,
    revokedURLs,
    requests,
    previews,
    previewBytes: () => previews.map(event => {
      const detail = (event as CustomEvent).detail
      return { fileName: detail?.fileName, blobURL: detail?.blobURL, detail }
    }),
    setFetch: (handler: (url: string, init?: RequestInit) => Response | Promise<Response>) => {
      globalThis.fetch = (async (input: any, init?: RequestInit) => handler(String(input), init)) as typeof fetch
    },
  }

  t.after(() => {
    clearProtectedResourceSessionCache()
    setDefaultProtectedFileAccess(null)
    clearProtectedFileFailureCache()
    URL.createObjectURL = originalCreateObjectURL
    URL.revokeObjectURL = originalRevokeObjectURL
    globalThis.fetch = originalFetch
    ;(globalThis as any).window = originalWindow
    if (originalLocalStorage) Object.defineProperty(globalThis, 'localStorage', originalLocalStorage)
    else delete (globalThis as any).localStorage
  })

  return env
}

const SCOPED_A = { mode: 'message', sessionId: 'shared-session', messageId: 'message-a', knowledgeScoped: true } as const
const SCOPED_B = { mode: 'message', sessionId: 'shared-session', messageId: 'message-b', knowledgeScoped: true } as const
const SCOPED_C = { mode: 'message', sessionId: 'shared-session', messageId: 'message-c', knowledgeScoped: true } as const

test('logout/account switch revokes cached blobs, cancels in-flight work and ignores old-generation completions', async t => {
  const env = hydrationEnvironment(t, { token: 'token-a', tenant: '10' })
  const source = 'resource://SameSourceAcrossAccounts'
  let resolveB!: (response: Response) => void
  let bSignal: AbortSignal | undefined
  let responseFor: (url: string, init?: RequestInit) => Response | Promise<Response> = (url, init) => {
    if (url.includes('/message-b/')) {
      bSignal = init?.signal ?? undefined
      return new Promise<Response>(resolve => { resolveB = resolve })
    }
    if (url.includes('/message-c/')) return pptxResponse('deck-c.pptx', 'bytes-c')
    return pptxResponse('deck-a.pptx', 'bytes-a')
  }
  env.setFetch(async (url, init) => {
    env.requests.push({ url: String(url), headers: init?.headers as Record<string, string> })
    return responseFor(String(url), init)
  })

  const rootA = imageRoot(source)
  await hydrateProtectedFileImages(rootA.root, SCOPED_A)
  assert.equal(env.requests.length, 1)
  assert.match(env.requests[0].url, /^\/api\/v1\/sessions\/shared-session\/messages\/message-a\/sources\?/)
  assert.equal(env.requests[0].headers.Authorization, 'Bearer token-a')
  assert.equal(env.requests[0].headers['X-Tenant-ID'], '10')
  assert.equal(rootA.root.replacement.dataset.protectedRevalidation, '1')
  assert.equal(rootA.root.replacement.href, undefined, 'scoped cards never expose a blob href')
  assert.equal(env.createdURLs.length, 1)
  const blobA = env.createdURLs[0]

  // Account/tenant switch before message B starts.
  env.storage.set('weknora_token', 'token-b')
  env.storage.set('weknora_selected_tenant_id', '20')
  portalEvents.resetPortalSession()
  assert.ok(env.revokedURLs.includes(blobA), 'owned blob URL is revoked on account switch')

  // Message B hydration is still in flight when the session logs out/switches.
  const rootB = imageRoot(source)
  const pendingB = hydrateProtectedFileImages(rootB.root, SCOPED_B)
  await flush()
  assert.equal(env.requests.length, 2)
  assert.equal(env.requests[1].headers.Authorization, 'Bearer token-b')
  assert.ok(bSignal, 'hydration fetch receives an abort signal')
  env.storage.delete('weknora_token')
  env.storage.delete('weknora_selected_tenant_id')
  portalEvents.resetPortalSession()
  assert.equal(bSignal?.aborted, true, 'in-flight request is cancelled on session invalidation')

  // Even a late transport response must not hydrate the DOM or create a blob.
  resolveB(pptxResponse('deck-b.pptx', 'bytes-b'))
  await pendingB
  assert.equal(rootB.root.replacement, null)
  assert.equal(rootB.img.src.startsWith('blob:'), false)
  assert.equal(env.createdURLs.length, 1, 'late completion does not allocate a blob URL')
  assert.equal(env.previews.length, 0)

  // The stale card from generation A cannot dispatch preview bytes.
  const staleClick = clickEvent(rootA.root.replacement)
  env.window.dispatchEvent(staleClick)
  await flush()
  assert.equal(staleClick.defaultPrevented, true)
  assert.equal(env.previews.length, 0)
  assert.equal(env.requests.length, 2, 'stale card click does not issue a request either')

  // New account C must freshly fetch the same source; old bytes are never reused.
  env.storage.set('weknora_token', 'token-c')
  env.storage.set('weknora_selected_tenant_id', '30')
  portalEvents.resetPortalSession()
  const rootC = imageRoot(source)
  await hydrateProtectedFileImages(rootC.root, SCOPED_C)
  assert.equal(env.requests.length, 3)
  assert.match(env.requests[2].url, /\/messages\/message-c\/sources\?/)
  assert.equal(env.requests[2].headers.Authorization, 'Bearer token-c')
  assert.equal(env.requests[2].headers['X-Tenant-ID'], '30')
  assert.equal(rootC.root.replacement.download, 'deck-c.pptx')
  assert.equal(env.createdURLs.length, 2)
  assert.notEqual(env.createdURLs[1], blobA)
})

test('scoped card click freshly authorizes its exact message /sources route; revoked 403 withholds old bytes', async t => {
  const env = hydrationEnvironment(t, { token: 'token-live', tenant: '7' })
  const source = 'resource://ScopedCardPreview'
  let state: 'hydrate' | 'deny' | 'allow' = 'hydrate'
  env.setFetch(async (url, init) => {
    env.requests.push({ url: String(url), headers: init?.headers as Record<string, string> })
    if (state === 'deny') return new Response(null, { status: 403 })
    if (state === 'allow') return pptxResponse('deck-live.pptx', 'fresh-bytes')
    return pptxResponse('deck-old.pptx', 'old-bytes')
  })

  const root = imageRoot(source)
  await hydrateProtectedFileImages(root.root, SCOPED_A)
  assert.equal(root.root.replacement.dataset.protectedRevalidation, '1')
  assert.equal(root.root.replacement.href, undefined)
  assert.equal(env.createdURLs.length, 1)

  state = 'deny'
  const deniedClick = clickEvent(root.root.replacement)
  env.window.dispatchEvent(deniedClick)
  await flush()
  assert.equal(deniedClick.defaultPrevented, true)
  assert.equal(env.requests.length, 2)
  assert.match(
    env.requests[1].url,
    /^\/api\/v1\/sessions\/shared-session\/messages\/message-a\/sources\?file_path=resource%3A%2F%2FScopedCardPreview$/,
  )
  assert.equal(env.requests[1].headers.Authorization, 'Bearer token-live')
  assert.deepEqual(env.previewBytes(), [], 'revoked 403 cannot dispatch the previously loaded blob')
  assert.equal(env.createdURLs.length, 1, 'no new blob URL allocated for a denied click')

  // Modifier click must not bypass revalidation or expose any direct blob link.
  const modifierClick = clickEvent(root.root.replacement, { ctrlKey: true })
  env.window.dispatchEvent(modifierClick)
  await flush()
  assert.equal(modifierClick.defaultPrevented, true)
  assert.equal(env.requests.length, 2, 'modifier click does not open or fetch directly')
  assert.deepEqual(env.previewBytes(), [])

  state = 'allow'
  const allowedClick = clickEvent(root.root.replacement)
  env.window.dispatchEvent(allowedClick)
  await flush()
  assert.equal(env.requests.length, 3)
  assert.equal(env.previewBytes().length, 1)
  assert.equal(await (env.previews[0].detail.blob as Blob).text(), 'fresh-bytes')
  assert.equal(env.previews[0].detail.fileName, 'deck-live.pptx')
  assert.equal(env.previews[0].detail.requiresRevalidation, true)
  assert.equal(env.createdURLs.length, 2)
})

test('scoped click never falls back to a same-source legacy cache entry or legacy route', async t => {
  const env = hydrationEnvironment(t, { token: 'token-both', tenant: '11' })
  const source = 'resource://SameSourceLegacyAndScoped'
  let scopedCalls = 0
  env.setFetch(async (url, init) => {
    env.requests.push({ url: String(url), headers: init?.headers as Record<string, string> })
    if (String(url).includes('/sources?')) {
      scopedCalls++
      return scopedCalls === 1 ? pptxResponse('scoped.pptx', 'scoped-bytes') : new Response(null, { status: 403 })
    }
    return pptxResponse('legacy.pptx', 'legacy-bytes')
  })

  // Populate the legacy sourceURL cache and card first.
  const legacyRoot = imageRoot(source)
  await hydrateProtectedFileImages(legacyRoot.root)
  assert.equal(env.requests[0].url.startsWith('/files?'), true)
  assert.match(legacyRoot.root.replacement.href, /^blob:/)

  // Hydrate the scoped card under message context (different request route).
  const scopedRoot = imageRoot(source)
  await hydrateProtectedFileImages(scopedRoot.root, SCOPED_A)
  assert.equal(env.requests.length, 2)
  assert.match(env.requests[1].url, /\/messages\/message-a\/sources\?/)
  assert.equal(scopedRoot.root.replacement.href, undefined)

  const click = clickEvent(scopedRoot.root.replacement)
  env.window.dispatchEvent(click)
  await flush()
  assert.equal(click.defaultPrevented, true)
  assert.equal(env.requests.length, 3)
  assert.match(env.requests[2].url, /\/api\/v1\/sessions\/shared-session\/messages\/message-a\/sources\?/)
  assert.equal(env.requests.some(request => request.url.startsWith('/files?') && env.requests.length > 1 && request === env.requests[2]), false)
  assert.deepEqual(env.previewBytes(), [], 'legacy cached bytes are not dispatched for a denied scoped card')
})

test('legacy tenant and Embed card behavior preserves routes, headers and cached rendering', async t => {
  const env = hydrationEnvironment(t, { token: 'tenant-token', tenant: '9' })
  const source = 'resource://LegacyEmbedResource'
  env.setFetch(async (url, init) => {
    env.requests.push({ url: String(url), headers: init?.headers as Record<string, string> })
    return pptxResponse('deck.pptx', 'route-bytes')
  })

  // Legacy logged-in tenant card.
  const legacyRoot = imageRoot(source)
  await hydrateProtectedFileImages(legacyRoot.root)
  assert.equal(env.requests.length, 1)
  assert.equal(env.requests[0].url.startsWith('/files?'), true)
  assert.equal(env.requests[0].headers.Authorization, 'Bearer tenant-token')
  assert.equal(env.requests[0].headers['X-Tenant-ID'], '9')
  assert.match(legacyRoot.root.replacement.href, /^blob:/)
  assert.equal(legacyRoot.root.replacement.dataset.protectedRevalidation, undefined)
  const renderedLegacy = protectProviderImageSrcInHTML(`<img alt="deck" src="${source}">`)
  assert.match(renderedLegacy, /protected-resource-card/)
  assert.match(renderedLegacy, /href="blob:/)

  const legacyClick = clickEvent(legacyRoot.root.replacement)
  env.window.dispatchEvent(legacyClick)
  await flush()
  assert.equal(env.requests.length, 1, 'legacy card uses its bound cached preview without a new request')
  assert.equal(legacyClick.defaultPrevented, true)
  assert.equal(env.previewBytes().length, 1)
  assert.equal(await (env.previews[0].detail.blob as Blob).text(), 'route-bytes')

  const legacyModifier = clickEvent(legacyRoot.root.replacement, { metaKey: true })
  legacyRoot.root.replacement.getAttribute = (key: string) => key === 'href' ? legacyRoot.root.replacement.href : ''
  env.window.dispatchEvent(legacyModifier)
  await flush()
  assert.equal(legacyModifier.defaultPrevented, false, 'legacy modifier click keeps native link behavior')
  assert.equal(env.previewBytes().length, 1)

  // A modifier click on a revoked/foreign blob link must not navigate it.
  legacyRoot.root.replacement.href = 'blob:http://localhost/revoked-old-session'
  const staleModifier = clickEvent(legacyRoot.root.replacement, { metaKey: true })
  legacyRoot.root.replacement.getAttribute = (key: string) => key === 'href' ? legacyRoot.root.replacement.href : ''
  env.window.dispatchEvent(staleModifier)
  await flush()
  assert.equal(staleModifier.defaultPrevented, true, 'stale blob link is withheld on modifier click')
  assert.equal(env.previewBytes().length, 1)

  // Embed plane: default embed context wins over component access and uses only Embed credentials.
  setDefaultProtectedFileAccess({ mode: 'embed', channelId: 'ch-1', token: 'embed-token' })
  const embedRoot = imageRoot(source)
  await hydrateProtectedFileImages(embedRoot.root, SCOPED_A)
  assert.equal(env.requests.length, 2)
  assert.equal(
    env.requests[1].url,
    `/api/v1/embed/ch-1/files?file_path=${encodeURIComponent(source)}`,
  )
  assert.deepEqual(env.requests[1].headers, { Authorization: 'Embed embed-token' })
  assert.match(embedRoot.root.replacement.href, /^blob:/)
  assert.equal(embedRoot.root.replacement.dataset.protectedRevalidation, undefined)
  const renderedEmbed = protectProviderImageSrcInHTML(`<img alt="deck" src="${source}">`)
  assert.match(renderedEmbed, /href="blob:/)

  const embedClick = clickEvent(embedRoot.root.replacement)
  env.window.dispatchEvent(embedClick)
  await flush()
  assert.equal(env.requests.length, 2)
  assert.equal(embedClick.defaultPrevented, true)
  assert.equal(env.previewBytes().length, 2)
})

test('auth store logout clears and revokes protected resource caches', async t => {
  const env = hydrationEnvironment(t, { token: 'logout-token', tenant: '3' })
  const source = 'resource://AuthLogoutCard'
  env.setFetch(async (url, init) => {
    env.requests.push({ url: String(url), headers: init?.headers as Record<string, string> })
    return pptxResponse('logout.pptx', 'logout-bytes')
  })
  const root = imageRoot(source)
  await hydrateProtectedFileImages(root.root, SCOPED_A)
  assert.equal(env.createdURLs.length, 1)
  const blobURL = env.createdURLs[0]

  const { useAuthStore } = loadAuthStoreForTest(env)
  const store = useAuthStore()
  store.logout()

  assert.equal(env.storage.get('weknora_token'), undefined)
  assert.ok(env.revokedURLs.includes(blobURL), 'auth logout revokes owned protected blobs')

  const beforeClicks = env.requests.length
  const staleClick = clickEvent(root.root.replacement)
  env.window.dispatchEvent(staleClick)
  await flush()
  assert.equal(staleClick.defaultPrevented, true)
  assert.equal(env.requests.length, beforeClicks)
  assert.deepEqual(env.previewBytes(), [], 'stale card cannot preview after logout')

  // Cache was cleared: same source must be fetched fresh under the next session.
  env.storage.set('weknora_token', 'next-token')
  env.storage.set('weknora_selected_tenant_id', '4')
  portalEvents.resetPortalSession()
  const nextRoot = imageRoot(source)
  await hydrateProtectedFileImages(nextRoot.root, SCOPED_A)
  assert.equal(env.requests.length, beforeClicks + 1)
  assert.equal(env.requests[env.requests.length - 1].headers.Authorization, 'Bearer next-token')
  assert.notEqual(env.createdURLs[env.createdURLs.length - 1], blobURL)
})

function loadAuthStoreForTest(env: { storage: Map<string, string> & { getItem(k: string): string | null; setItem(k: string, v: string): void; removeItem(k: string): void } }) {
  const source = readFileSync(new URL('../stores/auth.ts', import.meta.url), 'utf8')
  const compiled = ts.transpileModule(source, {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
  }).outputText
  const localStorageMock = {
    getItem: (key: string) => (env.storage.has(key) ? env.storage.get(key)! : null),
    setItem: (key: string, value: string) => { env.storage.set(key, String(value)) },
    removeItem: (key: string) => { env.storage.delete(key) },
    clear: () => { env.storage.clear() },
  }
  const modules: Record<string, unknown> = {
    pinia: { defineStore: (_id: string, setup: () => unknown) => () => setup() },
    vue,
    '@/api/auth': { userInfoFromApi: (user: unknown) => user },
    '@/api/tenant': {},
    '@/i18n': { __esModule: true, default: { global: { t: (key: string) => key } } },
    '@/composables/useFont': { reloadFontFromStorage() {} },
    '@/composables/useTheme': { reloadThemeFromStorage() {} },
    '@/composables/preferenceStorage': { resetMigrationLatch() {} },
    '@/api/agent': { BUILTIN_SMART_REASONING_ID: 'builtin-smart-reasoning' },
    '@/stores/chatResources': { useChatResourcesStore: () => ({ invalidate() {} }) },
    '@/stores/editorResources': { useEditorResourcesStore: () => ({ invalidate() {} }) },
    '@/stores/knowledgeScopeCatalog': { useKnowledgeScopeCatalogStore: () => ({ invalidate() {} }) },
    '@/stores/organization': { useOrganizationStore: () => ({ clearState() {} }) },
    '@/stores/settings': { useSettingsStore: () => ({ resetKnowledgeScope() {} }) },
    '@/stores/sequencedRefresh': {
      createSequencedRefresh: () => ({
        refresh: async () => true,
        share: async () => true,
        invalidate() {},
      }),
    },
    '@/stores/notifications': { useNotificationsStore: () => ({ reset() {} }) },
    '@/utils/portalIntent': { clearPortalIntent() {} },
    './portalEvents': portalEvents,
    '@/utils/security': security,
  }
  const exports: { useAuthStore?: () => Record<string, any> } = {}
  vm.runInNewContext(compiled, {
    exports,
    console,
    require: (id: string) => {
      assert.ok(id in modules, `unexpected auth store import ${id}`)
      return modules[id]
    },
    localStorage: localStorageMock,
    sessionStorage: { removeItem() {} },
  })
  return { useAuthStore: exports.useAuthStore! }
}
