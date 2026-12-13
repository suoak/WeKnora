<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { knowledgeSubmitterName, type KnowledgeSubmitterItem } from '@/utils/knowledgeSubmitter'
const props = defineProps<{ item: KnowledgeSubmitterItem }>()
const { t } = useI18n()
const ingestion = computed(() => props.item.ingestion)
const originalSubmitter = computed(() => knowledgeSubmitterName(props.item, ''))
const legacy = computed(() => !ingestion.value || ingestion.value.trigger === 'unknown')
const historicalOwner = computed(() => ingestion.value?.historical_owner?.name || '')
const person = computed(() => {
  if (ingestion.value?.trigger === 'schedule') return t('knowledgeBase.ingestion.scheduler')
  const name = ingestion.value?.initiator?.name || (legacy.value ? originalSubmitter.value : '')
  if (name) return name
  if (ingestion.value?.trigger === 'system') return t('knowledgeBase.ingestion.triggers.system')
  if (ingestion.value?.trigger === 'api' || ingestion.value?.api_key_id) return t('knowledgeBase.ingestion.triggers.api')
  if (legacy.value && ingestion.value?.authorized_user?.name) return ingestion.value.authorized_user.name
  if (legacy.value && historicalOwner.value) return historicalOwner.value
  return t(legacy.value ? 'knowledgeBase.historicalAttribution.record' : 'knowledgeBase.historicalAttribution.personNotRecorded')
})
const systemExecutor = computed(() => !ingestion.value?.initiator?.name
  && (['schedule', 'system', 'api'].includes(ingestion.value?.trigger || '') || !!ingestion.value?.api_key_id))
const personLabel = computed(() => {
  if (systemExecutor.value) return 'knowledgeBase.ingestion.executor'
  if (legacy.value && !ingestion.value?.initiator?.name && !originalSubmitter.value) {
    if (ingestion.value?.authorized_user?.name) return 'knowledgeBase.ingestion.authorizedUser'
    if (historicalOwner.value) return 'knowledgeBase.historicalAttribution.owner'
    return 'knowledgeBase.historicalAttribution.record'
  }
  return ingestion.value?.method === 'datasource_sync' && ingestion.value?.trigger !== 'unknown'
    ? 'knowledgeBase.ingestion.initiator' : 'knowledgeBase.submitter'
})
const method = computed(() => {
  const value = ingestion.value?.method || 'unknown'
  return ['manual_upload', 'datasource_sync', 'feishu_personal_oauth', 'api_mcp', 'background'].includes(value)
    ? t(`knowledgeBase.ingestion.methods.${value}`) : t('knowledgeBase.historicalAttribution.notRecorded')
})
const trigger = computed(() => {
  const value = ingestion.value?.trigger || 'unknown'
  return ['manual', 'schedule', 'api', 'system', 'document_reparse', 'source_reconciliation'].includes(value)
    ? t(`knowledgeBase.ingestion.triggers.${value}`) : t('knowledgeBase.historicalAttribution.notRecorded')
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
  ...(historicalOwner.value ? [
    [t('knowledgeBase.historicalAttribution.owner'), historicalOwner.value],
    [t('knowledgeBase.historicalAttribution.basis'), t(ingestion.value?.historical_attribution?.basis === 'kb_creation_audit'
      ? 'knowledgeBase.historicalAttribution.auditCreator' : 'knowledgeBase.historicalAttribution.registeredPerson')],
    [t('knowledgeBase.historicalAttribution.note'), t('knowledgeBase.historicalAttribution.inferredNote')],
    [t('knowledgeBase.historicalAttribution.originKB'), ingestion.value?.historical_attribution?.origin_knowledge_base_id],
    [t('knowledgeBase.historicalAttribution.batch'), ingestion.value?.historical_attribution?.batch_id],
    [t('knowledgeBase.historicalAttribution.recordedAt'), ingestion.value?.historical_attribution?.recorded_at],
  ] : []),
  [t('knowledgeBase.ingestion.time'), ingestion.value?.synced_at],
  ['sync_log_id', ingestion.value?.sync_log_id], ['task_id', ingestion.value?.task_id],
])
</script>

<template>
  <span class="ingestion-info" @click.stop>
    <span v-if="personLabel === 'knowledgeBase.historicalAttribution.record'">{{ person }}</span>
    <span v-else>{{ t(personLabel) }}: {{ person }}</span>
    <t-tag v-if="ingestion?.trigger === 'schedule'" size="small" variant="light">{{ t('knowledgeBase.ingestion.auto') }}</t-tag>
    <t-tag v-else-if="ingestion?.method === 'datasource_sync' && ingestion?.trigger === 'manual'" size="small" variant="light">{{ t('knowledgeBase.ingestion.manual') }}</t-tag>
    <span v-if="ingestion?.datasource_name" class="source-name" :title="ingestion.datasource_name">{{ ingestion.datasource_name }}</span>
    <t-tag v-if="personLabel === 'knowledgeBase.historicalAttribution.owner' && ingestion?.historical_owner?.kind !== 'test_account'" size="small" variant="light">{{ t('knowledgeBase.historicalAttribution.supplement') }}</t-tag>
    <t-tag v-if="ingestion?.historical_owner?.kind === 'test_account'" size="small" variant="light">{{ t('knowledgeBase.historicalAttribution.testAccount') }}</t-tag>
    <span v-if="ingestion?.authorized_user?.name && personLabel !== 'knowledgeBase.ingestion.authorizedUser'">{{ t('knowledgeBase.ingestion.authorizedUser') }}: {{ ingestion.authorized_user.name }}</span>
    <t-popup trigger="click" placement="bottom" :show-arrow="true">
      <button type="button" class="provenance-button">{{ t('knowledgeBase.ingestion.details') }}</button>
      <template #content>
        <dl class="provenance-details">
          <template v-for="[label, value] in details" :key="label">
            <dt>{{ label }}</dt><dd>{{ value || t('knowledgeBase.historicalAttribution.notRecorded') }}</dd>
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
