import { hydrateProtectedFileImages, protectProviderImageSrcInHTML, clearProtectedResourceSessionCache } from '../../src/utils/security'
import { setDefaultProtectedFileAccess, type ProtectedFileAccessContext } from '../../src/utils/protectedFileAccess'
import { resetPortalSession } from '../../src/stores/portalEvents'
import { RESOURCE_PREVIEW_EVENT } from '../../src/utils/protectedResource'

const source = 'resource://BrowserSource0000000000'
let account = 'a'
let previews: string[] = []
const root = document.querySelector('#source')!
function access(): ProtectedFileAccessContext {
  return { mode: 'message', sessionId: `session-${account}`, messageId: `answer-${account}`, knowledgeScoped: true }
}
function refresh() {
  localStorage.setItem('weknora_token', `account-${account}`)
  localStorage.setItem('weknora_selected_tenant_id', '1')
  setDefaultProtectedFileAccess(access())
  document.querySelector('#state')!.textContent = JSON.stringify({ account, previews })
}
document.querySelector('#load')!.addEventListener('click', async () => {
  root.innerHTML = protectProviderImageSrcInHTML(`<img alt="Controlled source" src="${source}">`)
  await hydrateProtectedFileImages(root, access())
})
document.querySelector('#switch')!.addEventListener('click', () => {
  resetPortalSession()
  account = account === 'a' ? 'b' : 'a'
  refresh()
})
document.querySelector('#logout')!.addEventListener('click', () => {
  clearProtectedResourceSessionCache()
  resetPortalSession()
  localStorage.removeItem('weknora_token')
  previews = []
  document.querySelector('#state')!.textContent = JSON.stringify({ account: 'logged-out', previews })
})
window.addEventListener(RESOURCE_PREVIEW_EVENT, (event) => {
  const detail = (event as CustomEvent).detail
  event.preventDefault()
  void detail.blob.text().then((text: string) => {
    previews.push(text)
    refresh()
  })
})
refresh()
document.documentElement.dataset.ready = 'true'
