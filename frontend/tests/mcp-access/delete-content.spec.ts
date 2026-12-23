import { test, expect } from '@playwright/test'
import { keyFixture } from './fixtures'

test('delete_content capability is an explicit unchecked opt-in that never backfills or broadens', async ({ page }) => {
  const api = await keyFixture(page)
  // Add a personal row that already carries explicit delete_content.
  api.rows.push({
    id: 9, name: '删除权限 Key', client_type: 'generic', scope_type: 'user_mcp', secret_available: true,
    status: 'active', personal_scope_mode: 'fixed', capabilities: ['retrieve', 'add_content', 'delete_content'],
    tenant_scopes: [{ tenant_id: 1, kb_scope_mode: 'all', knowledge_bases: [] }],
    created_at: '2026-10-01T00:00:00Z', updated_at: '',
  })
  api.rows.push({ ...api.rows.find(row => row.id === 9), id: 10, name: 'Delete-only regression', capabilities: ['retrieve', 'delete_content'] })
  await page.goto('/platform/mcp-access')
  const create = page.locator('.t-dialog:visible').filter({ has: page.getByPlaceholder('例如：个人知识检索') })
  const connection = page.locator('.t-dialog:visible').filter({ has: page.locator('.connection-identity') })
  const closeConnection = () => connection.locator('.t-dialog__close').first().click()

  // 1. Default creation never includes delete_content, and the checkbox is unchecked.
  await page.getByRole('button', { name: '创建个人 Key', exact: true }).click()
  await expect(create.getByPlaceholder('例如：个人知识检索')).toBeVisible()
  const deleteBox = create.locator('.delete-capability .t-checkbox')
  await expect(deleteBox).toBeVisible()
  await expect(deleteBox).not.toHaveClass(/t-is-checked/)
  await expect(create.locator('.delete-capability')).toContainText('删除文档（移入回收站）')
  await expect(create.locator('.delete-capability')).toContainText('默认关闭')
  await create.locator('input').first().fill('未授权删除 Key')
  await create.getByRole('button', { name: '创建个人 Key', exact: true }).click()
  await expect(connection.locator('.connection-identity')).toHaveAttribute('data-key-id', '100')
  expect(api.mutations[0].body.capabilities).not.toContain('delete_content')
  await closeConnection()

  // 2. Explicit opt-in adds delete_content while preserving add_content.
  await page.getByRole('button', { name: '创建个人 Key', exact: true }).click()
  await expect(create.getByPlaceholder('例如：个人知识检索')).toBeVisible()
  await create.locator('input').first().fill('可删除 Key')
  await deleteBox.click()
  await expect(deleteBox).toHaveClass(/t-is-checked/)
  await create.getByRole('button', { name: '创建个人 Key', exact: true }).click()
  await expect(connection.locator('.connection-identity')).toHaveAttribute('data-key-id', '101')
  expect(api.mutations[1].body.capabilities).toEqual(
    expect.arrayContaining(['retrieve', 'add_content', 'delete_content']),
  )
  await closeConnection()
  await page.getByPlaceholder('搜索 Key 名称').fill('可删除 Key')
  await expect(page.locator('.personal-key-card[data-key-id="101"]')).toContainText('删除文档（移入回收站）')
  await page.getByPlaceholder('搜索 Key 名称').fill('')

  // 3. Legacy fixed key #4 (capabilities ['retrieve']) shows delete_content
  // unchecked when edited and does not gain it on save.
  await page.getByPlaceholder('搜索 Key 名称').fill('指定知识 Key')
  const legacy = page.locator('.personal-key-card[data-key-id="4"]')
  await legacy.getByRole('button', { name: '管理', exact: true }).click()
  await page.locator('.t-drawer:visible').getByRole('button', { name: '修改范围', exact: true }).click()
  await expect(create.getByPlaceholder('例如：个人知识检索')).toHaveValue('指定知识 Key')
  await expect(create.locator('.delete-capability .t-checkbox')).not.toHaveClass(/t-is-checked/)
  await create.getByRole('button', { name: '保存修改', exact: true }).click()
  await expect(create).toHaveCount(0)
  const legacySave = api.mutations[2].body
  expect(legacySave.capabilities).not.toContain('delete_content')
  expect(legacySave.capabilities).toEqual(['retrieve'])

  // 4. A key that already has delete_content keeps it on edit.
  await page.getByPlaceholder('搜索 Key 名称').fill('删除权限 Key')
  const withDelete = page.locator('.personal-key-card[data-key-id="9"]')
  await withDelete.getByRole('button', { name: '管理', exact: true }).click()
  await page.locator('.t-drawer:visible').getByRole('button', { name: '修改范围', exact: true }).click()
  await expect(create.locator('.delete-capability .t-checkbox')).toHaveClass(/t-is-checked/)
  await create.getByRole('button', { name: '保存修改', exact: true }).click()
  await expect(create).toHaveCount(0)
  expect(api.mutations[3].body.capabilities).toEqual(
    expect.arrayContaining(['retrieve', 'add_content', 'delete_content']),
  )

  // 5. Rotation posts only expiry policy; the persisted capability set is read
  // back unchanged and cannot be widened by the client.
  await page.getByPlaceholder('搜索 Key 名称').fill('删除权限 Key')
  await page.locator('.personal-key-card[data-key-id="9"]').getByRole('button', { name: '管理', exact: true }).click()
  await page.locator('.t-drawer:visible').getByRole('button', { name: '重新生成 Secret', exact: true }).click()
  const rotateDialog = page.locator('.t-dialog:visible').filter({ hasText: '确认重新生成' })
  await rotateDialog.getByRole('button', { name: '确认重新生成', exact: true }).click()
  await expect(connection.locator('.connection-identity')).toHaveAttribute('data-key-id', '9')
  const rotate = api.mutations.find(m => m.path.endsWith('/9/rotate'))
  expect(rotate).toBeTruthy()
  expect(rotate!.body).not.toHaveProperty('capabilities')
  expect(api.rows.find(row => row.id === 9).capabilities).toEqual(['retrieve', 'add_content', 'delete_content'])
  await closeConnection()
  // 6. Unchecking deletion on a delete-only key sends exactly retrieve through
  // the real API wrapper. Unchecking on an add+delete key retains add_content.
  for (const [id, name, expected] of [
    [10, 'Delete-only regression', ['retrieve']],
    [9, '删除权限 Key', ['retrieve', 'add_content']],
  ] as const) {
    await page.getByPlaceholder('搜索 Key 名称').fill(name)
    await page.locator(`.personal-key-card[data-key-id="${id}"]`).getByRole('button', { name: '管理', exact: true }).click()
    await page.locator('.t-drawer:visible').getByRole('button', { name: '修改范围', exact: true }).click()
    const box = create.locator('.delete-capability .t-checkbox')
    await expect(box).toHaveClass(/t-is-checked/)
    await box.click()
    await expect(box).not.toHaveClass(/t-is-checked/)
    await create.getByRole('button', { name: '保存修改', exact: true }).click()
    await expect(create).toHaveCount(0)
    expect(api.mutations.at(-1)!.body.capabilities).toEqual(expected)
  }
  expect(api.pageErrors).toEqual([])
})
