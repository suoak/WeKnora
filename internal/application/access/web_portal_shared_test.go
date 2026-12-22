package access

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type boundWebSharedLookup struct {
	webKBLookup
	store DocumentPolicyStore
}

func (b boundWebSharedLookup) WebPolicyStore() DocumentPolicyStore { return b.store }
func (b boundWebSharedLookup) CheckWebShareSource(context.Context, uint64, string, uint64) error {
	return nil
}

func TestWebMemberTextTargetRejectsForgedMetadataAndNonNativeInheritEngine(t *testing.T) {
	r, _, _, _ := newWebWorkspaceFixture()
	ctx := webUserContext("user-a", 1, types.TenantRoleAdmin)
	ws, err := r.Resolve(ctx, &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces})
	require.NoError(t, err)
	kb := &types.KnowledgeBase{ID: "member", TenantID: 2, Name: "Canonical", Type: "document"}
	store := &fakeWebPortalStore{snapshots: map[string]*types.EnterpriseReadSnapshot{
		kb.ID: makePublishedSnapshot("user-a", 2, kb.ID, "doc"),
	}}
	lookup := boundWebSharedLookup{webKBLookup{kb.ID: kb}, store}
	scope, err := NewWebKnowledgeReadScope(ctx, ws, []*types.KnowledgeBase{kb}, lookup, nil)
	require.NoError(t, err)
	for _, field := range []string{"name", "type", "model", "strategy"} {
		forged := *kb
		switch field {
		case "name":
			forged.Name = "forged"
		case "type":
			forged.Type = "faq"
		case "model":
			forged.EmbeddingModelID = "foreign-model"
		case "strategy":
			forged.IndexingStrategy = types.DefaultIndexingStrategy()
		}
		_, err := NewWebMemberTextTarget(ctx, scope, &forged, store)
		require.ErrorIs(t, err, ErrForbidden, field)
	}
	target, err := NewWebMemberTextTarget(ctx, scope, kb, store)
	require.NoError(t, err)
	read, err := target.Context(ctx)
	require.NoError(t, err)
	params := types.RetrieveParams{KnowledgeBaseIDs: []string{kb.ID}, KnowledgeIDs: []string{"doc"}, TopK: 4}
	for _, engine := range []types.RetrieverEngineType{types.SQLiteRetrieverEngineType, "unsupported"} {
		_, err := GuardDocumentRetrieval(read, engine, params)
		require.ErrorIs(t, err, ErrDocumentFilterDenied, "inherit mode is not a non-native fallback")
	}
	_, err = GuardDocumentRetrieval(read, types.PostgresRetrieverEngineType, params)
	require.ErrorIs(t, err, ErrDocumentFilterDenied, "a PG engine name alone is not a native binding")
	forgedProfile := context.WithValue(read, webTextCanonicalKey{}, &WebTextCanonicalProfile{})
	_, err = GuardDocumentRetrieval(forgedProfile, types.PostgresRetrieverEngineType, params)
	require.ErrorIs(t, err, ErrDocumentFilterDenied)
}

func TestWebSharedGrantUsesActualRecipientWithoutChangingCaller(t *testing.T) {
	for _, change := range []string{
		"valid", "recipient_removed", "recipient_role", "share_revoked",
		"private_owner", "document_denied", "keyed", "foreign_execution",
	} {
		t.Run(change, func(t *testing.T) {
			r, _, members, _ := newWebWorkspaceFixture()
			members.members["user-a"] = members.members["user-a"][:2]
			ctx := webUserContext("user-a", 1, types.TenantRoleAdmin)
			ws, err := r.Resolve(ctx, &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces})
			require.NoError(t, err)
			kb := &types.KnowledgeBase{ID: "shared-c", TenantID: 3, Type: "document"}
			store := &fakeWebPortalStore{snapshots: map[string]*types.EnterpriseReadSnapshot{
				kb.ID: makePublishedSnapshot("user-a", 3, kb.ID, "allowed"),
			}}
			lookup := boundWebSharedLookup{webKBLookup{kb.ID: kb}, store}
			shared := true
			shares := permissionLookupFunc(func(current context.Context, id string, tenant uint64,
				role types.TenantRole,
			) (types.OrgMemberRole, bool, error) {
				require.Equal(t, types.CallerFromContext(ctx), types.CallerFromContext(current))
				return types.OrgRoleViewer, shared && id == kb.ID && tenant == 2 &&
					role == types.TenantRoleContributor, nil
			})
			policy := &webTestPolicy{
				selection: WebDocumentSelection{Mode: WebDocumentsSelected, IDs: []string{"allowed"}},
			}
			grant, err := ResolveWebSharedRead(ctx, ws, 2, kb, lookup, shares, policy)
			require.NoError(t, err)
			_, err = ResolveWebSharedRead(ctx, ws, 4, kb, lookup, shares, policy)
			require.ErrorIs(t, err, ErrForbidden)
			target, err := grant.TextTarget(ctx, store)
			require.NoError(t, err)
			_, err = grant.TextTarget(ctx, &fakeWebPortalStore{})
			require.ErrorIs(t, err, ErrForbidden, "a copied identity cannot select a different policy namespace")
			read, err := target.Context(ctx)
			require.NoError(t, err)
			require.Equal(t, types.CallerFromContext(ctx), types.CallerFromContext(read))
			require.Nil(t, read.Value(types.KBGrantsContextKey))
			owner, canonical := PortalRetrievalTenant(read)
			require.True(t, canonical)
			require.Equal(t, uint64(3), owner)
			require.False(t, PortalRetrievalPublic(read))
			require.False(t, PortalRetrievalPublishedDefaults(read))
			require.False(t, ws.AllowsTenant(3))
			_, _, err = GuardDocumentReadQuery(read, 3, "unrelated-c")
			require.ErrorIs(t, err, ErrForbidden)
			_, err = GuardDocumentRetrieval(read, types.PostgresRetrieverEngineType, types.RetrieveParams{
				KnowledgeBaseIDs: []string{kb.ID}, KnowledgeIDs: []string{"foreign"}, TopK: 10,
			})
			require.ErrorIs(t, err, ErrDocumentFilterDenied)
			switch change {
			case "recipient_removed":
				members.members["user-a"][1].Status = "disabled"
			case "recipient_role":
				members.members["user-a"][1].Role = types.TenantRoleViewer
			case "share_revoked":
				shared = false
			case "private_owner":
				kb.PrivateOwnerID = "foreign"
			case "document_denied":
				policy.selection = WebDocumentSelection{Mode: WebDocumentsNone}
			case "keyed":
				read = types.WithTenantAPIKeyScope(read, types.TenantAPIKeyScope{KeyID: 1})
			case "foreign_execution":
				read = types.WithExecutionTenant(read, 4)
			}
			ids, strict, err := GuardDocumentReadQuery(read, 3, kb.ID)
			if change != "valid" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.True(t, strict)
			require.Equal(t, []string{"allowed"}, ids)
			read, err = BindWebTextCanonicalProfile(read, store.WebTextReadNamespace())
			require.NoError(t, err)
			params, err := GuardDocumentRetrieval(read, types.PostgresRetrieverEngineType, types.RetrieveParams{
				KnowledgeBaseIDs: []string{kb.ID}, KnowledgeIDs: []string{"allowed"}, TopK: 10,
			})
			require.NoError(t, err)
			require.Equal(t, []string{"allowed"}, params.KnowledgeIDs)
			_, err = target.ParsedDocumentContext(ctx, "foreign")
			require.ErrorIs(t, err, ErrForbidden)
		})
	}
}
