package access

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type portalMCPPolicyStore struct {
	*fakeWebPortalStore
	enterpriseErr error
}

func (s *portalMCPPolicyStore) LoadEnterpriseReadSnapshot(
	_ context.Context, _ string, _ uint64, kbID string,
) (*types.EnterpriseReadSnapshot, error) {
	if s.enterpriseErr != nil {
		return nil, s.enterpriseErr
	}
	if err := s.errs[kbID]; err != nil {
		return nil, err
	}
	return clonePortalSnapshot(s.snapshots[kbID]), nil
}

func (s *portalMCPPolicyStore) ChangeEnterprisePolicy(
	context.Context, types.EnterprisePolicyChange,
) (*types.EnterprisePolicy, error) {
	return nil, ErrForbidden
}

type portalMCPBase struct{}

func (portalMCPBase) CheckDocumentReadBase(
	context.Context, uint64, string, types.DocumentOperation, bool,
) error {
	return nil
}

var (
	portalMCPOwnCandidate = PortalKBDescriptor{
		TenantID: 99, ID: "own-kb", Name: "Own KB", SpaceName: "Space", Type: "document",
	}
	portalMCPPrivateCandidate = PortalKBDescriptor{
		TenantID: 99, ID: "foreign-private", Name: "Foreign Private", SpaceName: "Space", Type: "document",
	}
)

type portalMCPFixture struct {
	resolver  *PortalMCPResolver
	store     *fakeWebPortalStore
	directory *fakeWebPortalDirectory
	policy    *portalMCPPolicyStore
}

func newPortalMCPFixture(publishedDefaults bool, candidates ...PortalKBDescriptor) *portalMCPFixture {
	store := &fakeWebPortalStore{
		snapshots: map[string]*types.EnterpriseReadSnapshot{},
		errs:      map[string]error{},
	}
	policy := &portalMCPPolicyStore{fakeWebPortalStore: store}
	directory := &fakeWebPortalDirectory{candidates: candidates}
	employees := &fakeWebPortalEmployees{allowed: map[string]bool{"alice": true}}
	resolver := &PortalMCPResolver{
		Enabled: true, PublishedDefaults: publishedDefaults,
		Directory: directory, Store: store,
		Public: NewEnterprisePublicReader(
			EnterprisePublicOptions{Enabled: true, PortalPublishedDefault: publishedDefaults},
			policy, employees, nil,
		),
		Documents: NewDocumentReader(true, store, portalMCPBase{}, employees),
		Employees: employees,
	}
	return &portalMCPFixture{resolver: resolver, store: store, directory: directory, policy: policy}
}

func portalMCPContext() context.Context {
	return types.WithTenantAPIKeyScope(
		makeKeylessWebContext("alice", 99, types.TenantRoleViewer),
		types.TenantAPIKeyScope{
			KeyID: 1, ScopeType: types.APIKeyScopeUserMCP,
			Capabilities: types.StringArray{"retrieve", "enterprise_retrieve"},
		},
	)
}

func portalMCPOwnSnapshot() *types.EnterpriseReadSnapshot {
	owner := "alice"
	snapshot := makePublishedSnapshot("alice", 99, "own-kb", "own-doc")
	snapshot.Credential = types.EnterpriseCredential{
		ID: 1, OwnerUserID: &owner, ScopeType: types.APIKeyScopeUserMCP,
		Capabilities: types.StringArray{"retrieve", "enterprise_retrieve"},
	}
	return snapshot
}

func portalMCPApprovedPolicy() types.EnterprisePolicy {
	reviewedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	reviewer := "reviewer"
	return types.EnterprisePolicy{
		State: types.EnterprisePolicyApproved, Policy: types.EnterprisePolicyInherit,
		ContentClass: "ordinary", SourceACLState: "local", Revision: 1,
		ProposedBy: "owner", ReviewedBy: &reviewer, ReviewedAt: &reviewedAt,
	}
}

func portalMCPLegacyApprovedSnapshot(kbID string) *types.EnterpriseReadSnapshot {
	owner := "alice"
	snapshot := makePublishedSnapshot("alice", 99, kbID, kbID+"-doc")
	snapshot.Credential = types.EnterpriseCredential{
		ID: 1, OwnerUserID: &owner, ScopeType: types.APIKeyScopeUserMCP,
		Capabilities: types.StringArray{"retrieve", "enterprise_retrieve"},
	}
	snapshot.Space = portalMCPApprovedPolicy()
	snapshot.KB = portalMCPApprovedPolicy()
	snapshot.Documents[0].EnterprisePolicy = portalMCPApprovedPolicy()
	snapshot.Documents[0].ResourceVersion = snapshot.Documents[0].CurrentVersion
	return snapshot
}

func TestPortalMCPResolverSilentlySkipsForeignPrivateKnowledgeBase(t *testing.T) {
	t.Run("enumeration returns accessible KBs without partial diagnostics", func(t *testing.T) {
		f := newPortalMCPFixture(true, portalMCPOwnCandidate, portalMCPPrivateCandidate)
		f.store.snapshots["own-kb"] = portalMCPOwnSnapshot()
		f.store.errs["foreign-private"] = types.ErrPrivateKnowledgeBase
		ctx, diagnostics := WithPortalDiagnostics(portalMCPContext())

		targets, err := f.resolver.Resolve(ctx, nil)
		require.NoError(t, err)
		require.Len(t, targets, 1)
		require.Equal(t, "own-kb", targets[0].Descriptor().ID)
		require.False(t, diagnostics.Partial())
	})

	t.Run("enumeration with only a foreign private KB returns an empty scope", func(t *testing.T) {
		f := newPortalMCPFixture(true, portalMCPPrivateCandidate)
		f.store.errs["foreign-private"] = types.ErrPrivateKnowledgeBase
		ctx, diagnostics := WithPortalDiagnostics(portalMCPContext())

		targets, err := f.resolver.Resolve(ctx, nil)
		require.NoError(t, err)
		require.Empty(t, targets)
		require.False(t, diagnostics.Partial())
	})

	t.Run("explicit request for a foreign private KB is denied", func(t *testing.T) {
		f := newPortalMCPFixture(true, portalMCPOwnCandidate, portalMCPPrivateCandidate)
		f.store.snapshots["own-kb"] = portalMCPOwnSnapshot()
		f.store.errs["foreign-private"] = types.ErrPrivateKnowledgeBase
		ctx, diagnostics := WithPortalDiagnostics(portalMCPContext())

		targets, err := f.resolver.Resolve(ctx, []string{"foreign-private"})
		require.ErrorIs(t, err, ErrForbidden)
		require.Nil(t, targets)
		require.False(t, diagnostics.Partial())

		// A missing KB behaves identically: no existence oracle.
		targets, err = f.resolver.Resolve(ctx, []string{"missing-kb"})
		require.ErrorIs(t, err, ErrForbidden)
		require.Nil(t, targets)
	})

	t.Run("mixed explicit request including a foreign private KB is denied", func(t *testing.T) {
		f := newPortalMCPFixture(true, portalMCPOwnCandidate, portalMCPPrivateCandidate)
		f.store.snapshots["own-kb"] = portalMCPOwnSnapshot()
		f.store.errs["foreign-private"] = types.ErrPrivateKnowledgeBase
		ctx, diagnostics := WithPortalDiagnostics(portalMCPContext())

		targets, err := f.resolver.Resolve(ctx, []string{"own-kb", "foreign-private"})
		require.ErrorIs(t, err, ErrForbidden)
		require.Nil(t, targets)
		require.False(t, diagnostics.Partial())
	})

	t.Run("unknown source failures still fail closed", func(t *testing.T) {
		f := newPortalMCPFixture(true, portalMCPOwnCandidate, portalMCPPrivateCandidate)
		f.store.snapshots["own-kb"] = portalMCPOwnSnapshot()
		f.store.errs["foreign-private"] = errors.New("driver unavailable")
		ctx, _ := WithPortalDiagnostics(portalMCPContext())

		targets, err := f.resolver.Resolve(ctx, nil)
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrForbidden)
		require.NotErrorIs(t, err, types.ErrLegacySourceRestricted)
		require.Nil(t, targets)
	})

	t.Run("legacy source restrictions keep their partial diagnostics", func(t *testing.T) {
		held := PortalKBDescriptor{TenantID: 99, ID: "held", Name: "Held", SpaceName: "Space", Type: "document"}
		f := newPortalMCPFixture(true, portalMCPOwnCandidate, held)
		f.store.snapshots["own-kb"] = portalMCPOwnSnapshot()
		f.store.errs["held"] = types.ErrLegacySourceRestricted
		ctx, diagnostics := WithPortalDiagnostics(portalMCPContext())

		targets, err := f.resolver.Resolve(ctx, nil)
		require.NoError(t, err)
		require.Len(t, targets, 1)
		require.Equal(t, "own-kb", targets[0].Descriptor().ID)
		require.True(t, diagnostics.Partial())

		heldOnly := newPortalMCPFixture(true, held)
		heldOnly.store.errs["held"] = types.ErrLegacySourceRestricted
		heldCtx, heldDiagnostics := WithPortalDiagnostics(portalMCPContext())
		targets, err = heldOnly.resolver.Resolve(heldCtx, nil)
		require.ErrorIs(t, err, types.ErrLegacySourceRestricted)
		require.Nil(t, targets)
		require.True(t, heldDiagnostics.Partial())
	})

	t.Run("legacy mode silently skips foreign private KB candidates", func(t *testing.T) {
		f := newPortalMCPFixture(false, portalMCPPrivateCandidate)
		f.store.errs["foreign-private"] = types.ErrPrivateKnowledgeBase
		ctx, diagnostics := WithPortalDiagnostics(portalMCPContext())

		targets, err := f.resolver.Resolve(ctx, nil)
		require.NoError(t, err)
		require.Empty(t, targets)
		require.False(t, diagnostics.Partial())
	})

	t.Run("wrapped private denial from public authorize is silently skipped", func(t *testing.T) {
		wrapped := PortalKBDescriptor{
			TenantID: 99, ID: "wrapped-private", Name: "Wrapped Private", SpaceName: "Space", Type: "document",
		}
		f := newPortalMCPFixture(false, wrapped)
		f.store.snapshots["wrapped-private"] = portalMCPLegacyApprovedSnapshot("wrapped-private")
		f.policy.enterpriseErr = types.ErrPrivateKnowledgeBase
		ctx, diagnostics := WithPortalDiagnostics(portalMCPContext())

		targets, err := f.resolver.Resolve(ctx, nil)
		require.NoError(t, err)
		require.Empty(t, targets)
		require.False(t, diagnostics.Partial())
	})
}

func TestPortalMCPResolverSkipsOversizedCandidateWithoutDiagnostics(t *testing.T) {
	oversized := PortalKBDescriptor{
		TenantID: 99, ID: "oversized-kb", Name: "Oversized KB", SpaceName: "Space", Type: "document",
	}
	t.Run("healthy KBs remain readable when an oversized candidate exists", func(t *testing.T) {
		f := newPortalMCPFixture(true, portalMCPOwnCandidate, oversized)
		f.store.snapshots["own-kb"] = portalMCPOwnSnapshot()
		f.store.errs["oversized-kb"] = types.ErrDocumentSnapshotBudgetExceeded
		ctx, diagnostics := WithPortalDiagnostics(portalMCPContext())

		targets, err := f.resolver.Resolve(ctx, nil)
		require.NoError(t, err)
		require.Len(t, targets, 1)
		require.Equal(t, "own-kb", targets[0].Descriptor().ID)
		require.False(t, diagnostics.Partial())
	})

	t.Run("only an oversized candidate yields an empty scope", func(t *testing.T) {
		f := newPortalMCPFixture(true, oversized)
		f.store.errs["oversized-kb"] = types.ErrDocumentSnapshotBudgetExceeded
		ctx, diagnostics := WithPortalDiagnostics(portalMCPContext())

		targets, err := f.resolver.Resolve(ctx, nil)
		require.NoError(t, err)
		require.Empty(t, targets)
		require.False(t, diagnostics.Partial())
	})

	t.Run("explicit request for the oversized candidate is denied", func(t *testing.T) {
		f := newPortalMCPFixture(true, portalMCPOwnCandidate, oversized)
		f.store.snapshots["own-kb"] = portalMCPOwnSnapshot()
		f.store.errs["oversized-kb"] = types.ErrDocumentSnapshotBudgetExceeded
		ctx, diagnostics := WithPortalDiagnostics(portalMCPContext())

		targets, err := f.resolver.Resolve(ctx, []string{"oversized-kb"})
		require.ErrorIs(t, err, ErrForbidden)
		require.Nil(t, targets)
		require.False(t, diagnostics.Partial())

		targets, err = f.resolver.Resolve(ctx, []string{"own-kb", "oversized-kb"})
		require.ErrorIs(t, err, ErrForbidden)
		require.Nil(t, targets)
	})

	t.Run("unknown errors still abort resolution", func(t *testing.T) {
		f := newPortalMCPFixture(true, oversized)
		f.store.errs["oversized-kb"] = errors.New("driver unavailable")
		ctx, _ := WithPortalDiagnostics(portalMCPContext())

		targets, err := f.resolver.Resolve(ctx, nil)
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrForbidden)
		require.NotErrorIs(t, err, types.ErrLegacySourceRestricted)
		require.NotErrorIs(t, err, types.ErrDocumentSnapshotBudgetExceeded)
		require.Nil(t, targets)
	})
}
