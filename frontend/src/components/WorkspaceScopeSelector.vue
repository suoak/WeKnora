<template>
  <span
    v-if="catalogStore.status === 'ready' && !catalogStore.scopedRetrievalEnabled"
    class="scope-selector-trigger is-locked"
    :title="$t('knowledgeScope.errors.sendBlockedCatalog')"
  >
    {{ settingsStore.knowledgeScopeExplicit ? $t('knowledgeScope.errors.sendBlockedCatalog') : $t('knowledgeScope.modes.currentWorkspace') }}
  </span>
  <t-popup v-else
    v-model:visible="open"
    trigger="click"
    placement="top-left"
    :disabled="disabled && !hasScopeError"
    :overlay-inner-style="{ padding: '0', borderRadius: 'var(--app-radius-lg)' }"
    @visible-change="onVisibleChange"
  >
    <button
      v-if="isSharedAgent"
      type="button"
      class="scope-selector-trigger is-locked"
      :class="{
        'is-error': hasScopeError,
        'is-disabled': disabled,
      }"
      :disabled="disabled && !hasScopeError"
      :aria-label="sharedTriggerAriaLabel"
      :title="triggerTitle"
      aria-haspopup="dialog"
      :aria-expanded="open"
      @keydown.esc="open = false"
    >
      <t-icon name="layers" size="13px" class="scope-selector-trigger__icon" />
      <span class="scope-selector-trigger__label">{{ sharedTriggerLabel }}</span>
      <span v-if="hasKbFilter" class="scope-selector-trigger__badge">{{ kbFilterCount }}</span>
      <span v-if="hasScopeError" class="scope-selector-trigger__dot" aria-hidden="true" />
    </button>

    <button
      v-else
      type="button"
      class="scope-selector-trigger"
      :class="{
        'is-error': hasScopeError,
        'is-restricted': scope.mode !== 'all_accessible_workspaces' || hasKbFilter,
        'is-disabled': disabled,
      }"
      :disabled="disabled"
      :aria-label="triggerAriaLabel"
      :title="triggerTitle"
      aria-haspopup="dialog"
      :aria-expanded="open"
      @keydown.esc="open = false"
    >
      <t-icon name="layers" size="13px" class="scope-selector-trigger__icon" />
      <span class="scope-selector-trigger__label">{{ triggerLabel }}</span>
      <span v-if="hasKbFilter" class="scope-selector-trigger__badge">{{ kbFilterCount }}</span>
      <span v-if="catalogStore.status === 'error'" class="scope-selector-trigger__dot" aria-hidden="true" />
      <svg width="12" height="12" viewBox="0 0 12 12" fill="currentColor" class="scope-dropdown-arrow" :class="{ rotate: open }">
        <path d="M2.5 4.5L6 8L9.5 4.5H2.5Z" />
      </svg>
    </button>

    <template #content>
      <div class="scope-popover" role="dialog" :aria-label="isSharedAgent ? $t('knowledgeScope.sharedAgentLocked') : $t('knowledgeScope.title')" @click.stop @keydown.esc="open = false">
        <div class="scope-popover__header">
          <span class="scope-popover__title">{{ isSharedAgent ? $t('knowledgeScope.sharedAgentLocked') : $t('knowledgeScope.title') }}</span>
          <span class="scope-popover__preview-tag">{{ $t('knowledgeScope.previewTag') }}</span>
        </div>

        <template v-if="isSharedAgent">
          <div class="scope-popover__section">
            <div class="scope-popover__section-title">{{ $t('knowledgeScope.workspaceSection') }}</div>
            <div class="scope-popover__hint">{{ $t('knowledgeScope.sharedAgentLockedHint') }}</div>
            <div v-if="!sharedScopeResolution.valid" class="scope-popover__alert scope-popover__alert--error" role="alert">
              {{ $t(knowledgeScopeValidationMessageKey(sharedScopeResolution.errorCode)) }}
            </div>
            <div v-else-if="lockedSharedWorkspaceName" class="scope-check-item checked">
              <t-icon name="lock-on" size="13px" class="scope-check-item__icon" />
              <span class="scope-check-item__name" :title="lockedSharedWorkspaceName">{{ lockedSharedWorkspaceName }}</span>
              <span class="scope-check-item__current">{{ $t('knowledgeScope.sourceSpace') }}</span>
            </div>
          </div>
        </template>

        <template v-else>
          <div class="scope-popover__section">
            <div class="scope-popover__section-title">{{ $t('knowledgeScope.workspaceSection') }}</div>
            <div class="scope-mode-list" role="radiogroup" :aria-label="$t('knowledgeScope.workspaceSection')">
              <button
                v-for="option in modeOptions"
                :key="option.mode"
                type="button"
                role="radio"
                class="scope-mode-option"
                :class="{ selected: scope.mode === option.mode }"
                :aria-checked="scope.mode === option.mode"
                @click="selectMode(option.mode)"
              >
                <div class="scope-mode-option__text">
                  <span class="scope-mode-option__label">{{ option.label }}</span>
                  <span class="scope-mode-option__desc">{{ option.desc }}</span>
                </div>
                <t-icon v-if="scope.mode === option.mode" name="check" size="14px" class="scope-mode-option__check" />
              </button>
            </div>
          </div>

          <div v-if="scope.mode === 'selected'" class="scope-popover__section">
            <div class="scope-popover__section-header">
              <span class="scope-popover__section-title">{{ $t('knowledgeScope.selectWorkspaces') }}</span>
              <span v-if="activeMemberships.length > 1" class="scope-popover__count">
                {{ selectedTenantIds.length }}/{{ activeMemberships.length }}
              </span>
            </div>
            <div v-if="activeMemberships.length === 0" class="scope-popover__alert scope-popover__alert--error" role="alert">
              {{ $t('knowledgeScope.errors.noActiveMemberships') }}
            </div>
            <div v-else class="scope-check-list">
              <label
                v-for="m in activeMemberships"
                :key="m.tenant_id"
                class="scope-check-item"
                :class="{ checked: selectedTenantSet.has(m.tenant_id) }"
              >
                <input
                  type="checkbox"
                  class="scope-check-item__input"
                  :checked="selectedTenantSet.has(m.tenant_id)"
                  @change="toggleTenant(m.tenant_id)"
                />
                <span class="scope-check-item__name" :title="m.tenant_name">{{ m.tenant_name }}</span>
                <span v-if="m.tenant_id === currentTenantId" class="scope-check-item__current">
                  {{ $t('knowledgeScope.currentBadge') }}
                </span>
              </label>
            </div>
            <div v-if="isSelectedEmpty" class="scope-popover__alert scope-popover__alert--error" role="alert">
              {{ $t('knowledgeScope.errors.selectedEmpty') }}
            </div>
            <div v-else-if="staleSelectedTenantIds.length > 0" class="scope-popover__alert scope-popover__alert--error" role="alert">
              {{ $t('knowledgeScope.errors.staleSelectedWorkspaces') }}
            </div>
          </div>
          <div v-else-if="scope.mode === 'current_workspace' && !scopeMembershipValidation.valid && scopeMembershipValidation.errorCode === 'current_workspace_not_member'" class="scope-popover__alert scope-popover__alert--error" role="alert">
            {{ $t('knowledgeScope.errors.currentNotMember') }}
          </div>
        </template>

        <div v-if="!isSharedAgent || sharedScopeResolution.valid" class="scope-popover__section scope-popover__section--kb">
          <div class="scope-popover__section-header">
            <span class="scope-popover__section-title">{{ $t('knowledgeScope.optionalKbFilter') }}</span>
            <button
              v-if="hasKbFilter"
              type="button"
              class="scope-popover__clear"
              @click="clearKbFilter"
            >
              {{ $t('common.clear') }}
            </button>
          </div>

          <div v-if="isKbDisabledByAgent" class="scope-popover__hint">
            {{ $t('input.kbDisabledByAgent') }}
          </div>

          <div v-else-if="catalogStore.status === 'loading'" class="scope-popover__loading">
            <t-loading size="small" />
            <span>{{ $t('knowledgeScope.loadingCatalog') }}</span>
          </div>

          <div v-else-if="catalogStore.status === 'error'" class="scope-popover__alert scope-popover__alert--error" role="alert">
            <div class="scope-popover__alert-row">
              <span>{{ $t('knowledgeScope.errors.catalogUnavailable') }}</span>
              <button type="button" class="scope-popover__retry" @click="retryCatalog">
                {{ $t('common.retry') }}
              </button>
            </div>
          </div>

          <div v-else-if="visibleCatalogWorkspaces.length === 0" class="scope-popover__hint">
            {{ $t('knowledgeScope.noCatalogKbs') }}
          </div>

          <div v-else class="scope-kb-groups">
            <div v-for="ws in visibleCatalogWorkspaces" :key="ws.tenant_id" class="scope-kb-group">
              <div class="scope-kb-group__title">{{ ws.tenant_name }}</div>
              <div v-if="ws.knowledge_bases.length === 0" class="scope-kb-group__empty">
                {{ $t('knowledgeScope.workspaceNoKbs') }}
              </div>
              <label
                v-for="kb in ws.knowledge_bases"
                :key="kb.id"
                class="scope-check-item"
                :class="{ checked: selectedKbSet.has(kb.id) }"
              >
                <input
                  type="checkbox"
                  class="scope-check-item__input"
                  :checked="selectedKbSet.has(kb.id)"
                  @change="toggleKB(kb.id)"
                />
                <t-icon :name="kb.type === 'faq' ? 'chat-bubble-help' : 'folder'" size="13px" class="scope-check-item__icon" />
                <span class="scope-check-item__name" :title="kb.name">{{ kb.name }}</span>
              </label>
            </div>
          </div>
        </div>
      </div>
    </template>
  </t-popup>
</template>

<script setup lang="ts">
import { computed, ref } from 'vue';
import { useI18n } from 'vue-i18n';
import { useAuthStore } from '@/stores/auth';
import { useSettingsStore } from '@/stores/settings';
import { useKnowledgeScopeCatalogStore } from '@/stores/knowledgeScopeCatalog';
import {
  knowledgeScopeValidationMessageKey,
  normalizeActiveMemberships,
  parsePositiveTenantId,
  resolveCatalogWorkspacesForScope,
  resolveWebKnowledgeScopeForSubmission,
  validateKnowledgeScopeAgainstMemberships,
  type KnowledgeScopeCatalogKB,
  type KnowledgeScopeMode,
} from '@/types/knowledgeScope';

const props = defineProps<{
  disabled?: boolean;
  isSharedAgent?: boolean;
  sharedSourceTenantId?: string | number | null;
  isKbDisabledByAgent?: boolean;
  agentAllowedKbIds?: string[] | null;
  kbCompatibilityCheck?: ((kb: KnowledgeScopeCatalogKB) => boolean) | null;
}>();

const { t } = useI18n();
const authStore = useAuthStore();
const settingsStore = useSettingsStore();
const catalogStore = useKnowledgeScopeCatalogStore();

const open = ref(false);

const scope = computed(() => settingsStore.knowledgeScope);
const effectiveSharedSourceTenantId = computed(() =>
  props.sharedSourceTenantId !== undefined
    ? props.sharedSourceTenantId
    : settingsStore.selectedAgentSourceTenantId,
);
const currentTenantId = computed(() => Number(authStore.effectiveTenantId || authStore.currentTenantId || 0));
const activeMemberships = computed(() => normalizeActiveMemberships(authStore.memberships));
const memberIdSet = computed(() => new Set(activeMemberships.value.map((m) => m.tenant_id)));

const selectedTenantIds = computed(() => scope.value.tenant_ids || []);
const selectedTenantSet = computed(() => new Set(selectedTenantIds.value));
const isSelectedEmpty = computed(() => scope.value.mode === 'selected' && selectedTenantIds.value.length === 0);
const staleSelectedTenantIds = computed(() =>
  scope.value.mode === 'selected' ? selectedTenantIds.value.filter((id) => !memberIdSet.value.has(id)) : [],
);
const scopeMembershipValidation = computed(() =>
  validateKnowledgeScopeAgainstMemberships(scope.value, activeMemberships.value, currentTenantId.value),
);
const sharedScopeResolution = computed(() => {
  if (!props.isSharedAgent) {
    return { excluded: false, valid: true, scope: scope.value };
  }
  const sourceTid = effectiveSharedSourceTenantId.value;
  if (sourceTid == null || String(sourceTid).trim() === '') {
    return { excluded: false, valid: false, errorCode: 'invalid_tenant_id' as const };
  }
  return resolveWebKnowledgeScopeForSubmission({
    embeddedMode: false,
    sharedAgentSourceTenantId: sourceTid,
    storeScope: scope.value,
    memberships: activeMemberships.value,
    currentTenantId: currentTenantId.value,
  });
});

const selectedKbIds = computed(() => scope.value.knowledge_base_ids || []);
const selectedKbSet = computed(() => new Set(selectedKbIds.value));
const hasKbFilter = computed(() => selectedKbIds.value.length > 0);
const kbFilterCount = computed(() => selectedKbIds.value.length);

const hasScopeError = computed(() =>
  (props.isSharedAgent ? !sharedScopeResolution.value.valid : !scopeMembershipValidation.value.valid) ||
  Boolean(settingsStore.knowledgeScopeInvalidReason) ||
  catalogStore.status === 'error',
);

const lockedSharedWorkspaceName = computed(() => {
  if (!props.isSharedAgent || !sharedScopeResolution.value.valid) return '';
  const tid = parsePositiveTenantId(effectiveSharedSourceTenantId.value);
  if (!tid) return '';
  return activeMemberships.value.find((m) => m.tenant_id === tid)?.tenant_name || `#${tid}`;
});

const sharedTriggerLabel = computed(() =>
  lockedSharedWorkspaceName.value || t('knowledgeScope.sharedAgentLocked'),
);
const sharedTriggerAriaLabel = computed(() => `${t('knowledgeScope.sharedAgentLocked')}: ${sharedTriggerLabel.value}`);

const modeOptions = computed<Array<{ mode: KnowledgeScopeMode; label: string; desc: string }>>(() => [
  {
    mode: 'all_accessible_workspaces',
    label: t('knowledgeScope.modes.allAccessible'),
    desc: t('knowledgeScope.modes.allAccessibleDesc'),
  },
  {
    mode: 'current_workspace',
    label: t('knowledgeScope.modes.currentWorkspace'),
    desc: authStore.currentTenantName
      ? t('knowledgeScope.modes.currentWorkspaceNamed', { name: authStore.currentTenantName })
      : t('knowledgeScope.modes.currentWorkspaceDesc'),
  },
  {
    mode: 'selected',
    label: t('knowledgeScope.modes.selected'),
    desc: t('knowledgeScope.modes.selectedDesc'),
  },
]);

const visibleCatalogWorkspaces = computed(() => {
  if (catalogStore.status !== 'ready') return [];
  const effectiveScope = props.isSharedAgent
    ? sharedScopeResolution.value.valid
      ? sharedScopeResolution.value.scope
      : null
    : scopeMembershipValidation.value.valid
      ? {
          mode: scope.value.mode,
          ...(scope.value.mode === 'selected' ? { tenant_ids: selectedTenantIds.value } : {}),
        }
      : null;
  if (!effectiveScope) return [];
  const base = resolveCatalogWorkspacesForScope(
    catalogStore.workspaces,
    activeMemberships.value,
    currentTenantId.value,
    effectiveScope,
  );
  const allowed = props.agentAllowedKbIds ? new Set(props.agentAllowedKbIds) : null;
  const compatCheck = props.kbCompatibilityCheck;
  if (!allowed && !compatCheck) return base;
  return base.map((ws) => ({
    ...ws,
    knowledge_bases: ws.knowledge_bases.filter((kb) => {
      if (allowed && !allowed.has(kb.id)) return false;
      if (compatCheck && !compatCheck(kb)) return false;
      return true;
    }),
  }));
});

const triggerLabel = computed(() => {
  if (isSelectedEmpty.value) {
    return t('knowledgeScope.emptySelectedLabel');
  }
  switch (scope.value.mode) {
    case 'current_workspace':
      return t('knowledgeScope.short.current');
    case 'selected': {
      const count = selectedTenantIds.value.length;
      if (count === 1) {
        const hit = activeMemberships.value.find((m) => m.tenant_id === selectedTenantIds.value[0]);
        return hit?.tenant_name || t('knowledgeScope.short.selectedCount', { count });
      }
      return t('knowledgeScope.short.selectedCount', { count });
    }
    default:
      return t('knowledgeScope.short.all');
  }
});

const triggerTitle = computed(() => {
  if (catalogStore.status === 'error') {
    return t('knowledgeScope.errors.catalogUnavailable');
  }
  if (props.isSharedAgent) {
    if (!sharedScopeResolution.value.valid) {
      return t(knowledgeScopeValidationMessageKey(sharedScopeResolution.value.errorCode));
    }
    return t('knowledgeScope.sharedAgentLockedHint');
  }
  if (!scopeMembershipValidation.value.valid) {
    return t(knowledgeScopeValidationMessageKey(scopeMembershipValidation.value.errorCode));
  }
  return t('knowledgeScope.title');
});

const triggerAriaLabel = computed(() => `${t('knowledgeScope.title')}: ${triggerLabel.value}`);

function onVisibleChange(visible: boolean) {
  if (visible) {
    if (activeMemberships.value.length === 0) {
      void authStore.ensureAuthMe();
    }
    if (props.isSharedAgent && !sharedScopeResolution.value.valid) {
      return;
    }
    if (catalogStore.status === 'idle') {
      void catalogStore.ensureLoaded(false);
    }
  }
}

function retryCatalog() {
  void catalogStore.ensureLoaded(true);
}

function selectMode(mode: KnowledgeScopeMode) {
  settingsStore.setKnowledgeScopeMode(mode, currentTenantId.value);
}

function toggleTenant(tenantId: number) {
  const next = new Set(selectedTenantIds.value);
  if (next.has(tenantId)) {
    next.delete(tenantId);
  } else {
    next.add(tenantId);
  }
  settingsStore.setKnowledgeScopeTenants(Array.from(next));
}

function toggleKB(kbId: string) {
  const next = new Set(selectedKbIds.value);
  if (next.has(kbId)) {
    next.delete(kbId);
  } else {
    next.add(kbId);
  }
  if (props.isSharedAgent && sharedScopeResolution.value.valid && sharedScopeResolution.value.scope) {
    const base = sharedScopeResolution.value.scope;
    const cleaned = Array.from(next);
    settingsStore.setKnowledgeScope({
      mode: 'selected',
      tenant_ids: [...(base.tenant_ids || [])],
      ...(cleaned.length > 0 ? { knowledge_base_ids: cleaned } : {}),
    });
    return;
  }
  settingsStore.setKnowledgeScopeKBs(Array.from(next));
}

function clearKbFilter() {
  if (props.isSharedAgent && sharedScopeResolution.value.valid && sharedScopeResolution.value.scope) {
    settingsStore.setKnowledgeScope({
      mode: 'selected',
      tenant_ids: [...(sharedScopeResolution.value.scope.tenant_ids || [])],
    });
    return;
  }
  settingsStore.setKnowledgeScopeKBs([]);
}
</script>

<style scoped lang="less">
.scope-selector-trigger {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  height: 28px;
  max-width: 160px;
  padding: 0 8px;
  border-radius: var(--app-radius-sm);
  border: none;
  background: transparent;
  color: var(--td-text-color-secondary);
  font-size: var(--app-text-sm);
  font-weight: 500;
  cursor: pointer;
  transition: background var(--app-motion-fast), color var(--app-motion-fast);
  position: relative;

  &:hover:not(.is-disabled):not(.is-locked) {
    background: var(--td-bg-color-secondarycontainer);
    color: var(--td-text-color-primary);
  }

  &.is-restricted {
    color: var(--td-brand-color);
    background: color-mix(in srgb, var(--td-brand-color) 8%, transparent);
  }

  &.is-error {
    color: var(--td-error-color);
    background: color-mix(in srgb, var(--td-error-color) 8%, transparent);
  }

  &.is-locked,
  &.is-disabled {
    opacity: 0.65;
    cursor: default;
  }
}

.scope-selector-trigger__icon {
  flex-shrink: 0;
}

.scope-selector-trigger__label {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.scope-selector-trigger__badge {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  min-width: 15px;
  height: 15px;
  padding: 0 4px;
  border-radius: var(--app-radius-md);
  background: var(--td-brand-color);
  color: #fff;
  font-size: var(--app-text-2xs);
  font-variant-numeric: tabular-nums;
}

.scope-selector-trigger__dot {
  width: 6px;
  height: 6px;
  border-radius: 50%;
  background: var(--td-error-color);
  flex-shrink: 0;
}

.scope-dropdown-arrow {
  flex-shrink: 0;
  opacity: 0.6;
  transition: transform var(--app-motion-base) ease;

  &.rotate {
    transform: rotate(180deg);
  }
}

.scope-popover {
  width: 312px;
  max-height: 420px;
  display: flex;
  flex-direction: column;
  padding: 10px 12px;
  gap: 10px;
  overflow-y: auto;
  background: var(--td-bg-color-container);
  color: var(--td-text-color-primary);
  font-size: var(--app-text-sm);
}

.scope-popover__header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}

.scope-popover__title {
  font-weight: 600;
  font-size: var(--app-text-md);
}

.scope-popover__preview-tag {
  font-size: var(--app-text-xs);
  padding: 1px 6px;
  border-radius: var(--app-radius-xs);
  background: var(--td-bg-color-secondarycontainer);
  color: var(--td-text-color-secondary);
}

.scope-popover__section {
  display: flex;
  flex-direction: column;
  gap: 6px;
  padding-top: 6px;
  border-top: 1px solid var(--td-component-stroke);
}

.scope-popover__section-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
}

.scope-popover__section-title {
  font-size: var(--app-text-sm);
  font-weight: 600;
  color: var(--td-text-color-secondary);
}

.scope-popover__count {
  font-size: var(--app-text-xs);
  color: var(--td-text-color-placeholder);
  font-variant-numeric: tabular-nums;
}

.scope-popover__clear,
.scope-popover__retry {
  border: none;
  background: transparent;
  color: var(--td-brand-color);
  font-size: var(--app-text-sm);
  cursor: pointer;
  padding: 0 2px;

  &:hover {
    text-decoration: underline;
  }
}

.scope-mode-list {
  display: flex;
  flex-direction: column;
  gap: 4px;
}

.scope-mode-option {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  width: 100%;
  text-align: left;
  padding: 6px 8px;
  border-radius: var(--app-radius-sm);
  border: 1px solid transparent;
  background: transparent;
  cursor: pointer;
  color: inherit;

  &:hover {
    background: var(--td-bg-color-secondarycontainer);
  }

  &.selected {
    background: color-mix(in srgb, var(--td-brand-color) 8%, transparent);
    border-color: color-mix(in srgb, var(--td-brand-color) 35%, transparent);
  }
}

.scope-mode-option__text {
  display: flex;
  flex-direction: column;
  gap: 1px;
  min-width: 0;
}

.scope-mode-option__label {
  font-weight: 500;
  font-size: var(--app-text-sm);
}

.scope-mode-option__desc {
  font-size: var(--app-text-xs);
  color: var(--td-text-color-secondary);
}

.scope-mode-option__check {
  color: var(--td-brand-color);
  flex-shrink: 0;
}

.scope-check-list,
.scope-kb-groups {
  display: flex;
  flex-direction: column;
  gap: 4px;
  max-height: 150px;
  overflow-y: auto;
}

.scope-kb-group {
  display: flex;
  flex-direction: column;
  gap: 2px;
}

.scope-kb-group__title {
  font-size: var(--app-text-xs);
  font-weight: 600;
  color: var(--td-text-color-placeholder);
  padding: 2px 4px;
}

.scope-kb-group__empty,
.scope-popover__hint {
  font-size: var(--app-text-sm);
  color: var(--td-text-color-placeholder);
  padding: 2px 4px;
}

.scope-check-item {
  display: flex;
  align-items: center;
  gap: 6px;
  padding: 4px 6px;
  border-radius: var(--app-radius-sm);
  cursor: pointer;

  &:hover {
    background: var(--td-bg-color-secondarycontainer);
  }

  &.checked {
    background: color-mix(in srgb, var(--td-brand-color) 6%, transparent);
  }
}

.scope-check-item__input {
  margin: 0;
  accent-color: var(--td-brand-color);
  flex-shrink: 0;
}

.scope-check-item__icon {
  color: var(--td-text-color-secondary);
  flex-shrink: 0;
}

.scope-check-item__name {
  flex: 1;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.scope-check-item__current {
  font-size: var(--app-text-2xs);
  padding: 1px 5px;
  border-radius: var(--app-radius-xs);
  background: var(--td-bg-color-secondarycontainer);
  color: var(--td-text-color-secondary);
  flex-shrink: 0;
}

.scope-popover__loading {
  display: flex;
  align-items: center;
  gap: 6px;
  font-size: var(--app-text-sm);
  color: var(--td-text-color-secondary);
  padding: 4px 2px;
}

.scope-popover__alert {
  padding: 6px 8px;
  border-radius: var(--app-radius-sm);
  font-size: var(--app-text-sm);
  line-height: 1.4;

  &--error {
    background: color-mix(in srgb, var(--td-error-color) 10%, transparent);
    color: var(--td-error-color);
    border: 1px solid color-mix(in srgb, var(--td-error-color) 30%, transparent);
  }
}

.scope-popover__alert-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
}
</style>
