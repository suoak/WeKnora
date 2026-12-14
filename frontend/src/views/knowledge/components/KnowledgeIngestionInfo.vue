<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { knowledgePersonSummary, type KnowledgeSubmitterItem } from '@/utils/knowledgeSubmitter'
const props = withDefaults(defineProps<{ item: KnowledgeSubmitterItem; showLabel?: boolean }>(), { showLabel: true })
const { t } = useI18n()
const summary = computed(() => knowledgePersonSummary(props.item))
const label = computed(() => t(summary.value.role === 'submitter'
  ? 'knowledgeBase.submitter' : `knowledgeBase.personSummary.${summary.value.role}`))
const person = computed(() => props.showLabel ? `${label.value}：${summary.value.name}` : summary.value.name)
</script>

<template>
  <span class="ingestion-info">
    <span v-if="summary.name" class="ingestion-person" :title="`${label}：${summary.name}`">{{ person }}</span>
    <span v-if="summary.sync" class="sync-badge">{{ t(`knowledgeBase.personSummary.${summary.sync}`) }}</span>
  </span>
</template>

<style scoped>
.ingestion-info { display: inline-flex; align-items: center; gap: 5px; min-width: 0; max-width: 100%; vertical-align: bottom; white-space: nowrap; font-size: inherit; color: var(--td-text-color-secondary); }
.ingestion-person { min-width: 0; overflow: hidden; text-overflow: ellipsis; }
.sync-badge { flex-shrink: 0; padding: 0 4px; border-radius: 3px; background: var(--td-bg-color-secondarycontainer); color: var(--td-text-color-secondary); font-size: var(--app-text-xs, 11px); line-height: 16px; }
</style>
