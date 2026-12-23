import test from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { apiErrorMessage, isTenantRequiredError, isUnifiedPersonalKey, personalCreateEligibility, personalEditedCapabilities, personalHasDeleteContent, personalKnowledgeRangePayload, personalPrivateScopeUpdate, personalScopeLoadMessage, PERSONAL_NO_WORKSPACE_MESSAGE } from './personalMcpPresentation.ts'
import type { MCPScopeOption, MCPTenantScope } from '../../api/mcpAccessKeys'

test('client name never upgrades a legacy or machine credential', () => {
  assert.equal(isUnifiedPersonalKey({ scope_type: 'user_mcp', capabilities: ['retrieve', 'enterprise_retrieve'] }), true)
  for (const capabilities of [['retrieve'], ['retrieve', 'chat'], ['retrieve', 'read_agents'], ['enterprise_retrieve'], ['retrieve', 'enterprise_retrieve', 'chat']] as any[]) {
    assert.equal(isUnifiedPersonalKey({ scope_type: 'user_mcp', capabilities }), false)
  }
  assert.equal(isUnifiedPersonalKey({ scope_type: 'tenant' as any, capabilities: ['retrieve', 'enterprise_retrieve'] }), false)
  assert.equal(isUnifiedPersonalKey({ scope_type: 'user_mcp', client_type: 'generic', capabilities: ['retrieve'] }), true)
  assert.equal(isUnifiedPersonalKey({ scope_type: 'user_mcp', client_type: 'workmate', capabilities: ['retrieve'] }), false)
})

test('explicit new private space preserves every old selected restriction', () => {
  const original: MCPTenantScope[] = [{ tenant_id: 1, kb_scope_mode: 'selected', knowledge_bases: [{ knowledge_base_id: 'one', source_type: 'owned' }] }]
  const snapshot = structuredClone(original)
  const options = [{ tenant_id: 7 }] as MCPScopeOption[]
  const scopes = personalPrivateScopeUpdate(original, [7, 7], options)
  assert.deepEqual(scopes, [...original, { tenant_id: 7, kb_scope_mode: 'all', knowledge_bases: [] }])
  assert.deepEqual(original, snapshot)
  assert.throws(() => personalPrivateScopeUpdate(original, [99], options))
  assert.deepEqual(personalPrivateScopeUpdate(original, [], []), original)
})

test('one existing navigation route and clear default/selected range without public-scope copy', () => {
  const view = readFileSync(new URL('./MCPAccessKeys.vue', import.meta.url), 'utf8')
  const router = readFileSync(new URL('../../router/index.ts', import.meta.url), 'utf8')
  assert.match(router, /path: "mcp-access"/)
  assert.match(router, /name: "mcpAccessCenter"/)
  assert.match(view, /<h1>MCP 接入<\/h1>/)
  assert.match(view, /将 KnowHub 企业知识连接到常用 AI 工具/)
  assert.doesNotMatch(view, /@click="openCreate"|v-model="personalConfig"/)
  const create = view.slice(view.indexOf('v-model:visible="personalCreateVisible"'), view.indexOf('v-model:visible="privateScopeVisible"'))
  assert.match(create, /有效期/)
  assert.doesNotMatch(create, /<label>.*(?:能力|模型|Agent|客户端)/)
  assert.match(create, /默认范围/)
  assert.match(create, /指定范围/)
  assert.match(create, /当前有权读取的私人知识/)
  assert.doesNotMatch(view.slice(0, view.indexOf('<script')), /Portal|公共知识|八个只读工具|动态全部个人授权空间/)
  assert.match(view, /personalKnowledgeRangePayload\(personalRange.value/)
  assert.match(view, /历史接入/)
  assert.match(view, /watch\(configVisible, visible => \{ if \(!visible\) clearPlaintextToken\(\)/)
})

const rangeOptions: MCPScopeOption[] = [{ tenant_id: 1, tenant_name: 'One', role: 'viewer', owned_knowledge_bases: [{ id: 'private-one', name: 'Private' }], shared_knowledge_bases: [{ knowledge_base: { id: 'shared-one', name: 'Shared' }, share_id: 'share-one', organization_id: 'org', org_name: 'Org', permission: 'read' }] }, { tenant_id: 2, tenant_name: 'Two', role: 'viewer', owned_knowledge_bases: [{ id: 'private-two', name: 'Other' }], shared_knowledge_bases: [] }]

test('default range preserves dynamic authorization and selected range never gains enterprise access', () => {
  const snapshot = structuredClone(rangeOptions)
  const defaults = personalKnowledgeRangePayload('default', {}, rangeOptions)
  assert.equal(defaults.personal_scope_mode, 'dynamic_all')
  assert.deepEqual(defaults.capabilities, ['retrieve', 'enterprise_retrieve', 'add_content'])
  assert.equal(defaults.tenant_scopes.length, 2)
  const selected = personalKnowledgeRangePayload('selected', { 1: ['owned:private-one', 'shared:shared-one:share-one', 'owned:private-one'] }, rangeOptions)
  assert.equal(selected.personal_scope_mode, 'fixed')
  assert.deepEqual(selected.capabilities, ['retrieve', 'add_content'])
  assert.deepEqual(selected.tenant_scopes, [{ tenant_id: 1, kb_scope_mode: 'selected', knowledge_bases: [{ knowledge_base_id: 'private-one', source_type: 'owned' }, { knowledge_base_id: 'shared-one', source_type: 'shared', kb_share_id: 'share-one' }] }])
  assert.deepEqual(rangeOptions, snapshot)
})

test('empty, public-only, foreign and stale selections cannot become all knowledge', () => {
  const invalidSelections: Array<Record<number, string[]>> = [{}, { 1: [] }, { 1: ['owned:public-only'] }, { 99: ['owned:private-two'] }, { 1: ['shared:shared-one:revoked-share'] }]
  for (const selections of invalidSelections) {
    assert.throws(() => personalKnowledgeRangePayload('selected', selections, rangeOptions))
  }
  assert.throws(() => personalKnowledgeRangePayload('default', {}, []))
})


test('builtin content creation preserves personal presentation without becoming generic ingest', () => {
  assert.equal(isUnifiedPersonalKey({ scope_type: 'user_mcp', client_type: 'generic', capabilities: ['retrieve', 'add_content'] }), true)
  assert.equal(isUnifiedPersonalKey({ scope_type: 'user_mcp', capabilities: ['retrieve', 'enterprise_retrieve', 'add_content'] }), true)
  assert.equal(isUnifiedPersonalKey({ scope_type: 'user_mcp', capabilities: ['retrieve', 'ingest'] as any }), false)
})

test('personal content capability is fixed and the isolated entry remains read-only', () => {
  const view = readFileSync(new URL('./MCPAccessKeys.vue', import.meta.url), 'utf8')
  assert.doesNotMatch(view, /setContentCapability|允许新增内容|toggleCapability\('add_content'/)
  assert.match(view, /支持新增知识和上传文档/)
  assert.match(view, /仅限本人当前有编辑权限的知识库/)
  assert.match(view, /云内地址仅支持查询和读取/)
  assert.match(view, /connectionEnvironment.value\)/)
})

test('personal creation requires successfully loaded eligible scopes', () => {
  const option = { tenant_id: 10015 }
  assert.equal(personalCreateEligibility(false, true, '', [option]), true)
  assert.equal(personalCreateEligibility(true, true, '', [option]), false)
  assert.equal(personalCreateEligibility(false, false, '', [option]), false)
  assert.equal(personalCreateEligibility(false, true, '无法加载可用工作空间', [option]), false)
  assert.equal(personalCreateEligibility(false, true, '', []), false)
  assert.equal(personalCreateEligibility(false, true, '', [{ tenant_id: 0 }, { tenant_id: Number.NaN }]), false)
  assert.equal(personalCreateEligibility(false, true, '', [{ tenant_id: 0 }, option]), true)
})

test('API error messages read request error shapes and preserve fallbacks', () => {
  assert.equal(apiErrorMessage(new Error('network down'), 'fallback'), 'network down')
  assert.equal(apiErrorMessage('plain failure', 'fallback'), 'plain failure')
  assert.equal(apiErrorMessage({ message: 'Workspace required', code: 'TENANT_REQUIRED' }, 'fallback'), 'Workspace required')
  assert.equal(apiErrorMessage({ error: 'Workspace required', code: 'TENANT_REQUIRED' }, 'fallback'), 'Workspace required')
  assert.equal(apiErrorMessage({ error: { code: 1007, message: 'failed to load workspace knowledge bases' }, success: false }, 'fallback'), 'failed to load workspace knowledge bases')
  assert.equal(apiErrorMessage({ error: { code: 1007, message: 'inner' }, message: 'outer' }, 'fallback'), 'outer')
  assert.equal(apiErrorMessage({ message: '  ', error: 'usable' }, 'fallback'), 'usable')
  assert.equal(apiErrorMessage({}, 'fallback'), 'fallback')
  assert.equal(apiErrorMessage(null, 'fallback'), 'fallback')
  assert.equal(apiErrorMessage(new Error('   '), 'fallback'), 'fallback')
})

test('tenant-required scope failures become an actionable join-space message', () => {
  assert.equal(isTenantRequiredError({ code: 'TENANT_REQUIRED', error: 'Workspace required' }), true)
  assert.equal(isTenantRequiredError({ error: { code: 'TENANT_REQUIRED', message: 'Workspace required' }, success: false }), true)
  assert.equal(isTenantRequiredError({ message: 'Workspace required' }), true)
  assert.equal(isTenantRequiredError('TENANT_REQUIRED'), true)
  assert.equal(isTenantRequiredError({ error: 'Workspace required', code: 'OTHER' }), true)
  assert.equal(isTenantRequiredError({ message: 'failed to load workspace knowledge bases' }), false)
  assert.equal(isTenantRequiredError(new Error('network down')), false)
  assert.equal(isTenantRequiredError(null), false)
  assert.equal(personalScopeLoadMessage({ error: 'Workspace required', code: 'TENANT_REQUIRED' }), PERSONAL_NO_WORKSPACE_MESSAGE)
  assert.equal(personalScopeLoadMessage({ message: 'failed to load workspace knowledge bases' }), 'failed to load workspace knowledge bases')
  assert.equal(personalScopeLoadMessage({}), '无法加载可用工作空间，请检查网络后重试')
})

test('personal creation uses live loaded scopes rather than cached user home tenant', () => {
  const view = readFileSync(new URL('./MCPAccessKeys.vue', import.meta.url), 'utf8')
  assert.doesNotMatch(view, /useAuthStore|auth\.user/)
  assert.doesNotMatch(view, /请先确认当前账号具有有效的个人空间/)
  assert.match(view, /const canCreatePersonal = computed\(\(\) => personalCreateEligibility\(loading\.value, scopeLoaded\.value, scopeError\.value, options\.value\)\)/)
  assert.match(view, /:disabled="!canCreatePersonal" @click="openPersonalCreate"/)
  assert.match(view, /Promise\.allSettled\(\[listMCPAccessKeys\(\), getMCPAccessKeyScopeOptions\(\)\]\)/)
  assert.match(view, /scopeLoaded\.value = true/)
  assert.match(view, /PERSONAL_NO_WORKSPACE_MESSAGE/)
  assert.match(view, /class="scope-load-error"/)
  assert.match(view, /class="scope-load-empty"/)
  assert.match(view, /isTenantRequiredError\(keyResult\.reason\)/)
  assert.match(view, /personalScopeLoadMessage\(scopeResult\.reason\)/)
})

test('request error typing supports raw nested backend error without changing UI primitives', () => {
  const view = readFileSync(new URL('./MCPAccessKeys.vue', import.meta.url), 'utf8')
  assert.doesNotMatch(view, /instanceof Error \? error\.message/)
})

test('delete_content is an explicit opt-in checkbox that never backfills legacy or add-only keys', () => {
  const view = readFileSync(new URL('./MCPAccessKeys.vue', import.meta.url), 'utf8')
  const presentation = readFileSync(new URL('./personalMcpPresentation.ts', import.meta.url), 'utf8')
  // Legacy and add-only capabilities keep their exact sets without delete_content.
  assert.deepEqual(personalEditedCapabilities(['retrieve', 'add_content'], false), ['retrieve', 'add_content'])
  assert.deepEqual(personalEditedCapabilities(['retrieve', 'enterprise_retrieve'], false), ['retrieve', 'enterprise_retrieve'])
  assert.equal(personalHasDeleteContent(['retrieve', 'add_content']), false)
  assert.equal(personalHasDeleteContent(['retrieve', 'delete_content']), true)
  // The explicit delete checkbox round-trips without adding add_content when absent.
  assert.deepEqual(personalEditedCapabilities(['retrieve', 'add_content'], true), ['retrieve', 'add_content', 'delete_content'])
  assert.deepEqual(personalEditedCapabilities(['retrieve', 'delete_content'], true), ['retrieve', 'delete_content'])
  // Removing the checkbox returns to the original add-only set.
  assert.deepEqual(personalEditedCapabilities(['retrieve', 'add_content', 'delete_content'], false), ['retrieve', 'add_content'])
  assert.deepEqual(personalEditedCapabilities(['retrieve', 'delete_content'], false), ['retrieve'])
  assert.deepEqual(personalEditedCapabilities(['delete_content'], false), [])
  assert.deepEqual(personalEditedCapabilities(['retrieve', 'enterprise_retrieve', 'chat', 'read_agents', 'delete_content'], false), ['retrieve', 'enterprise_retrieve', 'chat', 'read_agents'])
  assert.deepEqual(personalEditedCapabilities(undefined, false), [])
  // An explicit empty edit is rejected with the existing UI validation, not defaulted.
  assert.match(view, /const error = validation\(0\) \|\| validation\(3\) \|\| validation\(4\)/)
  // Fresh creation defaults to unchecked; the capability label is distinct.
  assert.match(view, /capabilities = ref<MCPCapability\[\]>\(\['retrieve', 'chat', 'add_content'\]\)/)
  assert.match(view, /capabilities\.value = \['retrieve', 'enterprise_retrieve', 'add_content'\]/)
  assert.doesNotMatch(view, /capabilities\.value = \[[^\]]*delete_content/)
  assert.match(view, /PERSONAL_DELETE_CAPABILITY_LABEL/)
  assert.match(presentation, /PERSONAL_DELETE_CAPABILITY_LABEL = '删除文档（移入回收站）'/)
  // Client labels/hints are not server authorization: rotation never adds the scope.
  const lifecycle = readFileSync(new URL('./mcpAccessLifecycle.ts', import.meta.url), 'utf8')
  assert.match(lifecycle, /capabilities: Array\.isArray\(credential\.capabilities\) \? \[\.\.\.credential\.capabilities\] : \[\]/)
})
