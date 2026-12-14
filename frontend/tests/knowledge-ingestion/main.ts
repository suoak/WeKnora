import { createApp, h, ref } from 'vue'
import { createPinia } from 'pinia'
import { createI18n } from 'vue-i18n'
import TDesign from 'tdesign-vue-next'
import 'tdesign-vue-next/dist/tdesign.css'
import '@/assets/theme/theme.css'
import zhCN from '@/i18n/locales/zh-CN'
import enUS from '@/i18n/locales/en-US'
import jaJP from '@/i18n/locales/ja-JP'
import koKR from '@/i18n/locales/ko-KR'
import ruRU from '@/i18n/locales/ru-RU'
import DocumentListView from '@/views/knowledge/components/DocumentListView.vue'
import DocumentCardView from '@/views/knowledge/components/DocumentCardView.vue'
import { installTDesignIconOfflineGuard } from '@/utils/tdesign-icon-offline'

// Isolated real-component fixture. No production login or backend writes.
installTDesignIconOfflineGuard()
const provenance = { datasource_name: '研发飞书云盘', owner: { name: '负责人乙' },
  method: 'datasource_sync', synced_at: '2026-12-13T00:00:00Z', sync_log_id: 'synthetic-run-001', task_id: 'synthetic-task-001' }
const common = { parse_status: 'completed', summary_status: 'completed', channel: 'feishu_drive', file_type: 'md',
  file_size: 1024, updated_at: '2026-12-13T00:00:00Z', created_at: '2026-12-13T00:00:00Z', description: '合成验收数据，不连接生产。' }
const items = [
  { ...common, id: 'scheduled', file_name: '自动同步文档.md', ingestion: { ...provenance, trigger: 'schedule' } },
  { ...common, id: 'manual', file_name: '手动同步文档.md', submitter: { kind: 'user', name: '原提交人戊' }, ingestion: { ...provenance, trigger: 'manual', initiator: { kind: 'user', name: '触发人甲' } } },
  { ...common, id: 'upload', file_name: '手动上传文档.md', channel: 'web', submitter: { kind: 'user', name: '上传人丙' }, ingestion: { method: 'manual_upload', trigger: 'manual', initiator: { kind: 'user', name: '上传人丙' } } },
  { ...common, id: 'oauth', file_name: 'OAuth 导入文档.md', channel: 'feishu_personal', ingestion: { method: 'feishu_personal_oauth', trigger: 'system', authorized_user: { name: '授权人丁' } } },
  { ...common, id: 'api', file_name: 'API 导入文档.md', channel: 'api', ingestion: { method: 'api_mcp', trigger: 'api' } },
  { ...common, id: 'legacy-oauth', file_name: '历史 OAuth 归属文档.md', channel: 'feishu_personal', ingestion: { method: 'feishu_personal_oauth', trigger: 'unknown', authorized_user: { name: '历史授权人己' } } },
]
const history = { role: 'historical_owner', inferred: true, basis: 'kb_creation_audit',
  batch_id: 'synthetic-history-batch', origin_knowledge_base_id: 'original-kb', recorded_at: '2026-12-13T00:00:00Z' }
items.push(
  { ...common, id: 'historical-audit', file_name: 'Historical audit.md', ingestion: { method: 'unknown', trigger: 'unknown',
    historical_owner: { name: 'Historical owner' }, historical_attribution: history } } as any,
  { ...common, id: 'historical-register', file_name: 'Historical register.md', ingestion: { method: 'unknown', trigger: 'unknown',
    historical_owner: { name: 'Registered owner' }, historical_attribution: { ...history, basis: 'kb_creator_record' } } } as any,
  { ...common, id: 'historical-empty', file_name: 'Historical record.md' } as any,
  { ...common, id: 'historical-verified', file_name: 'Verified submitter.md', submitter: { kind: 'user', name: 'Verified person' },
    ingestion: { method: 'unknown', trigger: 'unknown', historical_owner: { name: 'Historical owner' }, historical_attribution: history } } as any,
)
items.push({ ...common, id: 'historical-test-account', file_name: 'Historical acceptance account.md',
  ingestion: { method: 'unknown', trigger: 'unknown', historical_owner: { name: 'Recorded QA account', kind: 'test_account' },
    historical_attribution: history } } as any)
items.push(
  { ...common, id: 'gitlab', channel: 'gitlab', file_name: 'GitLab.md', file_size: 602521.6,
    submitter: { kind: 'user', name: 'chenmin3' }, ingestion: { ...provenance, trigger: 'schedule' } } as any,
  { ...common, id: 'wiki', channel: 'feishu', file_name: '飞书知识库.md',
    submitter: { kind: 'user', name: 'zhangsan' }, ingestion: { ...provenance, trigger: 'schedule' } } as any,
  { ...common, id: 'confluence', channel: 'confluence', file_name: 'Confluence.md',
    ingestion: { ...provenance, trigger: 'manual', initiator: { kind: 'user', name: 'Confluence user' } } } as any,
  { ...common, id: 'long', channel: 'gitlab', file_name: 'Long username.md',
    submitter: { kind: 'user', name: 'A-very-long-confirmed-username-长用户名-'.repeat(4) }, ingestion: { ...provenance, trigger: 'schedule' } } as any,
  { ...common, id: 'spoofed', file_name: 'Unverified metadata.md', metadata: { submitter: { name: 'Spoofed person' } },
    ingestion: { method: 'datasource_sync', trigger: 'unknown' } } as any,
)
const lang = new URLSearchParams(location.search).get('lang') || 'zh-CN'
const app = createApp({ setup() {
  const view = ref('list')
  const props = { items, kbId: 'synthetic-kb', selectedIds: new Set<string>(), canEdit: false, canDownload: false,
    canMutateKnowledge: false,
    moveMenuMode: 'normal' as const, moveTargetKbs: [], moveTargetsLoading: false, moveSelectedTargetName: '', moveMode: 'reuse_vectors' as const, moveSubmitting: false }
  return () => h('main', { style: 'max-width:1200px;margin:32px auto;padding:16px;font-family:sans-serif' }, [
    h('h1', '文档信息展示验收'), h('p', '实际列表和卡片组件 · 合成数据 · 无生产连接'),
    h('button', { id: 'list', onClick: () => { view.value = 'list' } }, '列表视图'),
    h('button', { id: 'card', onClick: () => { view.value = 'card' } }, '卡片视图'),
    h('div', { id: 'view', 'data-view': view.value, style: 'margin-top:20px;container-type:inline-size;container-name:doc-card-area' }, [h(view.value === 'list' ? DocumentListView : DocumentCardView,
      { ...props, ...(view.value === 'list' ? { traceVisibleIds: {} } : { traceAvailableById: {}, batchMode: false }) })]),
  ])
} })
app.use(createPinia()).use(TDesign).use(createI18n({ legacy: false, locale: lang, messages: { 'zh-CN': zhCN, 'en-US': enUS, 'ja-JP': jaJP, 'ko-KR': koKR, 'ru-RU': ruRU } })).mount('#app')
