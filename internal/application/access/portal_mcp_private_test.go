package access

import (
	"context"
	"errors"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type portalMCPPolicyStore struct {
	*fakeWebPortalStore
}

func (s *portalMCPPolicyStore) LoadEnterpriseReadSnapshot(
	context.Context, string, uint64, string,
) (*types.EnterpriseReadSnapshot, error) {
	return nil, ErrForbidden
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

func portalMCPOwnSnapshot() *types.EnterpriseReadSnapshot {
	owner := "alice"
	snapshot := makePublishedSnapshot("alice", 99, "own-kb", "own-doc")
	snapshot.Credential = types.EnterpriseCredential{
		ID: 1, OwnerUserID: &owner, ScopeType: types.APIKeyScopeUserMCP,
		Capabilities: types.StringArray{"retrieve", "enterprise_retrieve"},
	}
	return snapshot
}

func TestPortalMCPResolverSkipsForeignPrivateKnowledgeBaseCandidate(t *testing.T) {
	store := &fakeWebPortalStore{
		snapshots: map[string]*types.EnterpriseReadSnapshot{"own-kb": portalMCPOwnSnapshot()},
		errs:      map[string]error{"foreign-private": types.ErrPrivateKnowledgeBase},
	}
	directory := &fakeWebPortalDirectory{candidates: []PortalKBDescriptor{
		{TenantID: 99, ID: "own-kb", Name: "Own KB", SpaceName: "Space", Type: "document"},
		{TenantID: 99, ID: "foreign-private", Name: "Foreign Private", SpaceName: "Space", Type: "document"},
	}}
	employees := &fakeWebPortalEmployees{allowed: map[string]bool{"alice": true}}
	resolver := &PortalMCPResolver{
		Enabled: true, PublishedDefaults: true, Directory: directory, Store: store,
		Public: NewEnterprisePublicReader(
			EnterprisePublicOptions{Enabled: true, PortalPublishedDefault: true},
			&portalMCPPolicyStore{store}, employees, nil,
		),
		Documents: NewDocumentReader(true, store, portalMCPBase{}, employees),
		Employees: employees,
	}
	ctx := types.WithTenantAPIKeyScope(
		makeKeylessWebContext("alice", 99, types.TenantRoleViewer),
		types.TenantAPIKeyScope{
			KeyID: 1, ScopeType: types.APIKeyScopeUserMCP,
			Capabilities: types.StringArray{"retrieve", "enterprise_retrieve"},
		},
	)

	targets, err := resolver.Resolve(ctx, nil)
	require.NoError(t, err)
	require.Len(t, targets, 1)
	require.Equal(t, "own-kb", targets[0].Descriptor().ID)

	// An explicit request for a foreign private KB must remain denied without
	// revealing whether that KB exists.
	_, err = resolver.Resolve(ctx, []string{"foreign-private"})
	require.ErrorIs(t, err, types.ErrLegacySourceRestricted)

	// Unknown storage failures still abort the whole resolution.
	store.errs["broken"] = errors.New("driver unavailable")
	directory.candidates = append(directory.candidates, PortalKBDescriptor{
		TenantID: 99, ID: "broken", Name: "Broken", SpaceName: "Space", Type: "document",
	})
	_, err = resolver.Resolve(ctx, nil)
	require.Error(t, err)
	require.NotErrorIs(t, err, types.ErrLegacySourceRestricted)
}
