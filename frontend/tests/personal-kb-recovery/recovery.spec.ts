import { test, expect, type Page } from '@playwright/test'

type KB = Record<string, any>

function kb(overrides: KB = {}): KB {
  return {
    id: 'personal-kb', name: 'My Personal KB', tenant_id: 1, creator_id: 'owner-u',
    type: 'document', embedding_model_id: 'emb', summary_model_id: 'sum', knowledge_count: 3,
    is_personal: true, personal_kb_recycle_hint: true, updated_at: '2026-12-22T00:00:00Z',
    chunking_config: {}, storage_backend_id: 'personal-backend', storage_provider_config: { provider: 'local' },
    ...overrides,
  }
}

async function boot(page: Page, _query: Record<string, string>) {
  const state = {
    kbs: [kb()] as KB[],
    personal: [] as any[],
    personalByTenant: {} as Record<string, any[]>,
    deleted: [] as string[],
    restored: [] as string[],
    restoreBodies: [] as string[],
    deleteHeaders: [] as Record<string, string>,
    restoreHeaders: [] as Record<string, string>,
    failDelete: null as null | { status: number; error: any },
    failPersonalList: null as null | { status: number; error: any },
    failRestore: null as null | { status: number; error: any },
    holdPersonalList: null as null | Promise<void>,
    holdOldTenantList: false,
    oldPending: 0,
    releaseOld: null as null | (() => void),
    deleteBody: '',
    personalQueries: [] as string[],
    personalTenants: [] as string[],
  }
  await page.addInitScript(() => {
    localStorage.setItem('weknora_token', 'synthetic-only')
    localStorage.setItem('weknora_user', JSON.stringify({ id: 'owner-u', username: 'owner', tenant_id: 1 }))
    localStorage.setItem('weknora_tenant', JSON.stringify({ id: 1, name: 'Personal Home', status: 'active' }))
    localStorage.setItem('weknora_memberships', JSON.stringify([
      { tenant_id: 1, tenant_name: 'Personal Home', role: 'owner' },
      { tenant_id: 2, tenant_name: 'Second Space', role: 'viewer' },
    ]))
    localStorage.setItem('locale', 'zh-CN')
  })
  await page.route('**/api/v1/**', async route => {
    const request = route.request()
    const url = new URL(request.url())
    const path = url.pathname
    const method = request.method()
    const tenant = request.headers()['x-tenant-id'] || '1'
    if (path === '/api/v1/system/capabilities') {
      return route.fulfill({ json: { success: true, data: { edition: 'standard', capabilities: {} } } })
    }
    if (path === '/api/v1/system/parser-engines') {
      return route.fulfill({ json: { success: true, data: [] } })
    }
    if (path === '/api/v1/knowledge-bases' && method === 'GET') {
      return route.fulfill({ json: { success: true, data: state.kbs } })
    }
    if (/^\/api\/v1\/knowledge-bases\/[^/]+\/knowledge\/folders$/.test(path) && method === 'GET') {
      return route.fulfill({ json: { success: true, data: { folders: [], total_document_count: 0 } } })
    }
    if (/^\/api\/v1\/knowledge-bases\/[^/]+\/tags$/.test(path) && method === 'GET') {
      return route.fulfill({ json: { success: true, data: { data: [], total: 0 } } })
    }
    if (/^\/api\/v1\/knowledge-bases\/[^/]+\/knowledge\/content-write-access$/.test(path) && method === 'POST') {
      return route.fulfill({ json: { success: true, data: { content_write: true } } })
    }
    if (path.startsWith('/api/v1/knowledge-bases/') && path.endsWith('/knowledge') && method === 'GET') {
      return route.fulfill({ json: { success: true, data: [], total: 0 } })
    }
    if (/^\/api\/v1\/knowledge-bases\/[^/]+$/.test(path) && method === 'DELETE') {
      state.deleteBody = request.postData() || ''
      state.deleteHeaders.push(request.headers())
      if (state.failDelete) {
        return route.fulfill({ status: state.failDelete.status, json: state.failDelete.error })
      }
      const id = path.split('/').pop() || ''
      state.deleted.push(id)
      state.kbs = state.kbs.filter(k => k.id !== id)
      return route.fulfill({ json: { success: true, data: { record_id: 'rec-1', status: 'trashed' } } })
    }
    if (path === '/api/v1/knowledge-bases/recovery-bin' && method === 'GET') {
      state.personalQueries.push(url.search)
      state.personalTenants.push(tenant)
      if (state.holdOldTenantList && tenant === '1' && !state.releaseOld) {
        state.oldPending++
        await new Promise<void>(resolve => { state.releaseOld = resolve })
        state.oldPending = 0
      }
      if (state.holdPersonalList) await state.holdPersonalList
      if (state.failPersonalList) {
        return route.fulfill({ status: state.failPersonalList.status, json: state.failPersonalList.error })
      }
      const rows = state.personalByTenant[tenant] ?? (tenant === '1' ? state.personal : [])
      const pageNum = Number(url.searchParams.get('page') || '1')
      const pageSize = Number(url.searchParams.get('page_size') || '20')
      const start = (pageNum - 1) * pageSize
      return route.fulfill({ json: { success: true, data: {
        items: rows.slice(start, start + pageSize), total: rows.length,
        page: pageNum, page_size: pageSize,
      } } })
    }
    if (/^\/api\/v1\/knowledge-bases\/[^/]+$/.test(path) && method === 'GET') {
      const id = path.split('/').pop()
      const found = state.kbs.find(k => k.id === id) || kb({ id: id || 'personal-kb' })
      return route.fulfill({ json: { success: true, data: found } })
    }
    if (/^\/api\/v1\/knowledge-bases\/recovery-bin\/[^/]+\/restore$/.test(path) && method === 'POST') {
      const id = path.split('/').slice(-2)[0]
      state.restoreHeaders.push(request.headers())
      state.restoreBodies.push(request.postData() || '')
      if (state.failRestore) {
        return route.fulfill({ status: state.failRestore.status, json: state.failRestore.error })
      }
      state.restored.push(id)
      const recordId = id === 'restore' ? (JSON.parse(request.postData() || '{}').record_id || '') : id
      // Mirrors the backend: a restored personal container leaves the retained list.
      state.personal = state.personal.filter(row => row.id !== recordId && row.id !== id)
      for (const tenantKey of Object.keys(state.personalByTenant)) {
        state.personalByTenant[tenantKey] = state.personalByTenant[tenantKey].filter(row => row.id !== recordId && row.id !== id)
      }
      return route.fulfill({ json: { success: true, data: { status: 'restored', record_id: recordId || id } } })
    }
    if (path === '/api/v1/knowledge-assets/recycle-bin') {
      return route.fulfill({ json: { success: true, data: { items: [], total: 0, page: 1, page_size: 20 } } })
    }
    if (path === '/api/v1/organizations') {
      return route.fulfill({ json: { success: true, data: { organizations: [], resource_counts: { knowledge_bases: { by_organization: {} } } } } })
    }
    if (path === '/api/v1/shared-knowledge-bases') {
      return route.fulfill({ json: { success: true, data: [] } })
    }
    if (path === '/api/v1/agents') {
      return route.fulfill({ json: { success: true, data: [], disabled_own_agent_ids: [] } })
    }
    if (path === '/api/v1/notifications/unread-count' || path.includes('unread-count')) {
      return route.fulfill({ json: { success: true, data: { unread_count: 0 } } })
    }
    if (path === '/api/v1/auth/me') {
      return route.fulfill({ json: { success: true, data: {
        user: { id: 'owner-u', username: 'owner', tenant_id: 1, is_active: true },
        tenant: { id: 1, name: 'Personal Home', status: 'active' },
        memberships: [{ tenant_id: 1, tenant_name: 'Personal Home', role: 'owner' }],
      } } })
    }
    return route.fulfill({ json: { success: true, data: [] } })
  })
  return state
}

async function goto(page: Page, query: Record<string, string> = {}) {
  const qs = new URLSearchParams({ role: 'owner', tenant: '1', ...query }).toString()
  await page.goto('/tests/personal-kb-recovery/index.html?' + qs, { waitUntil: 'domcontentloaded' })
  await page.waitForFunction(() => Boolean((window as any).__kbRecoveryHarness), null, { timeout: 30000 })
}

test('recycle bin is reachable from the knowledge base list without a sidebar entry and opens the real recycle page', async ({ page }) => {
  const state = await boot(page, {})
  state.personal = [{
    id: 'rec-1', knowledge_base_id: 'personal-kb', tenant_id: 1, name: 'My Personal KB',
    reason: 'cleanup', trashed_at: '2026-12-22T01:00:00Z', document_count: 3, status: 'trashed', can_restore: true,
  }]
  for (const role of ['viewer', 'contributor', 'admin', 'owner']) {
    await goto(page, { role })
    await page.waitForSelector('.sidebar-navigation', { timeout: 30000 })
    await expect(page.locator('[data-guide="nav-knowledge-recycle-bin"]')).toHaveCount(0)
    const entry = page.locator('.kb-recycle-entry-btn')
    await expect(entry).toBeVisible({ timeout: 15000 })
    await expect(entry).toContainText('知识回收站')
  }
  await goto(page, { role: 'owner' })
  await page.locator('.kb-recycle-entry-btn').click()
  await expect.poll(() => page.evaluate(() => (window as any).__kbRecoveryHarness.router.currentRoute.value.path))
    .toBe('/platform/knowledge-assets')
  const personalTab = page.locator('.recycle-scope-tabs .t-tabs__nav-item', { hasText: '已删个人知识库' })
  await expect(personalTab).toBeVisible({ timeout: 15000 })
  await personalTab.click()
  await expect.poll(() => page.evaluate(() => (window as any).__kbRecoveryHarness.router.currentRoute.value.query.scope))
    .toBe('personal-kb')
  await expect(page.locator('.personal-container-pane')).toContainText('My Personal KB', { timeout: 15000 })
  await expect(page.locator('.personal-container-pane thead')).toContainText('知识库名称')
  await expect(page.locator('.personal-container-pane thead')).toContainText('文档数')
  await expect(page.locator('.personal-container-pane tbody tr').first()).toContainText('3')
  await page.screenshot({ path: 'test-results/personal-kb-recovery/kb-list-entry-and-personal-tab.png', fullPage: true })
})

test('knowledge base detail header recycle entry navigates to the real recycle bin', async ({ page }) => {
  await boot(page, {})
  await goto(page, { path: '/platform/knowledge-bases/personal-kb', role: 'owner' })
  await expect(page.locator('.document-header .document-breadcrumb')).toContainText('My Personal KB', { timeout: 30000 })
  const entry = page.locator('.document-header .kb-title-actions button.kb-settings-button[aria-label="知识回收站"]')
  await expect(entry).toBeVisible({ timeout: 30000 })
  await expect.poll(() => page.evaluate(() => (window as any).__kbRecoveryHarness.router.currentRoute.value.path))
    .toBe('/platform/knowledge-bases/personal-kb')
  await entry.click()
  await expect.poll(() => page.evaluate(() => (window as any).__kbRecoveryHarness.router.currentRoute.value.path))
    .toBe('/platform/knowledge-assets')
  await expect(page.locator('.recycle-scope-tabs .t-tabs__nav-item', { hasText: '已删个人知识库' })).toBeVisible({ timeout: 15000 })
  await expect(page.locator('.recycle-table')).toHaveCount(1)
})

test('personal KB deletion from the list uses a friendly confirmation and shows localized errors, never technical approval text', async ({ page }) => {
  const state = await boot(page, {})
  await goto(page, { role: 'owner' })
  await expect(page.locator('.kb-recycle-entry-btn')).toContainText('知识回收站', { timeout: 30000 })

  const card = page.locator('.kb-card').first()
  await expect(card).toBeVisible()
  const openDeleteMenu = async () => {
    await card.locator('.more-wrap').first().click()
    await page.locator('.popup-menu-item.delete:visible').click()
  }
  await openDeleteMenu()
  const dialog = page.locator('.t-dialog:visible')
  await expect(dialog).toBeVisible()
  await expect(dialog).toContainText('移入回收站')
  await expect(dialog).toContainText('3')
  await expect(dialog).not.toContainText('审批')
  await page.screenshot({ path: 'test-results/personal-kb-recovery/delete-confirm.png', fullPage: true })

  state.failDelete = { status: 409, error: { success: false, error: { code: 1005, message: '该知识库已发布或受组织策略约束，仍受保护', details: { reason: 'published_or_policy_bound' } } } }
  await dialog.getByRole('button', { name: '删除', exact: true }).click()
  const toast = page.locator('.t-message').last()
  await expect(toast).toContainText('已发布')
  await expect(toast).not.toContainText('审批')
  await expect(toast).not.toContainText('error code')
  await expect.poll(() => state.deleteHeaders.at(-1)?.['idempotency-key'] || '').not.toBe('')

  state.failDelete = null
  await openDeleteMenu()
  await dialog.getByRole('button', { name: '删除', exact: true }).click()
  await expect.poll(() => state.deleted).toEqual(['personal-kb'])
  await expect.poll(() => state.deleteHeaders.at(-1)?.['idempotency-key'] || '').not.toBe('')
})

test('empty personal KB deletion confirmation states recovery without a document count', async ({ page }) => {
  const state = await boot(page, {})
  state.kbs = [kb({ id: 'empty-kb', name: 'Empty KB', knowledge_count: 0 })]
  await goto(page, { role: 'owner' })
  const card = page.locator('.kb-card').first()
  await card.locator('.more-wrap').first().click()
  await page.locator('.popup-menu-item.delete:visible').click()
  const dialog = page.locator('.t-dialog:visible')
  await expect(dialog).toContainText('空知识库')
  await expect(dialog).toContainText('Empty KB')
})

test('personal container restore flow, pagination beyond 100, real restore error and tenant-switch pending response', async ({ page }) => {
  const state = await boot(page, {})
  const oldRows = Array.from({ length: 101 }, (_, i) => ({
    id: `rec-${i + 1}`, knowledge_base_id: `kb-${i + 1}`, tenant_id: 1,
    name: `Personal KB ${i + 1}`, reason: '', trashed_at: '2026-12-22T02:00:00Z',
    document_count: i === 0 ? 5 : 1, status: i === 1 ? 'restoring' : 'trashed', can_restore: true,
  }))
  state.personal = oldRows
  state.personalByTenant['1'] = oldRows
  state.personalByTenant['2'] = [{
    id: 'new-rec', knowledge_base_id: 'new-kb', tenant_id: 2, name: 'Second Space KB',
    reason: '', trashed_at: '2026-12-22T03:00:00Z', document_count: 2, status: 'trashed', can_restore: true,
  }]
  await goto(page, { path: '/platform/knowledge-assets?scope=personal-kb', role: 'owner' })
  await expect(page.locator('.personal-container-pane')).toContainText('Personal KB 1', { timeout: 15000 })
  for (let i = 0; i < 5; i++) {
    const next = page.locator('.personal-container-pane .t-pagination .t-pagination__btn-next')
    if (await next.isEnabled()) await next.click()
  }
  await expect(page.locator('.personal-container-pane')).toContainText('Personal KB 101', { timeout: 15000 })
  await page.screenshot({ path: 'test-results/personal-kb-recovery/personal-pagination.png', fullPage: true })

  const first = page.locator('.personal-container-pane .t-pagination').getByText('1', { exact: true }).first()
  await first.click()
  await page.getByRole('button', { name: '恢复知识库' }).first().click()
  const dialog = page.locator('.t-dialog:visible')
  await expect(dialog).toContainText('Personal KB 1')
  await expect(dialog).toContainText('5')
  await page.screenshot({ path: 'test-results/personal-kb-recovery/restore-confirm.png', fullPage: true })
  state.failRestore = { status: 409, error: { success: false, error: { code: 1005, message: 'embedding model unavailable', details: { reason: 'embedding_model_unavailable' } } } }
  await dialog.getByRole('button', { name: '恢复知识库' }).click()
  const restoreError = page.locator('.t-message').last()
  await expect(restoreError).toContainText('嵌入模型')
  await expect(restoreError).not.toContainText('error code')
  await expect(restoreError).not.toContainText('审批')
  await expect.poll(() => state.restoreHeaders.at(-1)?.['idempotency-key'] || '').not.toBe('')
  await expect(dialog).toBeVisible()
  state.failRestore = null
  await dialog.getByRole('button', { name: '恢复知识库' }).click()
  await expect.poll(() => state.restored).toEqual(['rec-1'])
  await expect.poll(async () => {
    const texts = await page.locator('.t-dialog:visible').allTextContents()
    expect(texts.some(text => text.includes('恢复“”及其中 0 份文档'))).toBe(false)
    return texts.length
  }, { timeout: 15000 }).toBe(0)

  // Open a pending restore dialog on the old tenant, hold an old-tenant list
  // response, then switch to a different tenant fixture while it is pending.
  await page.getByRole('button', { name: '恢复知识库' }).first().click()
  await expect(dialog).toBeVisible()
  await expect(dialog).toContainText('Personal KB 2')
  state.holdOldTenantList = true
  await page.locator('.recycle-heading').getByRole('button', { name: '刷新' }).evaluate((el: HTMLButtonElement) => el.click())
  await expect.poll(() => state.oldPending).toBe(1)
  await page.evaluate(() => {
    const h = (window as any).__kbRecoveryHarness
    h.auth.setSelectedTenant(2, 'Second Space')
  })
  await expect(page.locator('.personal-container-pane')).toContainText('Second Space KB', { timeout: 15000 })
  await expect(page.locator('.personal-container-pane')).not.toContainText('Personal KB 1')
  await expect(dialog).not.toBeVisible({ timeout: 15000 })
  // A new row opens a fresh dialog, proving the old pending target was cleared.
  await page.locator('.personal-container-pane').getByRole('button', { name: '恢复知识库' }).first().click()
  await expect(dialog).toBeVisible()
  await expect(dialog).toContainText('Second Space KB')
  await expect(dialog).not.toContainText('Personal KB 1')
  await dialog.getByRole('button', { name: '取消' }).click().catch(async () => {
    await page.keyboard.press('Escape')
  })
  // Release the late old-tenant response; it must not refill the new tenant view.
  const releaseOld = state.releaseOld
  expect(releaseOld).toBeTruthy()
  releaseOld!()
  await expect.poll(() => state.personalTenants.includes('2')).toBe(true)
  await page.waitForTimeout(250)
  await expect(page.locator('.personal-container-pane')).toContainText('Second Space KB')
  await expect(page.locator('.personal-container-pane')).not.toContainText('Personal KB 1')
})

test('personal recycle list and restore errors use friendly localized messages', async ({ page }) => {
  const state = await boot(page, {})
  state.failPersonalList = { status: 409, error: { success: false, error: { code: 1005, message: 'technical', details: { reason: 'organization_workspace' } } } }
  await goto(page, { path: '/platform/knowledge-assets?scope=personal-kb', role: 'owner' })
  const alert = page.locator('.personal-container-pane .recycle-error')
  await expect(alert).toContainText('组织', { timeout: 15000 })
  await expect(alert).not.toContainText('error code')
  await expect(alert).not.toContainText('审批')
  state.failPersonalList = null
  state.personal = [{
    id: 'rec-err', knowledge_base_id: 'personal-kb', tenant_id: 1, name: 'Restore Error KB',
    reason: '', trashed_at: '2026-12-22T02:00:00Z', document_count: 1, status: 'trashed', can_restore: true,
  }]
  await page.locator('.recycle-heading').getByRole('button', { name: '刷新' }).click()
  await expect(page.locator('.personal-container-pane')).toContainText('Restore Error KB', { timeout: 15000 })
  await page.locator('.personal-container-pane').getByRole('button', { name: '恢复知识库' }).first().click()
  state.failRestore = { status: 409, error: { success: false, error: { code: 1005, message: 'technical', details: { reason: 'document_not_recoverable' } } } }
  const dialog = page.locator('.t-dialog:visible')
  await dialog.getByRole('button', { name: '恢复知识库' }).click()
  const toast = page.locator('.t-message').last()
  await expect(toast).toContainText('解析')
  await expect(toast).not.toContainText('error code')
  await expect(toast).not.toContainText('审批')
})

test('non-personal workspace hides the personal tab silently and does not refetch on scope switches', async ({ page }) => {
  const state = await boot(page, {})
  state.failPersonalList = { status: 403, error: { success: false, error: { code: 1002, message: '当前无权操作此个人知识库', details: { reason: 'not_sole_personal_owner' } } } }
  await goto(page, { path: '/platform/knowledge-assets', role: 'owner' })
  await expect.poll(() => state.personalQueries.length, { timeout: 15000 }).toBe(1)
  await expect(page.locator('.recycle-scope-tabs .t-tabs__nav-item', { hasText: '已删个人知识库' })).toHaveCount(0)
  await expect(page.locator('.recycle-error')).toHaveCount(0)
  await expect(page.locator('.recycle-table')).toHaveCount(1)
  const before = state.personalQueries.length
  await page.locator('.recycle-scope-tabs .t-tabs__nav-item', { hasText: '空间回收站' }).click()
  await expect.poll(() => page.evaluate(() => (window as any).__kbRecoveryHarness.router.currentRoute.value.query.scope)).toBe('space')
  await page.locator('.recycle-scope-tabs .t-tabs__nav-item', { hasText: '我删除的' }).click()
  await expect.poll(() => page.evaluate(() => (window as any).__kbRecoveryHarness.router.currentRoute.value.query.scope)).toBe('mine')
  await page.waitForTimeout(300)
  expect(state.personalQueries.length, 'switching doc scopes must not re-request recovery-bin').toBe(before)
})

test('generic 403 without reason stays visible and an explicit refresh surfaces a real 500 message', async ({ page }) => {
  const state = await boot(page, {})
  // Legacy/generic 403 with code 1002 and the fixed message but no details.reason must NOT be silent.
  state.failPersonalList = { status: 403, error: { success: false, error: { code: 1002, message: '当前无权操作此个人知识库' } } }
  await goto(page, { path: '/platform/knowledge-assets', role: 'owner' })
  await expect.poll(() => state.personalQueries.length, { timeout: 15000 }).toBe(1)
  const personalTab = page.locator('.recycle-scope-tabs .t-tabs__nav-item', { hasText: '已删个人知识库' })
  await expect(personalTab).toBeVisible({ timeout: 15000 })
  await personalTab.click()
  const genericAlert = page.locator('.personal-container-pane .recycle-error')
  await expect(genericAlert).toBeVisible({ timeout: 15000 })
  await expect(genericAlert).toContainText('当前无权操作此个人知识库', { timeout: 15000 })

  state.failPersonalList = { status: 500, error: { success: false, error: { code: 1007, message: '服务器内部错误' } } }
  const before500 = state.personalQueries.length
  await page.locator('.recycle-heading').getByRole('button', { name: '刷新' }).click()
  await expect.poll(() => state.personalQueries.length, { timeout: 15000 }).toBeGreaterThan(before500)
  await expect(genericAlert).toContainText('服务器内部错误', { timeout: 15000 })
  await expect(genericAlert).not.toContainText('当前无权操作此个人知识库')
})

test('restoring the only row on the last personal page falls back to the previous valid page', async ({ page }) => {
  const state = await boot(page, {})
  state.personal = Array.from({ length: 21 }, (_, i) => ({
    id: `rec-${i + 1}`, knowledge_base_id: `kb-${i + 1}`, tenant_id: 1,
    name: `Personal KB ${i + 1}`, reason: '', trashed_at: '2026-12-22T02:00:00Z',
    document_count: 1, status: 'trashed', can_restore: true,
  }))
  await goto(page, { path: '/platform/knowledge-assets?scope=personal-kb', role: 'owner' })
  await expect(page.locator('.personal-container-pane tbody tr').first()).toContainText('Personal KB 1', { timeout: 15000 })
  const next = page.locator('.personal-container-pane .t-pagination .t-pagination__btn-next')
  await next.click()
  await expect(page.locator('.personal-container-pane')).toContainText('Personal KB 21', { timeout: 15000 })
  await expect(page.locator('.personal-container-pane tbody tr')).toHaveCount(1)

  await page.locator('.personal-container-pane').getByRole('button', { name: '恢复知识库' }).first().click()
  const dialog = page.locator('.t-dialog:visible')
  await expect(dialog).toContainText('Personal KB 21')
  await dialog.getByRole('button', { name: '恢复知识库' }).click()
  await expect.poll(() => state.restored).toEqual(['rec-21'])
  // After refresh the list clamps to page 1 with the 20 remaining rows.
  await expect.poll(() => state.personalQueries.at(-1) || '').toContain('page=1')
  await expect(page.locator('.personal-container-pane tbody tr')).toHaveCount(20)
  await expect(page.locator('.personal-container-pane tbody tr').last()).toContainText('Personal KB 20', { timeout: 15000 })
  const names = await page.locator('.personal-container-pane tbody tr td.document-name').allTextContents()
  expect(names).not.toContain('Personal KB 21')
})

test('URL deep link to the personal tab falls back silently to mine when not applicable', async ({ page }) => {
  const state = await boot(page, {})
  state.failPersonalList = { status: 403, error: { success: false, error: { code: 1002, message: '当前无权操作此个人知识库', details: { reason: 'not_personal_home' } } } }
  await goto(page, { path: '/platform/knowledge-assets?scope=personal-kb', role: 'owner' })
  await page.waitForFunction(() => Boolean((window as any).__kbRecoveryHarness), null, { timeout: 30000 })
  await expect.poll(() => page.evaluate(() => (window as any).__kbRecoveryHarness.router.currentRoute.value.query.scope))
    .toBe('mine')
  await expect(page.locator('.recycle-error')).toHaveCount(0)
  await expect(page.locator('.recycle-scope-tabs .t-tabs__nav-item', { hasText: '已删个人知识库' })).toHaveCount(0)
  await expect(page.locator('.recycle-table')).toHaveCount(1)
})
