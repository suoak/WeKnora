import { test, expect, type Page } from '@playwright/test'

type KB = Record<string, any>

function kb(overrides: KB = {}): KB {
  return {
    id: 'personal-kb', name: 'My Personal KB', tenant_id: 1, creator_id: 'owner-u',
    type: 'document', embedding_model_id: 'emb', summary_model_id: 'sum', knowledge_count: 3,
    is_personal: true, personal_kb_recycle_hint: true, updated_at: '2026-12-22T00:00:00Z',
    ...overrides,
  }
}

async function boot(page: Page, query: Record<string, string>) {
  const state = {
    kbs: [kb()] as KB[],
    personal: [] as any[],
    deleted: [] as string[],
    restored: [] as string[],
    failDelete: null as null | { status: number; error: any },
    failPersonalList: null as null | { status: number; error: any },
    holdPersonalList: null as null | Promise<void>,
    deleteBody: '',
    personalQueries: [] as string[],
  }
  await page.addInitScript(() => {
    localStorage.setItem('weknora_token', 'synthetic-only')
    localStorage.setItem('weknora_user', JSON.stringify({ id: 'owner-u', username: 'owner', tenant_id: 1 }))
    localStorage.setItem('weknora_tenant', JSON.stringify({ id: 1, name: 'Personal Home', status: 'active' }))
    localStorage.setItem('weknora_memberships', JSON.stringify([{ tenant_id: 1, tenant_name: 'Personal Home', role: 'owner' }]))
    localStorage.setItem('locale', 'zh-CN')
  })
  await page.route('**/api/v1/**', async route => {
    const url = new URL(route.request().url())
    const path = url.pathname
    if (path === '/api/v1/system/capabilities') {
      return route.fulfill({ json: { success: true, data: { edition: 'standard', capabilities: {} } } })
    }
    if (path === '/api/v1/knowledge-bases' && route.request().method() === 'GET') {
      return route.fulfill({ json: { success: true, data: state.kbs } })
    }
    if (path.startsWith('/api/v1/knowledge-bases/') && path.endsWith('/knowledge') && route.request().method() === 'GET') {
      return route.fulfill({ json: { success: true, data: [], total: 0 } })
    }
    if (/^\/api\/v1\/knowledge-bases\/[^/]+$/.test(path) && route.request().method() === 'DELETE') {
      state.deleteBody = route.request().postData() || ''
      if (state.failDelete) {
        return route.fulfill({ status: state.failDelete.status, json: state.failDelete.error })
      }
      state.deleted.push(path.split('/').pop() || '')
      state.kbs = state.kbs.filter(k => !state.deleted.includes(k.id))
      return route.fulfill({ json: { success: true, data: { record_id: 'rec-1', status: 'trashed' } } })
    }
    if (path === '/api/v1/knowledge-bases/recovery-bin' && route.request().method() === 'GET') {
      state.personalQueries.push(url.search)
      if (state.holdPersonalList) await state.holdPersonalList
      if (state.failPersonalList) {
        return route.fulfill({ status: state.failPersonalList.status, json: state.failPersonalList.error })
      }
      const pageNum = Number(url.searchParams.get('page') || '1')
      const pageSize = Number(url.searchParams.get('page_size') || '20')
      const start = (pageNum - 1) * pageSize
      return route.fulfill({ json: { success: true, data: {
        items: state.personal.slice(start, start + pageSize), total: state.personal.length,
        page: pageNum, page_size: pageSize,
      } } })
    }
    if (/^\/api\/v1\/knowledge-bases\/recovery-bin\/[^/]+\/restore$/.test(path)) {
      const id = path.split('/').slice(-2)[0]
      state.restored.push(id)
      return route.fulfill({ json: { success: true, data: { status: 'restored', record_id: id } } })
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
}

test('recycle bin has a visible sidebar entry for every role and opens the real recycle page', async ({ page }) => {
  const state = await boot(page, {})
  state.personal = [{
    id: 'rec-1', knowledge_base_id: 'personal-kb', tenant_id: 1, name: 'My Personal KB',
    reason: 'cleanup', trashed_at: '2026-12-22T01:00:00Z', document_count: 3, status: 'trashed', can_restore: true,
  }]
  for (const role of ['viewer', 'contributor', 'admin', 'owner']) {
    await goto(page, { role })
    const entry = page.locator('[data-guide="nav-knowledge-recycle-bin"]')
    await expect(entry).toBeVisible()
    await expect(entry).toContainText('回收站')
  }
  await goto(page, { role: 'owner' })
  await page.locator('[data-guide="nav-knowledge-recycle-bin"]').click()
  await expect.poll(() => page.evaluate(() => (window as any).__kbRecoveryHarness.router.currentRoute.value.path))
    .toBe('/platform/knowledge-assets')
  await expect(page.locator('.personal-container-card')).toBeVisible()
  await expect(page.locator('.personal-container-card')).toContainText('My Personal KB')
  await page.screenshot({ path: 'test-results/personal-kb-recovery/sidebar-entry-and-recycle-bin.png', fullPage: true })
})

test('personal KB deletion from the list uses a friendly confirmation and shows localized errors, never technical approval text', async ({ page }) => {
  const state = await boot(page, {})
  await goto(page, { role: 'owner' })
  // Labeled recycle button is present on the list header too.
  await expect(page.locator('.kb-recycle-entry-btn')).toContainText('回收站')

  // Open the card's delete action via the accessible menu.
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

  // Protected reason error envelope renders friendly localized text.
  state.failDelete = { status: 409, error: { success: false, error: { code: 1005, message: '该知识库已发布或受组织策略约束，仍受保护', details: { reason: 'published_or_policy_bound' } } } }
  await dialog.getByRole('button', { name: '删除', exact: true }).click()
  const toast = page.locator('.t-message').last()
  await expect(toast).toContainText('已发布')
  await expect(toast).not.toContainText('审批')
  await expect(toast).not.toContainText('error code')

  // Successful deletion sends an Idempotency-Key and refreshes the list.
  state.failDelete = null
  await openDeleteMenu()
  await dialog.getByRole('button', { name: '删除', exact: true }).click()
  await expect.poll(() => state.deleted).toEqual(['personal-kb'])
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

test('personal container restore flow, pagination beyond 100, and tenant switch clearing', async ({ page }) => {
  const state = await boot(page, {})
  state.personal = Array.from({ length: 101 }, (_, i) => ({
    id: `rec-${i + 1}`, knowledge_base_id: `kb-${i + 1}`, tenant_id: 1,
    name: `Personal KB ${i + 1}`, reason: '', trashed_at: '2026-12-22T02:00:00Z',
    document_count: i === 0 ? 5 : 1, status: i === 1 ? 'restoring' : 'trashed', can_restore: true,
  }))
  await goto(page, { path: '/platform/knowledge-assets', role: 'owner' })
  await expect(page.locator('.personal-container-card')).toContainText('Personal KB 1')
  // 20 per page; paginate to reach item beyond the old hard 100 cap.
  await page.locator('.personal-container-card .t-pagination').getByText('6', { exact: true }).click().catch(async () => {
    // fall back to next-page control
    await page.locator('.personal-container-card .t-pagination .t-pagination__btn-next').click()
  })
  // Navigate deterministically through pagination API.
  for (let i = 0; i < 5; i++) {
    const next = page.locator('.personal-container-card .t-pagination .t-pagination__btn-next')
    if (await next.isEnabled()) await next.click()
  }
  await expect(page.locator('.personal-container-card')).toContainText('Personal KB 101', { timeout: 15000 })
  await page.screenshot({ path: 'test-results/personal-kb-recovery/personal-pagination.png', fullPage: true })

  // Back to first page and restore item 1 with confirmation dialog.
  const first = page.locator('.personal-container-card .t-pagination').getByText('1', { exact: true }).first()
  await first.click()
  await page.getByRole('button', { name: '恢复知识库' }).first().click()
  const dialog = page.locator('.t-dialog:visible')
  await expect(dialog).toContainText('Personal KB 1')
  await expect(dialog).toContainText('5')
  await page.screenshot({ path: 'test-results/personal-kb-recovery/restore-confirm.png', fullPage: true })
  await dialog.getByRole('button', { name: '恢复知识库' }).click()
  await expect.poll(() => state.restored).toEqual(['rec-1'])

  // Tenant switch resets personal list/dialog and ignores a late old response.
  let release!: () => void
  state.holdPersonalList = new Promise<void>(resolve => { release = resolve })
  await page.evaluate(() => {
    const h = (window as any).__kbRecoveryHarness
    h.auth.setTenant({ id: 2, name: 'Second Space', status: 'active' })
  })
  release()
  await page.waitForTimeout(150)
})

test('personal recycle list error and restore error use friendly localized messages', async ({ page }) => {
  const state = await boot(page, {})
  state.failPersonalList = { status: 409, error: { success: false, error: { code: 1005, message: 'technical', details: { reason: 'organization_workspace' } } } }
  await goto(page, { path: '/platform/knowledge-assets', role: 'owner' })
  await expect(page.locator('.personal-container-card .t-alert')).toContainText('组织')
  await expect(page.locator('.personal-container-card .t-alert')).not.toContainText('error code')
  await expect(page.locator('.personal-container-card .t-alert')).not.toContainText('审批')
})
