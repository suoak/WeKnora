package access

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestWebPortalParsedBindingExactIdentityAndLiveAuthority(t *testing.T) {
	r, _, store, users, employees := newWebPortalFixture()
	ctx := makeKeylessWebContext("alice", 10, types.TenantRoleViewer)
	g, err := r.ResolveKnowledgeBase(ctx, "kb-pub")
	require.NoError(t, err)
	read, err := g.ParsedDocumentContext(ctx, "doc-pub-1")
	require.NoError(t, err)
	present, err := CheckWebPortalParsedDocument(read, 20, "kb-pub", "doc-pub-1")
	require.True(t, present)
	require.NoError(t, err)
	_, err = (&WebPortalReadGrant{}).ParsedDocumentContext(ctx, "doc-pub-1")
	require.ErrorIs(t, err, ErrForbidden)
	var empty *WebPortalReadGrant
	_, err = empty.ParsedDocumentContext(ctx, "doc-pub-1")
	require.ErrorIs(t, err, ErrForbidden)
	for _, bound := range []struct {
		tenant  uint64
		kb, doc string
	}{
		{20, "kb-pub", "doc-pub-2"}, {21, "kb-pub", "doc-pub-1"}, {20, "other", "doc-pub-1"},
	} {
		present, err = CheckWebPortalParsedDocument(read, bound.tenant, bound.kb, bound.doc)
		require.True(t, present)
		require.ErrorIs(t, err, ErrForbidden)
	}
	for _, altered := range []context.Context{
		types.WithExecutionTenant(read, 10),
		types.WithPrincipal(read, types.Principal{Type: types.PrincipalWebUser, ID: "bob"}),
		types.WithCaller(read, types.Caller{UserID: "alice", TenantID: 20, Role: types.TenantRoleAdmin}),
		types.WithTenantAPIKeyScope(read, types.TenantAPIKeyScope{ScopeType: types.APIKeyScopeUserMCP, KeyID: 1}),
		context.WithValue(read, portalWikiOperationKey{}, true),
	} {
		present, err = CheckWebPortalParsedDocument(altered, 20, "kb-pub", "doc-pub-1")
		require.True(t, present)
		require.Error(t, err)
	}
	for _, revoke := range []func(){
		func() { store.snapshots["kb-pub"].Documents[0].CurrentVersion = "changed" },
		func() { employees.allowed["alice"] = false },
		func() { users.users["alice"].IsActive = false },
	} {
		revoke()
		_, err = CheckWebPortalParsedDocument(read, 20, "kb-pub", "doc-pub-1")
		require.Error(t, err)
	}
	// No marker and a forged marker are different; forged markers fail closed.
	present, err = CheckWebPortalParsedDocument(ctx, 20, "kb-pub", "doc-pub-1")
	require.False(t, present)
	require.NoError(t, err)
	present, err = CheckWebPortalParsedDocument(
		context.WithValue(ctx, webPortalParsedKey{}, true),
		20,
		"kb-pub",
		"doc-pub-1",
	)
	require.True(t, present)
	require.ErrorIs(t, err, ErrForbidden)
}
