import { test, expect, type Page } from '@playwright/test'
import { fixtureApi } from '../agent-editor/fixtures'
import { keyFixture } from './fixtures'

const noWorkspaceMessage = '当前账号尚未加入可用的工作空间，请先创建或加入工作空间后再创建个人 Key。'
const preferredTenant = {
  id: '10015', name: '研发空间', owner_id: 'local-agent-test-user', status: 'active',
  created_at: '2026-01-01T00:00:00Z', updated_at: '2026-01-01T00:00:00Z',
}
const liveScopeOptions = [{
  tenant_id: 10015, tenant_name: '研发空间', role: 'contributor',
  owned_knowledge_bases: [{ id: 'kb-10015', name: '研发知识' }], shared_knowledge_bases: [],
}]
function scopeURL(page: Page, requestURL: string) {
  return new URL('/api/v1/mcp/personal', requestURL || page.url()).href
}
async function useTenantlessSession(page: Page) {
  // The cached browser home still points at tenant 1. The refreshed user has
  // users.tenant_id=0 (no home) while the preferred active membership is 10015.
  await page.route('**/api/v1/auth/me', route => route.fulfill({
    json: {
      success: true,
      data: {
        user: {
          id: 'local-agent-test-user', username: '租户缺失账号', email: 'synthetic@example.invalid', tenant_id: 0,
          preferences: { language: 'zh-CN', last_active_tenant_id: 10015 },
          created_at: '2026-01-01T00:00:00Z', updated_at: '2026-01-01T00:00:00Z',
        },
        tenant: preferredTenant,
        memberships: [{ tenant_id: 10015, tenant_name: '研发空间', role: 'contributor' }],
        tenant_required: false,
      },
    },
  }))
  await page.route('**/api/v1/mcp-api-keys/scope-options', route => route.fulfill({
    json: { success: true, data: liveScopeOptions, mcp_public_url: scopeURL(page, route.request().url()) },
  }))
}

test('tenantless session creates a personal Key from live eligible scopes', async ({ page }) => {
  const api = await keyFixture(page)
  api.rows.splice(0)
  await useTenantlessSession(page)
  await page.goto('/platform/mcp-access')
  await expect(page.locator('main.mcp-access-center')).toBeVisible({ timeout: 30000 })

  await expect(page.locator('.scope-load-error')).toHaveCount(0)
  await expect(page.locator('.scope-load-empty')).toHaveCount(0)
  const headerCreate = page.locator('.page-header').getByRole('button', { name: '创建个人 Key', exact: true })
  const emptyCreate = page.locator('.state-panel').getByRole('button', { name: '创建个人 Key', exact: true })
  await expect(headerCreate).toBeEnabled({ timeout: 15000 })
  await expect(emptyCreate).toBeEnabled({ timeout: 15000 })
  await expect(page.locator('.state-panel')).toContainText('创建一次，即可用于多个 AI 客户端')

  await headerCreate.click()
  const dialog = page.locator('.t-dialog:visible')
  await expect(dialog.getByPlaceholder('例如：个人知识检索')).toBeVisible()
  await dialog.locator('input').first().fill('租户缺失账号 Key')
  await dialog.getByRole('button', { name: '创建个人 Key', exact: true }).click()
  await expect(dialog.locator('.client-picker')).toBeVisible()
  await expect(dialog.locator('.connection-identity')).toHaveAttribute('data-key-id', '100')
  expect(api.mutations).toHaveLength(1)
  expect(api.mutations[0].body).toMatchObject({
    name: '租户缺失账号 Key', client_type: 'generic', personal_scope_mode: 'dynamic_all',
    capabilities: ['retrieve', 'enterprise_retrieve', 'add_content'], never_expires: true,
    tenant_scopes: [{ tenant_id: 10015, kb_scope_mode: 'all', knowledge_bases: [] }],
  })
  expect(api.pageErrors).toEqual([])
})

test('stale cached home tenant does not block creation from live eligible scopes', async ({ page }) => {
  const api = await keyFixture(page)
  api.rows.splice(0)
  await page.route('**/api/v1/auth/me', route => route.fulfill({ status: 503, json: { success: false, message: 'synthetic auth refresh failure' } }))
  await page.route('**/api/v1/mcp-api-keys/scope-options', route => route.fulfill({
    json: { success: true, data: liveScopeOptions, mcp_public_url: scopeURL(page, route.request().url()) },
  }))
  await page.goto('/platform/mcp-access')
  await expect(page.locator('main.mcp-access-center')).toBeVisible({ timeout: 30000 })

  const headerCreate = page.locator('.page-header').getByRole('button', { name: '创建个人 Key', exact: true })
  await expect(headerCreate).toBeEnabled({ timeout: 15000 })
  await headerCreate.click()
  const dialog = page.locator('.t-dialog:visible')
  await dialog.locator('input').first().fill('旧缓存空间账号 Key')
  await dialog.getByRole('button', { name: '创建个人 Key', exact: true }).click()
  await expect(dialog.locator('.connection-identity')).toHaveAttribute('data-key-id', '100')
  expect(api.mutations).toHaveLength(1)
  expect(api.mutations[0].body.tenant_scopes).toEqual([{ tenant_id: 10015, kb_scope_mode: 'all', knowledge_bases: [] }])
  expect(api.pageErrors).toEqual([])
})

test('scope-options loading keeps creation disabled until eligible scopes arrive', async ({ page }) => {
  const api = await keyFixture(page)
  let release!: () => void
  const gate = new Promise<void>(resolve => { release = resolve })
  let scopeRequests = 0
  await page.route('**/api/v1/mcp-api-keys/scope-options', async route => {
    scopeRequests++
    await gate
    await route.fulfill({
      json: {
        success: true,
        data: [{ tenant_id: 1, tenant_name: '研发空间', role: 'owner', owned_knowledge_bases: [{ id: 'kb1', name: '私人知识' }], shared_knowledge_bases: [] }],
        mcp_public_url: scopeURL(page, route.request().url()),
      },
    })
  })
  await page.goto('/platform/mcp-access')
  const headerCreate = page.locator('.page-header').getByRole('button', { name: '创建个人 Key', exact: true })
  try {
    await expect(page.getByText('正在加载个人 Key…')).toBeVisible()
    await expect(headerCreate).toBeDisabled()
    expect(scopeRequests).toBeGreaterThanOrEqual(1)
  } finally {
    release()
  }

  await expect(page.locator('.personal-key-card').first()).toBeVisible()
  await expect(headerCreate).toBeEnabled()
  await expect(page.getByText('正在加载个人 Key…')).toHaveCount(0)
  await headerCreate.click()
  await expect(page.locator('.t-dialog:visible').getByPlaceholder('例如：个人知识检索')).toBeVisible()
  expect(api.pageErrors).toEqual([])
})

test('scope-options failure shows an actionable error and retry re-enables creation', async ({ page }) => {
  const api = await keyFixture(page)
  let fail = true
  let scopeRequests = 0
  await page.route('**/api/v1/mcp-api-keys/scope-options', route => {
    scopeRequests++
    if (fail) {
      return route.fulfill({ status: 500, json: { success: false, error: { code: 1007, message: 'failed to load workspace knowledge bases' } } })
    }
    return route.fulfill({
      json: {
        success: true,
        data: [{ tenant_id: 1, tenant_name: '研发空间', role: 'owner', owned_knowledge_bases: [{ id: 'kb1', name: '私人知识' }], shared_knowledge_bases: [] }],
        mcp_public_url: scopeURL(page, route.request().url()),
      },
    })
  })
  await page.goto('/platform/mcp-access')
  const headerCreate = page.locator('.page-header').getByRole('button', { name: '创建个人 Key', exact: true })
  await expect(page.locator('.scope-load-error')).toBeVisible()
  await expect(page.locator('.scope-load-error')).toContainText('failed to load workspace knowledge bases')
  await expect(page.locator('.personal-key-card').first()).toBeVisible()
  await expect(headerCreate).toBeDisabled()
  await expect(page.locator('.t-dialog:visible')).toHaveCount(0)

  fail = false
  await page.locator('.scope-load-error').getByRole('button', { name: '重试', exact: true }).click()
  await expect(page.locator('.scope-load-error')).toHaveCount(0)
  await expect(headerCreate).toBeEnabled()
  await headerCreate.click()
  await expect(page.locator('.t-dialog:visible').getByPlaceholder('例如：个人知识检索')).toBeVisible()
  expect(scopeRequests).toBeGreaterThanOrEqual(2)
  expect(api.mutations).toEqual([])
  expect(api.pageErrors).toEqual([])
})

test('successfully loaded empty scopes explain that no workspace is eligible', async ({ page }) => {
  const api = await keyFixture(page)
  api.rows.splice(0)
  await page.route('**/api/v1/mcp-api-keys/scope-options', route => route.fulfill({
    json: { success: true, data: [], mcp_public_url: scopeURL(page, route.request().url()) },
  }))
  await page.goto('/platform/mcp-access')
  await expect(page.locator('.scope-load-empty')).toBeVisible()
  await expect(page.locator('.scope-load-empty')).toContainText(noWorkspaceMessage)
  await expect(page.locator('.page-header').getByRole('button', { name: '创建个人 Key', exact: true })).toBeDisabled()
  await expect(page.locator('.state-panel')).toContainText('暂不可创建个人 Key，请查看上方提示。')
  await expect(page.locator('.state-panel').getByRole('button', { name: '创建个人 Key', exact: true })).toBeDisabled()
  await expect(page.locator('.t-dialog:visible')).toHaveCount(0)
  expect(api.mutations).toEqual([])
  expect(api.pageErrors).toEqual([])
})

test('zero-membership TENANT_REQUIRED shows the join-space message and blocks creation', async ({ page }) => {
  await fixtureApi(page)
  await page.route('**/api/v1/auth/me', route => route.fulfill({
    json: {
      success: true,
      data: {
        user: { id: 'local-agent-test-user', username: '无空间账号', tenant_id: 0, preferences: { language: 'zh-CN' }, created_at: '2026-01-01T00:00:00Z', updated_at: '2026-01-01T00:00:00Z' },
        tenant: preferredTenant,
        memberships: [],
        tenant_required: false,
      },
    },
  }))
  const mutations: string[] = []
  await page.route('**/api/v1/mcp-api-keys**', route => {
    if (route.request().method() !== 'GET') mutations.push(`${route.request().method()} ${new URL(route.request().url()).pathname}`)
    return route.fulfill({ status: 409, json: { error: 'Workspace required', code: 'TENANT_REQUIRED' } })
  })
  await page.goto('/platform/mcp-access')
  await expect(page.locator('.personal-surface .t-alert')).toBeVisible()
  await expect(page.locator('.personal-surface .t-alert')).toContainText(noWorkspaceMessage)
  await expect(page.locator('.scope-load-error')).toHaveCount(0)
  await expect(page.locator('.page-header').getByRole('button', { name: '创建个人 Key', exact: true })).toBeDisabled()
  await expect(page.locator('.t-dialog:visible')).toHaveCount(0)
  expect(mutations).toEqual([])
})

test('scope-options TENANT_REQUIRED surfaces the join-space message even when key listing loads', async ({ page }) => {
  const api = await keyFixture(page)
  await page.route('**/api/v1/mcp-api-keys/scope-options', route => route.fulfill({
    status: 409, json: { error: 'Workspace required', code: 'TENANT_REQUIRED' },
  }))
  await page.goto('/platform/mcp-access')
  await expect(page.locator('.scope-load-error')).toBeVisible()
  await expect(page.locator('.scope-load-error')).toContainText(noWorkspaceMessage)
  await expect(page.locator('.scope-load-empty')).toHaveCount(0)
  await expect(page.locator('.personal-key-card').first()).toBeVisible()
  await expect(page.locator('.page-header').getByRole('button', { name: '创建个人 Key', exact: true })).toBeDisabled()
  expect(api.mutations).toEqual([])
  expect(api.pageErrors).toEqual([])
})
