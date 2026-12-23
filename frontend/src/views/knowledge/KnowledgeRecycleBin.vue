<template>
  <main class="knowledge-recycle-bin">
    <header class="recycle-heading">
      <div>
        <h1>{{ t(activeScope === 'enterprise' ? 'assets.enterpriseAssets' : 'assets.recycle') }}</h1>
        <p>{{ t('assets.help') }}</p>
      </div>
      <t-button variant="outline" :loading="isPersonalScope ? personalLoading : loading" @click="refreshCurrent">{{ t('assets.refresh') }}</t-button>
    </header>

    <t-card :bordered="false" class="recycle-card">
      <nav class="recycle-scope-nav" :aria-label="t('assets.recycle')">
        <t-tabs v-model="activeScope" class="recycle-scope-tabs" :class="{ 'is-disabled': tabDisabled }" size="medium" :disabled="tabDisabled">
          <t-tab-panel value="mine" :label="t('assets.mine')" :disabled="tabDisabled" />
          <t-tab-panel v-if="spaceAdmin" value="space" :label="t('assets.space')" :disabled="tabDisabled" />
          <t-tab-panel v-if="auth.isSystemAdmin" value="enterprise" :label="t('assets.enterprise')" :disabled="tabDisabled" />
          <t-tab-panel v-if="personalTabVisible" value="personal-kb" :label="t('assets.personalKbTab')" :disabled="tabDisabled" />
        </t-tabs>
      </nav>

      <template v-if="!isPersonalScope">
        <div class="recycle-toolbar">
          <t-input v-model="search" class="recycle-search" clearable :placeholder="t('assets.search')"
            @enter="searchNow" @clear="searchNow">
            <template #prefix-icon><t-icon name="search" /></template>
          </t-input>
          <t-button class="recycle-restore-btn" :disabled="!selectedEntries.length || restoring" @click="confirmRestore(selectedEntries)">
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
        <p class="scope-note">{{ t('assets.documentTabHelp') }}</p>
      </template>

      <div v-else class="personal-container-pane personal-container-card">
        <t-alert v-if="personalError" theme="error" :message="personalError" class="recycle-error personal-container-error" />
        <t-loading :loading="personalLoading" show-overlay>
          <div class="recycle-table-container">
            <table class="recycle-table personal-container-table">
              <thead>
                <tr>
                  <th>{{ t('assets.personalKbName') }}</th><th>{{ t('assets.personalKbDocumentCount') }}</th>
                  <th>{{ t('assets.deletedAt') }}</th>
                  <th>{{ t('assets.reason') }}</th><th>{{ t('assets.state') }}</th><th>{{ t('assets.actions') }}</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="entry in personalItems" :key="entry.id">
                  <td class="document-name">{{ entry.name }}</td>
                  <td class="document-count">{{ entry.document_count }}</td>
                  <td>{{ formatDate(entry.trashed_at) }}</td>
                  <td>{{ entry.reason || t('assets.noReason') }}</td>
                  <td><t-tag :theme="entry.status === 'restoring' ? 'warning' : 'default'" variant="light">
                    {{ t(entry.status === 'restoring' ? 'assets.personalContainerRestoring' : 'assets.personalContainerStatusTrashed') }}
                  </t-tag></td>
                  <td><t-button variant="text" theme="primary" :disabled="!entry.can_restore || personalRestoring"
                    :title="entry.can_restore ? '' : t('assets.restoreRestricted')"
                    @click="confirmPersonalRestore(entry)">{{ t('assets.personalContainerRestore') }}</t-button></td>
                </tr>
                <tr v-if="!personalItems.length && !personalLoading"><td colspan="6" class="empty">{{ t('assets.personalRecycleEmpty') }}</td></tr>
              </tbody>
            </table>
          </div>
        </t-loading>
        <t-pagination v-model="personalPage" v-model:page-size="personalPageSize" :total="personalTotal"
          :page-size-options="[20, 50, 100]" :disabled="personalRestoring" @change="loadPersonalRecovery" />
        <p class="muted personal-container-note">{{ t('assets.personalKbScopeHelp') }}</p>
      </div>
    </t-card>

    <t-dialog v-model:visible="restoreDialog" :header="t('assets.restore')"
      :confirm-btn="{ content: t('assets.restore'), loading: restoring }" :close-on-overlay-click="!restoring"
      :close-btn="!restoring" :cancel-btn="restoring ? null : undefined" @confirm="restore">
      <p>{{ t('assets.restoreConfirm', { count: pending.length }) }}</p>
      <p class="muted">{{ t('assets.restoreHelp') }}</p>
    </t-dialog>

    <t-dialog v-model:visible="personalRestoreDialog" :header="t('assets.personalContainerRestore')"
      :confirm-btn="{ content: t('assets.personalContainerRestore'), loading: personalRestoring }"
      :close-on-overlay-click="!personalRestoring" :close-btn="!personalRestoring"
      :cancel-btn="personalRestoring ? null : undefined" @confirm="restorePersonal" @closed="clearPersonalPending">
      <p>{{ t('assets.personalContainerRestoreConfirm', { name: personalPending?.name || '', count: personalPending?.document_count || 0 }) }}</p>
      <p class="muted">{{ t('assets.personalContainerRestoreHelp') }}</p>
    </t-dialog>
  </main>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { useRoute, useRouter } from 'vue-router'
import { MessagePlugin } from 'tdesign-vue-next'
import { listRecycledKnowledge, restoreRecycledKnowledge, listPersonalKBRecovery, restorePersonalKB, type RecycleEntry, type PersonalKBRecoveryEntry } from '@/api/knowledge-assets'
import { useAuthStore } from '@/stores/auth'
import { invalidatePortalAssets } from '@/stores/portalEvents'
import { makeSteerClientId as newOperationID } from '@/utils/steerId'
import { isPersonalKBRecoveryNotApplicable, knowledgeAssetErrorMessage } from '@/utils/knowledgeAssetErrors'

type DocScope = 'mine' | 'space' | 'enterprise'
type RecycleTab = DocScope | 'personal-kb'

const { t } = useI18n()
const route = useRoute()
const router = useRouter()
const auth = useAuthStore()
const spaceAdmin = computed(() => ['admin', 'owner'].includes(auth.currentTenantRole))
const personalRequested = computed(() => route.query.scope === 'personal-kb')
const personalTabVisible = ref(false)
const personalProbePending = ref(true)
const personalLoaded = ref(false)
const activeScope = computed<RecycleTab>({
  get: () => {
    const requested = route.query.scope
    if (requested === 'personal-kb' && (personalTabVisible.value || personalProbePending.value)) return 'personal-kb'
    if (requested === 'enterprise' && auth.isSystemAdmin) return 'enterprise'
    if (requested === 'space' && spaceAdmin.value) return 'space'
    return 'mine'
  },
  set: (value: string | number) => {
    if (tabDisabled.value) return
    void router.replace({ query: { ...route.query, scope: String(value) } })
  },
})
const isPersonalScope = computed(() => activeScope.value === 'personal-kb')
const docScope = computed<DocScope>(() => (activeScope.value === 'personal-kb' ? 'mine' : activeScope.value))
const tabDisabled = computed(() => restoring.value || personalRestoring.value)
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
const personalItems = ref<PersonalKBRecoveryEntry[]>([])
const personalPage = ref(1)
const personalPageSize = ref(20)
const personalTotal = ref(0)
const personalLoading = ref(false)
const personalRestoring = ref(false)
const personalError = ref('')
const personalRestoreDialog = ref(false)
const personalPending = ref<PersonalKBRecoveryEntry | null>(null)
let personalOperationID = ''
let generation = 0
let personalGeneration = 0
let personalRestoreGeneration = 0

function resetPersonalList() {
  personalPage.value = 1
  personalItems.value = []
  personalTotal.value = 0
}

async function loadPersonalRecovery() {
  const current = ++personalGeneration
  personalLoading.value = true
  personalError.value = ''
  try {
    const response = await listPersonalKBRecovery({ page: personalPage.value, page_size: personalPageSize.value })
    if (current !== personalGeneration) return
    const total = response.data?.total || 0
    const lastPage = Math.max(1, Math.ceil(total / Math.max(1, personalPageSize.value)))
    if (personalPage.value > lastPage) {
      // Restoring the only row on the last page leaves the requested page out
      // of range; clamp to the last valid page and reload with a fresh epoch.
      personalPage.value = lastPage
      await loadPersonalRecovery()
      return
    }
    personalTabVisible.value = true
    personalLoaded.value = true
    personalItems.value = response.data?.items || []
    personalTotal.value = total
  } catch (e: any) {
    if (current !== personalGeneration) return
    personalItems.value = []
    personalTotal.value = 0
    if (isPersonalKBRecoveryNotApplicable(e)) {
      // Not a failure: this workspace cannot use whole-library personal KB
      // recovery. Hide the tab silently and fall back to "Deleted by me".
      personalTabVisible.value = false
      personalLoaded.value = false
      personalPage.value = 1
      personalError.value = ''
    } else {
      // A genuine failure (500, timeout, network, role/scope denial) must stay
      // visible; keep the tab so the user can see the error while on it.
      personalTabVisible.value = true
      personalError.value = knowledgeAssetErrorMessage(e, t('assets.failed'), t)
    }
  } finally {
    if (current === personalGeneration) {
      personalLoading.value = false
      personalProbePending.value = false
    }
  }
}
function confirmPersonalRestore(entry: PersonalKBRecoveryEntry) {
  personalPending.value = entry
  personalOperationID = newOperationID()
  personalRestoreDialog.value = true
}
function clearPersonalPending() {
  // Keep the confirmation target visible until the close transition finishes;
  // guard against a quick reopen before the previous @closed fires.
  if (!personalRestoreDialog.value) personalPending.value = null
}
async function restorePersonal() {
  if (personalRestoring.value || !personalPending.value || !personalRestoreDialog.value) return
  const current = personalRestoreGeneration
  const target = personalPending.value
  personalRestoring.value = true
  try {
    const response = await restorePersonalKB(target.id, personalOperationID)
    if (current !== personalRestoreGeneration) return
    if (!response.success) throw new Error(response.message || t('assets.failed'))
    personalRestoreDialog.value = false
    MessagePlugin.success(t('assets.personalContainerRestored'))
    await loadPersonalRecovery()
  } catch (e: any) {
    if (current !== personalRestoreGeneration) return
    MessagePlugin.error(knowledgeAssetErrorMessage(e, t('assets.failed'), t))
  } finally {
    if (current === personalRestoreGeneration) personalRestoring.value = false
  }
}

async function load() {
  const current = ++generation
  loading.value = true
  error.value = ''
  selected.value = new Set()
  try {
    const response = await listRecycledKnowledge({ scope: docScope.value, search: search.value,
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

function refreshCurrent() {
  if (isPersonalScope.value) {
    void loadPersonalRecovery()
    return
  }
  void load()
  // Re-probe applicability only when the personal tab is hidden or previously
  // failed; never on ordinary tab switches.
  if (!personalTabVisible.value || personalError.value) void loadPersonalRecovery()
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

function resetForContext() {
  generation++
  personalGeneration++
  personalRestoreGeneration++
  page.value = 1
  items.value = []
  total.value = 0
  selected.value = new Set()
  pending.value = []
  restoreDialog.value = false
  loading.value = false
  error.value = ''
  restoring.value = false
  personalLoading.value = false
  personalRestoring.value = false
  personalTabVisible.value = false
  personalProbePending.value = personalRequested.value
  personalLoaded.value = false
  resetPersonalList()
  personalPending.value = null
  personalRestoreDialog.value = false
  personalError.value = ''
  if (!personalRequested.value) void load()
  void loadPersonalRecovery()
}

watch([() => auth.effectiveTenantId, () => auth.currentUserId, () => auth.currentTenantRole, () => auth.isSystemAdmin], resetForContext, { immediate: true })

watch(activeScope, (next, previous) => {
  if (next === previous) return
  if (next === 'personal-kb') {
    if (!personalLoaded.value && !personalError.value) void loadPersonalRecovery()
    return
  }
  if (restoring.value) return
  if (route.query.scope === 'personal-kb') {
    // Deep-linked personal tab is not applicable here: fall back silently.
    const query = { ...route.query }
    delete query.scope
    void router.replace({ query: { ...query, scope: 'mine' } })
  }
  page.value = 1
  selected.value = new Set()
  items.value = []
  total.value = 0
  error.value = ''
  void load()
})

onBeforeUnmount(() => { generation++; personalGeneration++; personalRestoreGeneration++ })
</script>

<style scoped>
.knowledge-recycle-bin { width: 100%; max-width: 1500px; margin: 0 auto; padding: var(--app-space-8, 32px); box-sizing: border-box; flex: 1; min-height: 0; overflow-y: auto; }
.recycle-heading { display: flex; justify-content: space-between; align-items: flex-end; gap: var(--app-space-5, 20px); margin-bottom: var(--app-space-5, 20px); }
h1 { margin: 0 0 var(--app-space-2, 8px); font-size: var(--app-text-2xl, 24px); color: var(--td-text-color-primary); }
.recycle-heading p { margin: 0; font-size: var(--app-text-base, 14px); }
p, .muted { color: var(--td-text-color-secondary); line-height: 1.6; }
.recycle-card { background: transparent; }
.recycle-card :deep(.t-card__body) { padding: 0; }
.recycle-scope-nav { margin-bottom: var(--app-space-5, 20px); }
.recycle-scope-tabs :deep(.t-tabs__header) { margin: 0; background: transparent; }
.recycle-scope-tabs :deep(.t-tabs__nav-container) { padding: 0; }
.recycle-scope-tabs :deep(.t-tabs__nav-scroll) { overflow-x: auto; scrollbar-width: none; }
.recycle-scope-tabs :deep(.t-tabs__nav-scroll::-webkit-scrollbar) { display: none; }
.recycle-scope-tabs :deep(.t-tabs__operations),
.recycle-scope-tabs :deep(.t-tabs__content) { display: none; }
.recycle-scope-tabs :deep(.t-tabs__nav-item) { height: 40px; line-height: 40px; font-size: var(--app-text-base, 14px); font-weight: 400; color: var(--td-text-color-secondary); transition: color var(--app-motion-fast) ease; }
/* Spacing must stay in padding (not margin) so TDesign computes underline offsets accurately. */
.recycle-scope-tabs :deep(.t-tabs__nav-item-wrapper) { height: 40px; padding: 0 14px; margin: 0; border-radius: 0; background-color: transparent; }
.recycle-scope-tabs :deep(.t-tabs__nav-item:not(.t-is-disabled):not(.t-is-active):hover) { color: var(--td-text-color-primary); }
.recycle-scope-tabs :deep(.t-tabs__nav-item:not(.t-is-disabled):not(.t-is-active):hover .t-tabs__nav-item-wrapper) { background-color: transparent; }
.recycle-scope-tabs :deep(.t-tabs__nav-item.t-is-active) { color: var(--td-text-color-primary); font-weight: 500; text-shadow: none; }
.recycle-scope-tabs :deep(.t-tabs__nav-item.t-is-disabled) { color: var(--td-text-color-disabled); cursor: not-allowed; }
.recycle-scope-tabs :deep(.t-tabs__bar) { height: 2px; border-radius: 1px; background-color: var(--td-brand-color); }
.recycle-scope-tabs.is-disabled :deep(.t-tabs__bar) { opacity: 0.45; }
.recycle-toolbar { display: flex; flex-wrap: wrap; align-items: center; justify-content: space-between; gap: var(--app-space-3, 12px) var(--app-space-4, 16px); margin-bottom: var(--app-space-4, 16px); }
.recycle-search { flex: 0 1 340px; width: 340px; max-width: 100%; min-width: 220px; }
.recycle-restore-btn { flex-shrink: 0; }
.recycle-table-container { width: 100%; overflow-x: auto; min-height: 180px; }
.recycle-table { width: 100%; border-collapse: collapse; color: var(--td-text-color-primary); }
th, td { padding: 14px 12px; text-align: left; border-bottom: 1px solid var(--td-component-stroke); }
th { font-weight: 500; background: var(--td-bg-color-container-hover); }
.select-column { width: 36px; }
.document-name { max-width: 400px; overflow-wrap: anywhere; }
.document-count { white-space: nowrap; }
.empty { text-align: center; padding: 60px 20px; color: var(--td-text-color-placeholder); }
.recycle-error { margin-bottom: var(--app-space-4, 16px); }
.recycle-card :deep(.t-pagination) { margin-top: var(--app-space-4, 16px); }
.retention-note { font-size: var(--app-text-xs); margin-top: var(--app-space-5, 20px); }
.scope-note { font-size: var(--app-text-xs); margin-top: var(--app-space-2, 8px); }
.personal-container-note { margin-top: var(--app-space-4, 16px); }
@media (max-width: 700px) {
  .knowledge-recycle-bin { padding: 56px var(--app-space-4, 16px) var(--app-space-4, 16px); }
  .recycle-heading { align-items: flex-start; flex-wrap: wrap; }
  .recycle-toolbar { align-items: stretch; }
  .recycle-search { flex: 1 1 100%; width: 100%; min-width: 0; }
  .recycle-restore-btn { align-self: flex-start; }
}
</style>
