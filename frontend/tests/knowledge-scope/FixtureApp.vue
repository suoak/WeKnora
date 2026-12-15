<template>
  <main style="padding: 180px 32px 32px;">
    <div style="display: flex; gap: 12px; align-items: center;">
      <WorkspaceScopeSelector
        :is-shared-agent="sharedAgent"
        :shared-source-tenant-id="sharedAgent ? '2' : null"
        :disabled="false"
      />
      <button type="button" data-testid="toggle-shared" @click="sharedAgent = !sharedAgent">
        Toggle shared
      </button>
      <button type="button" data-testid="inject-stale" @click="injectStaleSelected">
        Inject stale
      </button>
      <button type="button" data-testid="trigger-catalog-error" @click="setCatalogError">
        Catalog error
      </button>
    </div>
    <pre data-testid="scope-state">{{ JSON.stringify(settingsStore.knowledgeScope) }}</pre>
  </main>
</template>

<script setup lang="ts">
import { ref } from 'vue'
import WorkspaceScopeSelector from '../../src/components/WorkspaceScopeSelector.vue'
import { useAuthStore } from '../../src/stores/auth'
import { useSettingsStore } from '../../src/stores/settings'
import { useKnowledgeScopeCatalogStore } from '../../src/stores/knowledgeScopeCatalog'

const authStore = useAuthStore()
const settingsStore = useSettingsStore()
const catalogStore = useKnowledgeScopeCatalogStore()

authStore.$patch({
  user: {
    id: 'user-1',
    username: 'alice',
    email: 'alice@example.com',
    tenant_id: 1,
  },
  tenant: { id: 1, name: 'Workspace A', status: 'active' },
  memberships: [
    { tenant_id: 1, tenant_name: 'Workspace A', role: 'admin' },
    { tenant_id: 2, tenant_name: 'Workspace B', role: 'viewer' },
  ],
  hasInitialized: true,
})

const sharedAgent = ref(false)

function injectStaleSelected() {
  settingsStore.setKnowledgeScope({ mode: 'selected', tenant_ids: [1, 999] })
}

function setCatalogError() {
  ;(window as any).__fixtureCatalogMode = 'error'
  void catalogStore.ensureLoaded(true)
}
</script>
