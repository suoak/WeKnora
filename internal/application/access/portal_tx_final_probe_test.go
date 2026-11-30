//go:build portal_tx_final_probe

package access

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// These credential-free contracts exercise the real public/base predicate.
// They are not evidence of PostgreSQL isolation or production DI binding.
type txFinalProbeStore struct {
	DocumentPolicyStore
	EnterprisePolicyStore
	row   *types.EnterpriseReadSnapshot
	loads int
}

func (s *txFinalProbeStore) LoadPublishedDocumentReadSnapshot(
	_ context.Context, _ string, _ uint64, _ string,
) (*types.EnterpriseReadSnapshot, error) {
	s.loads++
	return clonePortalSnapshot(s.row), nil
}

type txFinalProbeEmployee struct{ store *txFinalProbeStore }

func (s txFinalProbeEmployee) IsEnterpriseEmployee(context.Context, string) (bool, error) {
	return s.store.row.UserActive, nil
}

type txFinalProbeMembers struct{}

func (txFinalProbeMembers) GetMembership(context.Context, string, uint64) (*types.TenantMember, error) {
	return &types.TenantMember{UserID: "employee", TenantID: 1,
		Role: types.TenantRoleViewer, Status: types.TenantMemberStatusActive}, nil
}

type txFinalProbeKBs struct{}

func (txFinalProbeKBs) GetKnowledgeBaseByID(context.Context, string) (*types.KnowledgeBase, error) {
	return &types.KnowledgeBase{ID: "kb", TenantID: 1}, nil
}

type txFinalProbeKeys struct {
	store   *txFinalProbeStore
	dynamic bool
}

func (s txFinalProbeKeys) GetUserMCPTenantScope(
	_ context.Context, key, tenant uint64,
) (*types.APIKeyTenantScope, error) {
	if s.dynamic && (!s.store.row.UserActive || s.store.row.Credential.RevokedAt != nil) {
		return nil, ErrForbidden
	}
	return &types.APIKeyTenantScope{APIKeyID: key, TenantID: tenant, KBScopeMode: types.APIKeyKBScopeAll}, nil
}

func txFinalProbeFixture(t *testing.T, dynamic bool) (context.Context, *txFinalProbeStore, *PortalKBTarget) {
	t.Helper()
	ctx, original := candidateIdentityFixture()
	owner := "employee"
	row := &types.EnterpriseReadSnapshot{
		UserID: owner, UserActive: true, TenantActive: true, TenantID: 1,
		KBID: "kb", KBType: "document", PortalPublished: true,
		Credential: types.EnterpriseCredential{ID: 7, OwnerUserID: &owner, ScopeType: types.APIKeyScopeUserMCP,
			Capabilities: types.StringArray{"retrieve", "enterprise_retrieve"}},
		Documents: []types.EnterpriseDocumentState{{ID: "doc", TenantID: 1, KnowledgeBaseID: "kb",
			CurrentVersion: "published-epoch-v1:initial", Type: "file",
			ParseStatus: types.ParseStatusCompleted, EnableStatus: "enabled"}},
	}
	store := &txFinalProbeStore{row: row}
	employees := txFinalProbeEmployee{store}
	public := NewEnterprisePublicReader(EnterprisePublicOptions{Enabled: true, PortalPublishedDefault: true},
		store, employees, nil)
	base := &LiveDocumentBaseVerifier{Members: txFinalProbeMembers{},
		Keys: txFinalProbeKeys{store, dynamic}, KBs: txFinalProbeKBs{},
		EnterpriseScope: func(ctx context.Context, tenant uint64, kb string) error {
			grant, err := public.Authorize(ctx, kb)
			if err != nil {
				return err
			}
			if !grant.ResourceMatches(tenant, kb) {
				return ErrForbidden
			}
			return nil
		}}
	original.resolver = &PortalMCPResolver{Enabled: true, PublishedDefaults: true,
		Store: store, Public: public, Employees: employees,
		Documents: NewDocumentReader(true, store, base, employees)}
	grant, err := public.Authorize(ctx, "kb")
	require.NoError(t, err)
	original.public = grant
	store.loads = 0
	return ctx, store, original
}

func TestTxFinalRebindRetainsAllGInterleavingDenials(t *testing.T) {
	// Exact original G mutation families, both fixed and dynamic key modes:
	// all ten must deny, including the seven formerly false-allow scenarios.
	mutations := map[string]func(*types.EnterpriseReadSnapshot){
		"key-revoke": func(s *types.EnterpriseReadSnapshot) {
			now := time.Now()
			s.Credential.RevokedAt = &now
		},
		"account-disable": func(s *types.EnterpriseReadSnapshot) { s.UserActive = false },
		"portal-withdraw": func(s *types.EnterpriseReadSnapshot) { s.PortalPublished = false },
		"source-version": func(s *types.EnterpriseReadSnapshot) {
			s.Documents[0].CurrentVersion = "changed-after-factory"
		},
		"document-policy": func(s *types.EnterpriseReadSnapshot) {
			s.Documents[0].Policy = types.EnterprisePolicyMCPBlocked
		},
	}
	for _, dynamic := range []bool{false, true} {
		for name, mutate := range mutations {
			mode := "fixed/"
			if dynamic {
				mode = "dynamic_all/"
			}
			t.Run(mode+name, func(t *testing.T) {
				ctx, store, admitted := txFinalProbeFixture(t, dynamic)
				owned, err := RebindPortalFinalProbe(admitted, admitted.resolver, admitted.resolver)
				require.NoError(t, err)
				require.Zero(t, store.loads, "factory/rebinding must not preload authorization")
				mutate(store.row)
				control := admitted.Revalidate(WithoutPortalSnapshotReads(ctx))
				candidate := owned.Revalidate(WithoutPortalSnapshotReads(ctx))
				require.Error(t, control)
				require.Equal(t, control, candidate)
				require.Error(t, candidate, "retain original strong denial assertion")
			})
		}
	}
}

func TestTxFinalRebindOwnsEvidenceAndLaterConsumerIsFresh(t *testing.T) {
	ctx, store, admitted := txFinalProbeFixture(t, false)
	owned, err := RebindPortalFinalProbe(admitted, admitted.resolver, admitted.resolver)
	require.NoError(t, err)
	require.NotSame(t, admitted, owned)
	require.NotSame(t, admitted.public.snapshot, owned.public.snapshot)
	require.NoError(t, owned.Revalidate(WithoutPortalSnapshotReads(ctx)))
	admitted.public.snapshot.Documents[0].CurrentVersion = "caller-mutated-evidence"
	require.NotEqual(t, admitted.public.snapshot, owned.public.snapshot)
	store.row.PortalPublished = false
	require.Error(t, owned.Revalidate(WithoutPortalSnapshotReads(ctx)),
		"a previous success cannot authorize next consumer")
}

func TestTxFinalRebindRejectsMissingOrUnsupportedOriginalBase(t *testing.T) {
	_, _, admitted := txFinalProbeFixture(t, false)
	_, err := RebindPortalFinalProbe(nil, admitted.resolver, admitted.resolver)
	require.ErrorIs(t, err, ErrTxFinalUnsupported)
	base := admitted.resolver.Documents.base.(*LiveDocumentBaseVerifier)
	base.Files = func(context.Context, uint64, string) error {
		return ErrForbidden
	}
	_, err = RebindPortalFinalProbe(admitted, admitted.resolver, admitted.resolver)
	require.ErrorIs(t, err, ErrTxFinalUnsupported, "never silently drop an extra original verifier")
	t.Run("typed_nil_original_base", func(t *testing.T) {
		_, _, original := txFinalProbeFixture(t, false)
		_, _, replacement := txFinalProbeFixture(t, false)
		var missing *LiveDocumentBaseVerifier
		original.resolver.Documents.base = missing
		var owned *PortalKBTarget
		var err error
		require.NotPanics(t, func() {
			owned, err = RebindPortalFinalProbe(original, original.resolver, replacement.resolver)
		})
		require.ErrorIs(t, err, ErrTxFinalUnsupported)
		require.Nil(t, owned)
	})
}

func TestTxFinalRebindRejectsSameOptionsDifferentOrigin(t *testing.T) {
	_, _, admitted := txFinalProbeFixture(t, false)
	_, _, other := txFinalProbeFixture(t, false)
	_, err := RebindPortalFinalProbe(admitted, other.resolver, other.resolver)
	require.ErrorIs(t, err, ErrTxFinalUnsupported)
}

func TestTxFinalPoolOwnershipRejectsUnknownOrHiddenTransactions(t *testing.T) {
	for _, pool := range []any{nil, (*sql.DB)(nil), &sql.Tx{}, struct{ gorm.ConnPool }{}} {
		require.False(t, PortalTxFinalProbeRootPool(pool))
	}
	require.True(t, PortalTxFinalProbeRootPool(&sql.DB{}))
	for _, pool := range []any{nil, (*sql.Tx)(nil), &sql.DB{}, struct{ gorm.ConnPool }{}} {
		require.False(t, PortalTxFinalProbeTransaction(pool))
	}
	require.True(t, PortalTxFinalProbeTransaction(&sql.Tx{}))
}
