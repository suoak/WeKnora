import { createApp, h } from 'vue'
import { createPinia } from 'pinia'
import { createRouter, createMemoryHistory, RouterView } from 'vue-router'
import TDesign from 'tdesign-vue-next'
import i18n from '../../src/i18n'
import { installTDesignIconOfflineGuard } from '../../src/utils/tdesign-icon-offline'
import SidebarNavigation from '../../src/components/SidebarNavigation.vue'
import KnowledgeBaseList from '../../src/views/knowledge/KnowledgeBaseList.vue'
import KnowledgeRecycleBin from '../../src/views/knowledge/KnowledgeRecycleBin.vue'
import KnowledgeBase from '../../src/views/knowledge/KnowledgeBase.vue'
import { useAuthStore } from '../../src/stores/auth'
import { useUIStore } from '../../src/stores/ui'
import 'tdesign-vue-next/dist/tdesign.css'
import '../../src/assets/theme/theme.css'
import '../../src/assets/theme/tdesign-overrides.less'

installTDesignIconOfflineGuard()
i18n.global.locale.value = 'zh-CN'

const router = createRouter({
  history: createMemoryHistory(),
  routes: [
    { path: '/', redirect: '/platform/knowledge-bases' },
    { path: '/platform/knowledge-bases', component: KnowledgeBaseList },
    { path: '/platform/knowledge-bases/:kbId', component: KnowledgeBase },
    { path: '/platform/knowledge-assets', component: KnowledgeRecycleBin },
    { path: '/platform/agents', component: { render: () => h('div', 'agents') } },
    { path: '/platform/mcp-access', component: { render: () => h('div', 'mcp') } },
    { path: '/platform/settings', component: { render: () => h('div', 'settings') } },
    { path: '/portal', component: { render: () => h('div', 'portal') } },
  ],
})

const pinia = createPinia()
const app = createApp({
  render: () => h('div', { class: 'fixture-shell', style: 'display:flex;min-height:100vh' }, [
    h('aside', { class: 'fixture-sidebar', style: 'width:240px;flex:none;border-right:1px solid #e5e7eb;padding:12px' }, [
      h(SidebarNavigation, { collapsed: false }),
    ]),
    h('main', { class: 'fixture-main', style: 'flex:1;min-width:0' }, [h(RouterView)]),
  ]),
})
app.use(pinia).use(i18n).use(router).use(TDesign)

const params = new URLSearchParams(location.search)
const auth = useAuthStore(pinia)
const ui = useUIStore(pinia)
const role = params.get('role') || 'owner'
const tenantId = Number(params.get('tenant') || '1')
const systemAdmin = params.get('systemAdmin') === '1'
const tenantName = params.get('tenantName') || 'Personal Home'
const secondTenant = params.get('secondTenant')
auth.setToken('synthetic-browser-only')
auth.setUser({
  id: params.get('user') || 'owner-u', username: 'owner-u', email: 'owner@example.invalid',
  tenant_id: tenantId, is_active: true, is_system_admin: systemAdmin,
} as any)
auth.setTenant({ id: tenantId, name: tenantName, status: 'active' } as any)
const memberships: Array<{ tenant_id: number; tenant_name?: string; role: string }> = [
  { tenant_id: tenantId, tenant_name: tenantName, role },
]
if (secondTenant) memberships.push({ tenant_id: Number(secondTenant), tenant_name: 'Second Space', role: 'viewer' })
auth.setMemberships(memberships as any)
ui.sidebarCollapsed = false
if (params.get('lite') === '1') auth.setLiteMode(true)

const start = params.get('path') || '/platform/knowledge-bases'
void router.replace(start)
app.mount('#app')
;(window as any).__kbRecoveryHarness = { auth, router, ui }
