package access

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

// countingPortalStore records every live snapshot load so tests can prove that
// prefiltered-out candidates never reach the expensive snapshot path.
type countingPortalStore struct {
	*fakeWebPortalStore
	loads []string
}

func (s *countingPortalStore) LoadPublishedDocumentReadSnapshot(
	ctx context.Context, user string, key uint64, kb string,
) (*types.EnterpriseReadSnapshot, error) {
	s.loads = append(s.loads, kb)
	return s.fakeWebPortalStore.LoadPublishedDocumentReadSnapshot(ctx, user, key, kb)
}

func (s *countingPortalStore) LoadDocumentReadSnapshot(
	ctx context.Context, user string, key uint64, kb string,
) (*types.EnterpriseReadSnapshot, error) {
	s.loads = append(s.loads, kb)
	return s.fakeWebPortalStore.LoadDocumentReadSnapshot(ctx, user, key, kb)
}

type subjectFilterDirectory struct {
	*fakeWebPortalDirectory
	filtered         []PortalKBDescriptor
	subjectCalls     int
	fullCalls        int
	subjectUser      string
	subjectScope     types.TenantAPIKeyScope
	filteredSnapshot []string
}

func (d *subjectFilterDirectory) ListPortalMCPCandidates(ctx context.Context) ([]PortalKBDescriptor, error) {
	d.fullCalls++
	return d.fakeWebPortalDirectory.ListPortalMCPCandidates(ctx)
}

func (d *subjectFilterDirectory) ListPortalMCPCandidatesForSubject(
	_ context.Context, user string, scope types.TenantAPIKeyScope,
) ([]PortalKBDescriptor, error) {
	d.subjectCalls++
	d.subjectUser = user
	d.subjectScope = scope
	d.filteredSnapshot = make([]string, 0, len(d.filtered))
	for _, kb := range d.filtered {
		d.filteredSnapshot = append(d.filteredSnapshot, kb.ID)
	}
	return append([]PortalKBDescriptor(nil), d.filtered...), nil
}

func newPrefilterFixture(
	t *testing.T,
) (*PortalMCPResolver, *countingPortalStore, *subjectFilterDirectory, *fakeWebPortalStore, context.Context) {
	t.Helper()
	base := &fakeWebPortalStore{
		snapshots: map[string]*types.EnterpriseReadSnapshot{},
		errs:      map[string]error{},
	}
	store := &countingPortalStore{fakeWebPortalStore: base}
	policy := &portalMCPPolicyStore{fakeWebPortalStore: base}
	directory := &subjectFilterDirectory{
		fakeWebPortalDirectory: &fakeWebPortalDirectory{
			candidates: []PortalKBDescriptor{
				portalMCPOwnCandidate,
				portalMCPPrivateCandidate,
				{TenantID: 100, ID: "other-tenant-kb", Name: "Other Tenant KB", SpaceName: "Other", Type: "document"},
			},
		},
		filtered: []PortalKBDescriptor{portalMCPOwnCandidate, portalMCPPrivateCandidate},
	}
	employees := &fakeWebPortalEmployees{allowed: map[string]bool{"alice": true}}
	resolver := &PortalMCPResolver{
		Enabled: true, PublishedDefaults: true, Directory: directory, Store: store,
		Public: NewEnterprisePublicReader(
			EnterprisePublicOptions{Enabled: true, PortalPublishedDefault: true},
			policy, employees, nil,
		),
		Documents: NewDocumentReader(true, store, portalMCPBase{}, employees),
		Employees: employees,
	}
	return resolver, store, directory, base, portalMCPContext()
}

func TestPortalMCPResolverPrefiltersParameterlessCandidates(t *testing.T) {
	t.Run("parameterless enumeration only snapshots filtered superset", func(t *testing.T) {
		resolver, store, directory, base, ctx := newPrefilterFixture(t)
		base.snapshots["own-kb"] = portalMCPOwnSnapshot()
		base.errs["foreign-private"] = types.ErrPrivateKnowledgeBase

		targets, err := resolver.Resolve(ctx, nil)
		require.NoError(t, err)
		require.Len(t, targets, 1)
		require.Equal(t, "own-kb", targets[0].Descriptor().ID)
		require.Equal(t, 1, directory.subjectCalls)
		require.Zero(t, directory.fullCalls, "parameterless enumeration must use the subject filter")
		require.Equal(t, "alice", directory.subjectUser)
		expectedScope := types.TenantAPIKeyScope{
			KeyID: 1, ScopeType: types.APIKeyScopeUserMCP,
			Capabilities: types.StringArray{"retrieve", "enterprise_retrieve"},
		}.Normalize()
		require.Equal(t, expectedScope, directory.subjectScope)
		for _, loaded := range store.loads {
			require.NotEqual(t, "other-tenant-kb", loaded, "prefiltered-out candidates must not load snapshots")
		}
		require.ElementsMatch(t, []string{"own-kb", "foreign-private"}, store.loads)
	})

	t.Run("explicit selectors keep the unfiltered lookup path", func(t *testing.T) {
		resolver, store, directory, base, ctx := newPrefilterFixture(t)
		base.snapshots["own-kb"] = portalMCPOwnSnapshot()

		targets, err := resolver.Resolve(ctx, []string{"own-kb"})
		require.NoError(t, err)
		require.Len(t, targets, 1)
		require.Equal(t, "own-kb", targets[0].Descriptor().ID)
		require.Zero(t, directory.subjectCalls)
		require.Positive(t, directory.fullCalls)
		require.ElementsMatch(t, []string{"own-kb"}, store.loads,
			"exact ID selection still resolves a single candidate")

		// Unknown and filtered-out IDs are indistinguishable: both ErrForbidden.
		store.loads = nil
		_, err = resolver.Resolve(ctx, []string{"other-tenant-kb"})
		require.ErrorIs(t, err, ErrForbidden)
		_, err = resolver.Resolve(ctx, []string{"missing-kb"})
		require.ErrorIs(t, err, ErrForbidden)
	})

	t.Run("explicit name lookup remains consistent", func(t *testing.T) {
		resolver, _, directory, base, ctx := newPrefilterFixture(t)
		base.snapshots["own-kb"] = portalMCPOwnSnapshot()

		targets, err := resolver.Resolve(ctx, []string{"Own KB"})
		require.NoError(t, err)
		require.Len(t, targets, 1)
		require.Equal(t, "own-kb", targets[0].Descriptor().ID)
		require.Zero(t, directory.subjectCalls)
	})

	t.Run("foreign private KB in superset is silently skipped and explicit stays denied", func(t *testing.T) {
		resolver, _, _, base, ctx := newPrefilterFixture(t)
		base.snapshots["own-kb"] = portalMCPOwnSnapshot()
		base.errs["foreign-private"] = types.ErrPrivateKnowledgeBase
		ctx, diagnostics := WithPortalDiagnostics(ctx)

		targets, err := resolver.Resolve(ctx, nil)
		require.NoError(t, err)
		require.Len(t, targets, 1)
		require.False(t, diagnostics.Partial())

		_, err = resolver.Resolve(ctx, []string{"foreign-private"})
		require.ErrorIs(t, err, ErrForbidden)
		require.False(t, diagnostics.Partial())
	})

	t.Run("oversized KB in superset is silently skipped", func(t *testing.T) {
		resolver, _, _, base, ctx := newPrefilterFixture(t)
		base.snapshots["own-kb"] = portalMCPOwnSnapshot()
		base.errs["foreign-private"] = types.ErrDocumentSnapshotBudgetExceeded
		ctx, diagnostics := WithPortalDiagnostics(ctx)

		targets, err := resolver.Resolve(ctx, nil)
		require.NoError(t, err)
		require.Len(t, targets, 1)
		require.False(t, diagnostics.Partial())
		_, err = resolver.Resolve(ctx, []string{"foreign-private"})
		require.ErrorIs(t, err, ErrForbidden)
	})

	t.Run("legacy fixed mode also uses the subject filter", func(t *testing.T) {
		resolver, store, directory, base, ctx := newPrefilterFixture(t)
		resolver.PublishedDefaults = false
		resolver.Public = NewEnterprisePublicReader(
			EnterprisePublicOptions{Enabled: true},
			&portalMCPPolicyStore{fakeWebPortalStore: base},
			resolver.Employees, nil,
		)
		base.snapshots["own-kb"] = portalMCPLegacyApprovedSnapshot("own-kb")
		base.snapshots["own-kb"].Documents[0].Channel = "web"
		base.errs["foreign-private"] = types.ErrPrivateKnowledgeBase
		ctx = types.WithTenantAPIKeyScope(ctx, types.TenantAPIKeyScope{
			KeyID: 1, ScopeType: types.APIKeyScopeUserMCP,
			Capabilities: types.StringArray{"retrieve"},
		})

		targets, err := resolver.Resolve(ctx, nil)
		require.NoError(t, err)
		require.Len(t, targets, 1)
		require.Equal(t, "own-kb", targets[0].Descriptor().ID)
		require.Equal(t, 1, directory.subjectCalls)
		require.Zero(t, directory.fullCalls)
		for _, loaded := range store.loads {
			require.NotEqual(t, "other-tenant-kb", loaded)
		}
	})

	t.Run("directory without subject filter keeps original behavior", func(t *testing.T) {
		f := newPortalMCPFixture(true, portalMCPOwnCandidate)
		f.store.snapshots["own-kb"] = portalMCPOwnSnapshot()

		targets, err := f.resolver.Resolve(portalMCPContext(), nil)
		require.NoError(t, err)
		require.Len(t, targets, 1)
	})
}
