package types

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestKnowledgeScopeNilIsExplicitlyLegacy(t *testing.T) {
	var scope *KnowledgeScope
	require.True(t, scope.IsLegacy())
	require.Nil(t, scope.Clone())
	require.Nil(t, scope.CopyTenantIDs())
	require.Nil(t, scope.CopyKnowledgeBaseIDs())
	require.False(t, scope.HasKnowledgeBaseFilter())

	normalized, err := scope.Normalize()
	require.ErrorIs(t, err, ErrNilKnowledgeScope)
	require.Nil(t, normalized)
	require.ErrorIs(t, scope.Validate(), ErrNilKnowledgeScope)

	emptyNonNil := &KnowledgeScope{}
	require.False(t, emptyNonNil.IsLegacy(), "non-nil zero struct must not masquerade as legacy")
	require.ErrorIs(t, emptyNonNil.Validate(), ErrInvalidKnowledgeScope)
}

func TestKnowledgeScopeModesAndValidationFailClosed(t *testing.T) {
	t.Run("valid modes", func(t *testing.T) {
		all, err := (&KnowledgeScope{
			Mode:             KnowledgeScopeModeAllAccessibleWorkspaces,
			KnowledgeBaseIDs: []string{"kb-1", "kb-2", "kb-1"},
		}).Normalize()
		require.NoError(t, err)
		require.Equal(t, KnowledgeScopeModeAllAccessibleWorkspaces, all.Mode)
		require.Nil(t, all.TenantIDs)
		require.Equal(t, []string{"kb-1", "kb-2"}, all.KnowledgeBaseIDs)
		require.True(t, all.HasKnowledgeBaseFilter())

		current, err := (&KnowledgeScope{
			Mode:      KnowledgeScopeModeCurrentWorkspace,
			TenantIDs: []uint64{},
		}).Normalize()
		require.NoError(t, err)
		require.Equal(t, KnowledgeScopeModeCurrentWorkspace, current.Mode)
		require.Nil(t, current.TenantIDs)
		require.False(t, current.HasKnowledgeBaseFilter())

		selected, err := (&KnowledgeScope{
			Mode:             KnowledgeScopeModeSelected,
			TenantIDs:        []uint64{10, 20, 10},
			KnowledgeBaseIDs: []string{"kb-a"},
		}).Normalize()
		require.NoError(t, err)
		require.Equal(t, []uint64{10, 20}, selected.TenantIDs)
		require.Equal(t, []string{"kb-a"}, selected.KnowledgeBaseIDs)
	})

	t.Run("invalid modes", func(t *testing.T) {
		for _, mode := range []KnowledgeScopeMode{
			"",
			"all",
			"current",
			"ALL_ACCESSIBLE_WORKSPACES",
			" current_workspace ",
			"bogus",
		} {
			s := &KnowledgeScope{Mode: mode, TenantIDs: []uint64{1}}
			err := s.Validate()
			require.ErrorIs(t, err, ErrInvalidKnowledgeScope, "mode=%q", mode)
		}
	})

	t.Run("selected empty tenant_ids is invalid", func(t *testing.T) {
		for _, ids := range [][]uint64{nil, {}} {
			err := (&KnowledgeScope{
				Mode:      KnowledgeScopeModeSelected,
				TenantIDs: ids,
			}).Validate()
			require.ErrorIs(t, err, ErrInvalidKnowledgeScope)
		}
	})

	t.Run("unexpected tenant_ids outside selected mode", func(t *testing.T) {
		for _, mode := range []KnowledgeScopeMode{
			KnowledgeScopeModeAllAccessibleWorkspaces,
			KnowledgeScopeModeCurrentWorkspace,
		} {
			err := (&KnowledgeScope{
				Mode:      mode,
				TenantIDs: []uint64{1},
			}).Validate()
			require.ErrorIs(t, err, ErrInvalidKnowledgeScope, "mode=%s", mode)
		}
	})

	t.Run("zero and malformed identifiers fail closed", func(t *testing.T) {
		require.ErrorIs(t, (&KnowledgeScope{
			Mode:      KnowledgeScopeModeSelected,
			TenantIDs: []uint64{1, 0},
		}).Validate(), ErrInvalidKnowledgeScope)

		for _, badKB := range []string{
			"",
			"   ",
			" kb-1",
			"kb-1 ",
			"kb\n1",
			"kb\x001",
			strings.Repeat("a", maxKnowledgeScopeIDLength+1),
		} {
			err := (&KnowledgeScope{
				Mode:             KnowledgeScopeModeCurrentWorkspace,
				KnowledgeBaseIDs: []string{"kb-ok", badKB},
			}).Validate()
			require.ErrorIs(t, err, ErrInvalidKnowledgeScope, "badKB=%q", badKB)
		}
	})

	t.Run("oversize requests fail closed before deduplication", func(t *testing.T) {
		tooManyTenants := make([]uint64, MaxKnowledgeScopeTenants+1)
		for i := range tooManyTenants {
			tooManyTenants[i] = 1 // duplicate still exceeds raw input cap
		}
		require.ErrorIs(t, (&KnowledgeScope{
			Mode:      KnowledgeScopeModeSelected,
			TenantIDs: tooManyTenants,
		}).Validate(), ErrInvalidKnowledgeScope)

		tooManyKBs := make([]string, MaxKnowledgeScopeKnowledgeBases+1)
		for i := range tooManyKBs {
			tooManyKBs[i] = "kb-dup"
		}
		require.ErrorIs(t, (&KnowledgeScope{
			Mode:             KnowledgeScopeModeCurrentWorkspace,
			KnowledgeBaseIDs: tooManyKBs,
		}).Validate(), ErrInvalidKnowledgeScope)
	})
}

func TestKnowledgeScopeImmutabilityAndJSON(t *testing.T) {
	inputTenants := []uint64{1, 2}
	inputKBs := []string{"kb-1", "kb-2"}
	orig := &KnowledgeScope{
		Mode:             KnowledgeScopeModeSelected,
		TenantIDs:        inputTenants,
		KnowledgeBaseIDs: inputKBs,
	}

	normalized, err := orig.Normalize()
	require.NoError(t, err)

	// Mutating original input slices must not affect normalized copy.
	inputTenants[0] = 999
	inputKBs[0] = "kb-evil"
	require.Equal(t, []uint64{1, 2}, normalized.TenantIDs)
	require.Equal(t, []string{"kb-1", "kb-2"}, normalized.KnowledgeBaseIDs)

	// Mutating returned copies must not affect normalized scope.
	copiedTenants := normalized.CopyTenantIDs()
	copiedKBs := normalized.CopyKnowledgeBaseIDs()
	copiedTenants[1] = 888
	copiedKBs[1] = "kb-tamper"
	require.Equal(t, []uint64{1, 2}, normalized.TenantIDs)
	require.Equal(t, []string{"kb-1", "kb-2"}, normalized.KnowledgeBaseIDs)

	cloned := normalized.Clone()
	cloned.TenantIDs[0] = 777
	cloned.KnowledgeBaseIDs[0] = "kb-clone"
	require.Equal(t, []uint64{1, 2}, normalized.TenantIDs)
	require.Equal(t, []string{"kb-1", "kb-2"}, normalized.KnowledgeBaseIDs)

	var decoded struct {
		Scope *KnowledgeScope `json:"knowledge_scope"`
	}
	require.NoError(t, json.Unmarshal([]byte(`{}`), &decoded))
	require.True(t, decoded.Scope.IsLegacy())

	require.NoError(t, json.Unmarshal([]byte(`{"knowledge_scope":{}}`), &decoded))
	require.False(t, decoded.Scope.IsLegacy())
	require.ErrorIs(t, decoded.Scope.Validate(), ErrInvalidKnowledgeScope)
}
