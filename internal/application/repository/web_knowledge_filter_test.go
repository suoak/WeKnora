package repository

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type webFilterKBLookup struct {
	interfaces.KnowledgeBaseRepository
}

func (r webFilterKBLookup) GetKnowledgeBaseByIDOnly(ctx context.Context, id string) (*types.KnowledgeBase, error) {
	return r.GetKnowledgeBaseByID(ctx, id)
}

type webFilterPolicy struct{ selection access.WebDocumentSelection }

func (*webFilterPolicy) CheckKnowledgeBaseRead(context.Context, types.Caller, *types.KnowledgeBase) error {
	return nil
}

func (p *webFilterPolicy) ResolveDocuments(context.Context, types.Caller,
	*types.KnowledgeBase,
) (access.WebDocumentSelection, error) {
	return p.selection, nil
}

func TestWebKnowledgeDocumentPreFilter(t *testing.T) {
	userStatusBackends(t, func(t *testing.T, db *gorm.DB) {
		require.NoError(t, db.AutoMigrate(
			&types.Tenant{}, &types.TenantMember{}, &types.KnowledgeBase{}, &types.Knowledge{}, &types.Chunk{},
		))
		ctx := context.Background()
		users := NewUserRepository(db)
		members := NewTenantMemberRepository(db)
		tenants := NewTenantRepository(db)
		kbRepo := NewKnowledgeBaseRepository(db)
		documents := NewKnowledgeRepository(db)
		user := &types.User{
			ID: "scope-doc-user", Username: "scope-doc-user",
			Email: "scope-doc@example.invalid", PasswordHash: "not-a-login", IsActive: true,
		}
		require.NoError(t, users.CreateUser(ctx, user))
		for _, tenant := range []uint64{1, 2} {
			require.NoError(t, tenants.CreateTenant(ctx, &types.Tenant{
				ID: tenant, Name: "controlled-space", Status: "active",
			}))
			require.NoError(t, members.Create(ctx, &types.TenantMember{
				UserID: user.ID, TenantID: tenant, Role: types.TenantRoleViewer,
			}))
		}
		kb := &types.KnowledgeBase{ID: "scope-kb", Name: "controlled-kb", TenantID: 2}
		require.NoError(t, db.Create(kb).Error)
		for _, id := range []string{"allowed-document", "denied-document"} {
			require.NoError(t, db.Create(&types.Knowledge{
				ID: id, TenantID: 2, KnowledgeBaseID: kb.ID, Title: id,
				CustomMetadata: types.JSON("{}"), EnableStatus: "enabled",
				ParseStatus: types.ParseStatusCompleted,
			}).Error)
		}
		ctx = types.WithCaller(ctx, types.Caller{
			TenantID: 1, UserID: user.ID, Role: types.TenantRoleViewer,
		})
		ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: user.ID})
		resolver := access.NewWebWorkspaceAccessResolver(users, webWorkspaceMemberRepository{members}, tenants)
		ws, err := resolver.Resolve(ctx, &types.KnowledgeScope{
			Mode: types.KnowledgeScopeModeSelected, TenantIDs: []uint64{2},
		})
		require.NoError(t, err)
		policy := &webFilterPolicy{selection: access.WebDocumentSelection{
			Mode: access.WebDocumentsSelected, IDs: []string{"allowed-document"},
		}}
		scope, err := access.NewWebKnowledgeReadScope(ctx, ws, []*types.KnowledgeBase{kb},
			webFilterKBLookup{kbRepo}, policy, documents)
		require.NoError(t, err)
		ctx, err = scope.Context(ctx)
		require.NoError(t, err)
		ctx = types.WithExecutionTenant(ctx, 2)
		page := &types.Pagination{Page: 1, PageSize: 20}
		rows, total, err := documents.ListPagedKnowledgeByKnowledgeBaseID(
			ctx, 2, kb.ID, page, types.KnowledgeListFilter{},
		)
		require.NoError(t, err)
		require.EqualValues(t, 1, total)
		require.Len(t, rows, 1)
		require.Equal(t, "allowed-document", rows[0].ID)
		require.Equal(t, uint64(1), types.CallerFromContext(ctx).TenantID)
		chunks := NewChunkRepository(db)
		for i, document := range []string{"allowed-document", "denied-document"} {
			require.NoError(t, db.Create(&types.Chunk{
				ID: document + "-chunk", SeqID: int64(i + 1), TenantID: 2,
				KnowledgeID: document, KnowledgeBaseID: kb.ID, Content: document, IsEnabled: true,
			}).Error)
		}
		found, err := chunks.ListChunksByIDOnly(ctx, []string{"allowed-document-chunk", "denied-document-chunk"})
		require.NoError(t, err)
		require.Len(t, found, 1, "neighbor/parent hydration must apply document ACLs before loading bodies")
		require.Equal(t, "allowed-document-chunk", found[0].ID)
		require.NoError(t, scope.CheckSourceDocuments(ctx, kb.ID, []string{"allowed-document"}))
		require.ErrorIs(t, scope.CheckSourceDocuments(ctx, kb.ID,
			[]string{"allowed-document", "denied-document"}), access.ErrForbidden)
		require.ErrorIs(t, scope.CheckSourceDocuments(ctx, kb.ID, nil), access.ErrDocumentFilterDenied)
		update := db.Model(&types.Chunk{}).Where("id=?", "allowed-document-chunk").Update("is_enabled", false)
		require.NoError(t, update.Error)
		found, err = chunks.ListChunksByIDOnly(ctx, []string{"allowed-document-chunk"})
		require.NoError(t, err)
		require.Empty(t, found, "disabled chunks cannot return through neighbor expansion")

		// Removing the last allowed document is a SQL DENY_ALL condition.
		policy.selection.IDs = nil
		rows, total, err = documents.ListPagedKnowledgeByKnowledgeBaseID(
			ctx, 2, kb.ID, page, types.KnowledgeListFilter{},
		)
		require.NoError(t, err)
		require.Zero(t, total)
		require.Empty(t, rows)
		_, err = access.GuardDocumentRetrieval(ctx, types.PostgresRetrieverEngineType,
			types.RetrieveParams{KnowledgeBaseIDs: []string{kb.ID}, TopK: 10})
		require.ErrorIs(t, err, access.ErrDocumentFilterDenied)
	})
}
