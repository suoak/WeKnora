<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { knowledgeSubmitterName, type KnowledgeSubmitterItem } from '@/utils/knowledgeSubmitter'
const props = defineProps<{ item: KnowledgeSubmitterItem }>()
const { t } = useI18n()
const ingestion = computed(() => props.item.ingestion)
const originalSubmitter = computed(() => knowledgeSubmitterName(props.item, ''))
const person = computed(() => {
  if (ingestion.value?.trigger === 'schedule') return t('knowledgeBase.ingestion.scheduler')
  const legacy = !ingestion.value || ingestion.value.trigger === 'unknown'
  const name = ingestion.value?.initiator?.name || (legacy ? originalSubmitter.value : '')
  if (name) return name
  if (ingestion.value?.trigger === 'system') return t('knowledgeBase.ingestion.triggers.system')
  if (ingestion.value?.trigger === 'api' || ingestion.value?.api_key_id) return t('knowledgeBase.ingestion.triggers.api')
  return t('knowledgeBase.unknownSubmitter')
})
const systemExecutor = computed(() => !ingestion.value?.initiator?.name
  && (['schedule', 'system', 'api'].includes(ingestion.value?.trigger || '') || !!ingestion.value?.api_key_id))
const personLabel = computed(() => systemExecutor.value ? 'knowledgeBase.ingestion.executor'
  : ingestion.value?.method === 'datasource_sync' && ingestion.value?.trigger !== 'unknown'
    ? 'knowledgeBase.ingestion.initiator' : 'knowledgeBase.submitter')
const method = computed(() => {
  const value = ingestion.value?.method || 'unknown'
  return t(`knowledgeBase.ingestion.methods.${['manual_upload', 'datasource_sync', 'feishu_personal_oauth', 'api_mcp', 'background'].includes(value) ? value : 'unknown'}`)
})
const trigger = computed(() => {
  const value = ingestion.value?.trigger || 'unknown'
  return t(`knowledgeBase.ingestion.triggers.${['manual', 'schedule', 'api', 'system', 'document_reparse', 'source_reconciliation'].includes(value) ? value : 'unknown'}`)
})
const details = computed(() => [
  [t('knowledgeBase.ingestion.source'), ingestion.value?.datasource_name],
  [t('knowledgeBase.ingestion.owner'), ingestion.value?.owner?.name],
  [t('knowledgeBase.ingestion.method'), method.value],
  [t('knowledgeBase.ingestion.trigger'), trigger.value],
  ...(originalSubmitter.value ? [[t('knowledgeBase.submitter'), originalSubmitter.value]] : []),
  [t('knowledgeBase.ingestion.initiator'), systemExecutor.value ? t('knowledgeBase.ingestion.noHuman') : ingestion.value?.initiator?.name],
  ...(systemExecutor.value ? [[t('knowledgeBase.ingestion.executor'), person.value]] : []),
  ...(ingestion.value?.method === 'feishu_personal_oauth' ? [[t('knowledgeBase.ingestion.authorizedUser'), ingestion.value?.authorized_user?.name]] : []),
  ...(ingestion.value?.api_key_id ? [['API Key', `${ingestion.value.api_key_name || ''} (#${ingestion.value.api_key_id})`]] : []),
  [t('knowledgeBase.ingestion.time'), ingestion.value?.synced_at],
  ['sync_log_id', ingestion.value?.sync_log_id], ['task_id', ingestion.value?.task_id],
])
</script>

<template>
  <span class="ingestion-info" @click.stop>
    <span>{{ t(personLabel) }}: {{ person }}</span>
    <t-tag v-if="ingestion?.trigger === 'schedule'" size="small" variant="light">{{ t('knowledgeBase.ingestion.auto') }}</t-tag>
    <t-tag v-else-if="ingestion?.method === 'datasource_sync' && ingestion?.trigger === 'manual'" size="small" variant="light">{{ t('knowledgeBase.ingestion.manual') }}</t-tag>
    <span v-if="ingestion?.datasource_name" class="source-name" :title="ingestion.datasource_name">{{ ingestion.datasource_name }}</span>
    <span v-if="ingestion?.authorized_user?.name">{{ t('knowledgeBase.ingestion.authorizedUser') }}: {{ ingestion.authorized_user.name }}</span>
    <t-popup trigger="click" placement="bottom" :show-arrow="true">
      <button type="button" class="provenance-button">{{ t('knowledgeBase.ingestion.details') }}</button>
      <template #content>
        <dl class="provenance-details">
          <template v-for="[label, value] in details" :key="label">
            <dt>{{ label }}</dt><dd>{{ value || t('knowledgeBase.unknownSubmitter') }}</dd>
          </template>
        </dl>
      </template>
    </t-popup>
  </span>
</template>

<style scoped>
.ingestion-info { display: inline-flex; align-items: center; gap: 6px; max-width: 100%; flex-wrap: wrap; font-size: var(--app-text-sm); color: var(--td-text-color-secondary); }
.source-name { max-width: 140px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.provenance-button { padding: 0; border: 0; background: transparent; color: var(--td-brand-color); cursor: pointer; font: inherit; }
.provenance-details { display: grid; grid-template-columns: auto minmax(100px, 280px); gap: 6px 12px; margin: 8px; font-size: var(--app-text-sm); }
dt { color: var(--td-text-color-secondary); } dd { margin: 0; overflow-wrap: anywhere; white-space: normal; }
</style>
