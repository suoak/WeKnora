<template>
  <div class="web-document-text">
    <t-loading v-if="loading" />
    <p v-else-if="failed" role="alert">无法读取文档，权限或内容可能已发生变化。</p>
    <template v-else-if="document">
      <h3>{{ document.title }}</h3>
      <p v-if="clockUnavailable" role="status">文档时间信息暂不可用。</p>
      <p>{{ [document.workspace, document.knowledge_base_name, document.folder_path].filter(Boolean).join(' / ') }}</p>
      <p v-if="partial" role="status">原文预览不完整，请缩小查看范围。</p>
      <pre v-for="chunk in chunks" :id="chunk.chunk_id" :key="chunk.chunk_id"
        :class="{ matched: chunk.chunk_id === hitId }" v-text="chunk.snippet" />
    </template>
  </div>
</template>

<script setup lang="ts">
import { ref, watch } from 'vue'
import { useAuthStore } from '@/stores/auth'
import { previewWebDocument, type WebDocument } from '@/api/web-document-search'

const props = defineProps<{ documentId: string; hitId?: string }>()
const auth = useAuthStore()
const loading = ref(false)
const failed = ref(false)
const partial = ref(false)
const clockUnavailable = ref(false)
const document = ref<WebDocument | null>(null)
const chunks = ref<WebDocument[]>([])
let sequence = 0
watch(() => [props.documentId, props.hitId, auth.user?.id, auth.effectiveTenantId, auth.isLoggedIn], async (_, __, cleanup) => {
  const current = ++sequence
  let disposed = false
  cleanup(() => { disposed = true })
  document.value = null
  chunks.value = []
  loading.value = false
  partial.value = false
  clockUnavailable.value = false
  failed.value = false
  if (!auth.isLoggedIn || !props.documentId) return
  loading.value = true
  try {
    const result: any = await previewWebDocument(props.documentId, props.hitId)
    if (disposed || current !== sequence) return
    if (!result?.success || !result.data?.document || !Array.isArray(result.data.chunks)) throw new Error('Unavailable')
    document.value = result.data.document
    chunks.value = result.data.chunks
    const reasons: string[] = Array.isArray(result.data.meta?.reasons) ? result.data.meta.reasons : []
    clockUnavailable.value = reasons.includes('content_time_unavailable')
    partial.value = result.data.meta?.partial === true &&
      (!clockUnavailable.value || reasons.some(reason => reason !== 'content_time_unavailable'))
  } catch {
    if (!disposed && current === sequence) failed.value = true
  } finally {
    if (!disposed && current === sequence) loading.value = false
  }
}, { immediate: true, flush: 'sync' })
</script>

<style scoped>
.web-document-text pre { white-space: pre-wrap; overflow-wrap: anywhere; padding: 12px; font: inherit; }
.web-document-text .matched { background: var(--td-brand-color-light); }
</style>
