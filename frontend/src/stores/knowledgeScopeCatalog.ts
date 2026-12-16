import { defineStore } from 'pinia';
import { ref, computed } from 'vue';
import { getKnowledgeScopeCatalog } from '@/api/chat/knowledgeScopeCatalog';
import { useAuthStore } from '@/stores/auth';
import type { KnowledgeScopeCatalogWorkspace } from '@/types/knowledgeScope';

export type ScopeCatalogStatus = 'idle' | 'loading' | 'ready' | 'error';

/**
 * In-memory (non-localStorage) cache for GET /api/v1/sessions/knowledge-scope/catalog.
 * Fails closed visibly on errors and discards stale responses across user/tenant changes.
 */
export const useKnowledgeScopeCatalogStore = defineStore('knowledgeScopeCatalog', () => {
  const workspaces = ref<KnowledgeScopeCatalogWorkspace[]>([]);
  const status = ref<ScopeCatalogStatus>('idle');
  const errorMessage = ref('');
  const verified = ref(false);
  const scopedRetrievalEnabled = ref(false);

  let generation = 0;
  let inFlight: Promise<boolean> | null = null;
  let loadedScopeKey = '';

  const currentScopeKey = computed(() => {
    const authStore = useAuthStore();
    return `${authStore.currentUserId || ''}:${authStore.effectiveTenantId ?? ''}`;
  });

  function invalidate() {
    generation++;
    inFlight = null;
    loadedScopeKey = '';
    workspaces.value = [];
    status.value = 'idle';
    errorMessage.value = '';
    verified.value = false;
    scopedRetrievalEnabled.value = false;
  }

  async function ensureLoaded(force = false): Promise<boolean> {
    const scopeKey = currentScopeKey.value;
    if (!force && status.value === 'ready' && loadedScopeKey === scopeKey) {
      return true;
    }
    if (!force && inFlight && loadedScopeKey === scopeKey) {
      return inFlight;
    }

    const requestGen = ++generation;
    loadedScopeKey = scopeKey;
    status.value = 'loading';
    errorMessage.value = '';

    let run: Promise<boolean> | null = null;
    run = (async () => {
      try {
        const res = await getKnowledgeScopeCatalog();
        if (requestGen !== generation || currentScopeKey.value !== scopeKey) {
          return false;
        }
        workspaces.value = res.workspaces;
        scopedRetrievalEnabled.value = res.scoped_retrieval_enabled;
        status.value = 'ready';
        verified.value = true;
        errorMessage.value = '';
        return true;
      } catch (err) {
        if (requestGen !== generation || currentScopeKey.value !== scopeKey) {
          return false;
        }
        // Fail closed: clear stale catalog entries so unverified/failed state never leaks KBs.
        workspaces.value = [];
        status.value = 'error';
        verified.value = false;
        scopedRetrievalEnabled.value = false;
        errorMessage.value =
          err instanceof Error && err.message
            ? err.message
            : 'Knowledge scope catalog unavailable';
        return false;
      } finally {
        if (inFlight === run) {
          inFlight = null;
        }
      }
    })();

    inFlight = run;
    return run;
  }

  return {
    workspaces,
    status,
    errorMessage,
    verified,
    scopedRetrievalEnabled,
    invalidate,
    ensureLoaded,
  };
});
