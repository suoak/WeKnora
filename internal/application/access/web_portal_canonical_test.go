package access

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type namespaceWebTextStore struct {
	*fakeWebPortalStore
	namespace any
}

func (s *namespaceWebTextStore) WebTextReadNamespace() any { return s.namespace }

func TestWebCanonicalProfileSealedNamespaceAndLiveGrant(t *testing.T) {
	r, _, members, _ := newWebWorkspaceFixture()
	members.members["user-a"] = members.members["user-a"][:2]
	ctx := webUserContext("user-a", 1, types.TenantRoleAdmin)
	ws, err := r.Resolve(ctx, &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces})
	require.NoError(t, err)
	kb := &types.KnowledgeBase{ID: "shared", TenantID: 3, Type: "document"}
	namespace := &struct{ ID int }{1}
	store := &namespaceWebTextStore{fakeWebPortalStore: &fakeWebPortalStore{
		snapshots: map[string]*types.EnterpriseReadSnapshot{kb.ID: makePublishedSnapshot("user-a", 3, kb.ID, "doc")},
	}, namespace: namespace}
	shared := true
	shares := permissionLookupFunc(
		func(context.Context, string, uint64, types.TenantRole) (types.OrgMemberRole, bool, error) {
			return types.OrgRoleViewer, shared, nil
		},
	)
	grant, err := ResolveWebSharedRead(ctx, ws, 2, kb, boundWebSharedLookup{webKBLookup{kb.ID: kb}, store}, shares, nil)
	require.NoError(t, err)
	target, err := grant.TextTarget(ctx, store)
	require.NoError(t, err)
	read, err := target.Context(ctx)
	require.NoError(t, err)
	_, err = WebTextCanonicalProfileFromContext(read)
	require.ErrorIs(
		t,
		err,
		ErrDocumentFilterDenied,
		"a native profile cannot be inferred from filenames or a target alone",
	)
	_, err = BindWebTextCanonicalProfile(read, &struct{ ID int }{2})
	require.ErrorIs(t, err, ErrDocumentFilterDenied)
	bound, err := BindWebTextCanonicalProfile(read, namespace)
	require.NoError(t, err)
	profile, err := WebTextCanonicalProfileFromContext(bound)
	require.NoError(t, err)
	require.NotNil(t, profile)
	for _, bad := range []context.Context{
		context.WithValue(bound, webTextCanonicalKey{}, &WebTextCanonicalProfile{}),
		context.WithValue(bound, webTextTargetKey{}, &WebTextTarget{}),
		types.WithExecutionTenant(bound, 99),
		types.WithTenantAPIKeyScope(bound, types.TenantAPIKeyScope{KeyID: 1}),
	} {
		_, err := WebTextCanonicalProfileFromContext(bad)
		require.Error(t, err)
	}
	shared = false
	_, err = WebTextCanonicalProfileFromContext(bound)
	require.Error(t, err)
	shared = true
	store.namespace = map[string]string{"forged": "namespace"}
	_, err = WebTextCanonicalProfileFromContext(bound)
	require.ErrorIs(t, err, ErrDocumentFilterDenied)

	public, _, _, _, _ := newWebPortalFixture()
	publicCtx := makeKeylessWebContext("alice", 10, types.TenantRoleViewer)
	publicGrant, err := public.ResolveKnowledgeBase(publicCtx, "kb-pub")
	require.NoError(t, err)
	publicRead, err := publicGrant.SearchContext(publicCtx)
	require.NoError(t, err)
	publicRead, err = BindWebTextCanonicalProfile(publicRead, namespace)
	require.NoError(t, err)
	profile, err = WebTextCanonicalProfileFromContext(publicRead)
	require.NoError(t, err)
	require.Nil(t, profile)
}
