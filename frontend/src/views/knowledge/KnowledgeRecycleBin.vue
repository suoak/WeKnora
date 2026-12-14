<template>
  <main class="knowledge-recycle-bin">
    <header class="recycle-heading">
      <div>
        <h1>{{ t(scope === 'enterprise' ? 'assets.enterpriseAssets' : 'assets.recycle') }}</h1>
        <p>{{ t('assets.help') }}</p>
      </div>
      <t-button variant="outline" :loading="loading" @click="load">{{ t('assets.refresh') }}</t-button>
    </header>

    <t-card :bordered="false">
      <div class="recycle-toolbar">
        <t-radio-group v-model="scope" variant="default-filled" :disabled="restoring">
          <t-radio-button value="mine">{{ t('assets.mine') }}</t-radio-button>
          <t-radio-button v-if="spaceAdmin" value="space">{{ t('assets.space') }}</t-radio-button>
          <t-radio-button v-if="auth.isSystemAdmin" value="enterprise">{{ t('assets.enterprise') }}</t-radio-button>
        </t-radio-group>
        <t-input v-model="search" class="recycle-search" clearable :placeholder="t('assets.search')"
          @enter="searchNow" @clear="searchNow" />
        <t-button :disabled="!selectedEntries.length || restoring" @click="confirmRestore(selectedEntries)">
          {{ t('assets.restoreSelected', { count: selectedEntries.length }) }}
        </t-button>
      </div>

      <t-alert v-if="error" theme="error" :message="error" class="recycle-error" />
      <t-loading :loading="loading" show-overlay>
        <div class="recycle-table-container">
          <table class="recycle-table">
            <thead>
              <tr>
                <th class="select-column"><input type="checkbox" :checked="allSelected"
                  :disabled="!restorable.length || restoring" :aria-label="t('assets.restoreSelected', { count: restorable.length })"
                  @change="selectAll(($event.target as HTMLInputElement).checked)" /></th>
                <th>{{ t('assets.name') }}</th><th>{{ t('assets.deletedAt') }}</th>
                <th>{{ t('assets.reason') }}</th><th>{{ t('assets.state') }}</th><th>{{ t('assets.actions') }}</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="entry in items" :key="entry.id">
                <td><input type="checkbox" :checked="selected.has(entry.id)" :disabled="!entry.can_restore || restoring"
                  :aria-label="entry.title || t('assets.redacted')"
                  @change="select(entry.id, ($event.target as HTMLInputElement).checked)" /></td>
                <td class="document-name">
                  <span v-if="entry.metadata_redacted" class="muted">{{ t('assets.redacted') }}</span>
                  <span v-else>{{ entry.title || entry.knowledge_id }}</span>
                </td>
                <td>{{ formatDate(entry.trashed_at) }}</td>
                <td>{{ entry.metadata_redacted ? '—' : entry.reason || t('assets.noReason') }}</td>
                <td><t-tag :theme="entry.state === 'restoring' ? 'warning' : 'default'" variant="light">
                  {{ t(entry.state === 'restoring' ? 'assets.restoring' : 'assets.trashed') }}
                </t-tag></td>
                <td><t-button variant="text" theme="primary" :disabled="!entry.can_restore || restoring"
                  :title="entry.can_restore ? '' : t('assets.restoreRestricted')"
                  @click="confirmRestore([entry])">{{ t('assets.restore') }}</t-button></td>
              </tr>
              <tr v-if="!items.length && !loading"><td colspan="6" class="empty">{{ t('assets.empty') }}</td></tr>
            </tbody>
          </table>
        </div>
      </t-loading>
      <t-pagination v-model="page" v-model:page-size="pageSize" :total="total"
        :page-size-options="[20, 50, 100]" :disabled="restoring" @change="load" />
      <p class="retention-note">{{ t('assets.retention') }}</p>
    </t-card>

    <t-dialog v-model:visible="restoreDialog" :header="t('assets.restore')"
      :confirm-btn="{ content: t('assets.restore'), loading: restoring }" :close-on-overlay-click="!restoring"
      :close-btn="!restoring" :cancel-btn="restoring ? null : undefined" @confirm="restore">
      <p>{{ t('assets.restoreConfirm', { count: pending.length }) }}</p>
      <p class="muted">{{ t('assets.restoreHelp') }}</p>
    </t-dialog>
  </main>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { useRoute, useRouter } from 'vue-router'
import { MessagePlugin } from 'tdesign-vue-next'
import { listRecycledKnowledge, restoreRecycledKnowledge, type RecycleEntry } from '@/api/knowledge-assets'
import { useAuthStore } from '@/stores/auth'
import { invalidatePortalAssets } from '@/stores/portalEvents'
import { makeSteerClientId as newOperationID } from '@/utils/steerId'

const { t } = useI18n()
const route = useRoute()
const router = useRouter()
const auth = useAuthStore()
const spaceAdmin = computed(() => ['admin', 'owner'].includes(auth.currentTenantRole))
const scope = computed({
  get: () => route.query.scope === 'enterprise' && auth.isSystemAdmin ? 'enterprise'
    : route.query.scope === 'space' && spaceAdmin.value ? 'space' : 'mine',
  set: (value: string) => { void router.replace({ query: { ...route.query, scope: value } }) },
})
const search = ref('')
const page = ref(1)
const pageSize = ref(20)
const total = ref(0)
const items = ref<RecycleEntry[]>([])
const selected = ref(new Set<string>())
const loading = ref(false)
const restoring = ref(false)
const error = ref('')
const restoreDialog = ref(false)
const pending = ref<RecycleEntry[]>([])
const operationID = ref('')
const restorable = computed(() => items.value.filter(entry => entry.can_restore))
const selectedEntries = computed(() => items.value.filter(entry => entry.can_restore && selected.value.has(entry.id)))
const allSelected = computed(() => restorable.value.length > 0 && restorable.value.every(entry => selected.value.has(entry.id)))
let generation = 0

async function load() {
  const current = ++generation
  loading.value = true
  error.value = ''
  selected.value = new Set()
  try {
    const response = await listRecycledKnowledge({ scope: scope.value, search: search.value,
      page: page.value, page_size: pageSize.value })
    if (current !== generation) return
    items.value = response.data?.items || []
    total.value = response.data?.total || 0
  } catch (e: any) {
    if (current !== generation) return
    items.value = []
    total.value = 0
    error.value = e?.message || t('assets.failed')
  } finally {
    if (current === generation) loading.value = false
  }
}

function searchNow() { page.value = 1; void load() }
function formatDate(value: string) { return new Date(value).toLocaleString() }
function select(id: string, checked: boolean) {
  const next = new Set(selected.value)
  if (checked) next.add(id)
  else next.delete(id)
  selected.value = next
}
function selectAll(checked: boolean) { selected.value = new Set(checked ? restorable.value.map(entry => entry.id) : []) }
function confirmRestore(entries: RecycleEntry[]) {
  pending.value = entries.filter(entry => entry.can_restore)
  if (!pending.value.length) return
  operationID.value = newOperationID()
  restoreDialog.value = true
}
async function restore() {
  if (restoring.value || !pending.value.length) return
  restoring.value = true
  try {
    const response = await restoreRecycledKnowledge(pending.value, operationID.value)
    if (!response.success) throw new Error(response.message || t('assets.failed'))
    invalidatePortalAssets()
    restoreDialog.value = false
    MessagePlugin.success(t('assets.restored'))
    await load()
  } catch (e: any) {
    MessagePlugin.error(e?.message || t('assets.failed'))
  } finally {
    restoring.value = false
  }
}
watch([scope, () => auth.effectiveTenantId, () => auth.currentTenantRole, () => auth.isSystemAdmin], () => {
  page.value = 1
  items.value = []
  total.value = 0
  pending.value = []
  restoreDialog.value = false
  void load()
}, { immediate: true })
onBeforeUnmount(() => { generation++ })
</script>

<style scoped>
.knowledge-recycle-bin { padding: 28px 32px; max-width: 1500px; margin: 0 auto; }
.recycle-heading { display: flex; justify-content: space-between; align-items: center; gap: 20px; margin-bottom: 24px; }
h1 { margin: 0 0 10px; font-size: var(--app-text-2xl, 24px); color: var(--td-text-color-primary); }
p, .muted { color: var(--td-text-color-secondary); line-height: 1.6; }
.recycle-toolbar { display: flex; flex-wrap: wrap; align-items: center; gap: 16px; margin-bottom: 20px; }
.recycle-search { max-width: 340px; flex: 1; min-width: 220px; }
.recycle-table-container { width: 100%; overflow-x: auto; min-height: 180px; }
.recycle-table { width: 100%; border-collapse: collapse; color: var(--td-text-color-primary); }
th, td { padding: 14px 12px; text-align: left; border-bottom: 1px solid var(--td-component-stroke); }
th { font-weight: 500; background: var(--td-bg-color-container-hover); }
.select-column { width: 36px; }
.document-name { max-width: 400px; overflow-wrap: anywhere; }
.empty { text-align: center; padding: 60px 20px; color: var(--td-text-color-placeholder); }
.recycle-error { margin-bottom: 16px; }
.retention-note { font-size: var(--app-text-xs); margin-top: 20px; }
@media (max-width: 700px) { .knowledge-recycle-bin { padding: 16px; } .recycle-heading { align-items: flex-start; } }
</style>
