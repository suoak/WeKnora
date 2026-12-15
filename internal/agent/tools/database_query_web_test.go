package tools

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type webSQLFixture struct {
	db        *gorm.DB
	user      *types.User
	revoked   bool
	selection access.WebDocumentSelection
}

func (f *webSQLFixture) GetUserByID(context.Context, string) (*types.User, error) { return f.user, nil }
func (f *webSQLFixture) GetMembership(_ context.Context, user string, tenant uint64) (*types.TenantMember, error) {
	if tenant < 1 || tenant > 2 || tenant == 2 && f.revoked {
		return nil, nil
	}
	return &types.TenantMember{
		UserID: user, TenantID: tenant, Role: types.TenantRoleViewer,
		Status: types.TenantMemberStatusActive,
	}, nil
}

func (f *webSQLFixture) ListByUser(ctx context.Context, user string) ([]*types.TenantMember, error) {
	var out []*types.TenantMember
	for _, tenant := range []uint64{1, 2} {
		row, _ := f.GetMembership(ctx, user, tenant)
		if row != nil {
			out = append(out, row)
		}
	}
	return out, nil
}

func (*webSQLFixture) GetTenantsByIDs(_ context.Context, ids []uint64) (map[uint64]*types.Tenant, error) {
	out := map[uint64]*types.Tenant{}
	for _, id := range ids {
		out[id] = &types.Tenant{ID: id, Status: "active"}
	}
	return out, nil
}

func (f *webSQLFixture) GetKnowledgeBaseByIDOnly(ctx context.Context, id string) (*types.KnowledgeBase, error) {
	var kb types.KnowledgeBase
	err := f.db.WithContext(ctx).First(&kb, "id=?", id).Error
	return &kb, err
}

func (f *webSQLFixture) GetKnowledgeByIDOnly(ctx context.Context, id string) (*types.Knowledge, error) {
	var document types.Knowledge
	err := f.db.WithContext(ctx).First(&document, "id=?", id).Error
	return &document, err
}

func (*webSQLFixture) CheckKnowledgeBaseRead(context.Context, types.Caller, *types.KnowledgeBase) error {
	return nil
}

func (f *webSQLFixture) ResolveDocuments(_ context.Context, _ types.Caller,
	kb *types.KnowledgeBase,
) (access.WebDocumentSelection, error) {
	if kb.ID == "b" {
		return f.selection, nil
	}
	return access.WebDocumentSelection{Mode: access.WebDocumentsInherit}, nil
}

func TestWebDatabaseQueryUsesActualOwnersAndDocumentACL(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	connection, err := db.DB()
	require.NoError(t, err)
	connection.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = connection.Close() })
	require.NoError(t, db.AutoMigrate(&types.KnowledgeBase{}, &types.Knowledge{}))
	f := &webSQLFixture{
		db: db, user: &types.User{ID: "sql-user", IsActive: true},
		selection: access.WebDocumentSelection{Mode: access.WebDocumentsSelected, IDs: []string{"b-allowed"}},
	}
	kbs := []*types.KnowledgeBase{{ID: "a", TenantID: 1}, {ID: "b", TenantID: 2}, {ID: "d", TenantID: 4}}
	for _, kb := range kbs {
		require.NoError(t, db.Create(kb).Error)
	}
	for _, document := range []*types.Knowledge{
		{ID: "a-allowed", TenantID: 1, KnowledgeBaseID: "a", Title: "allowed A"},
		{ID: "b-allowed", TenantID: 2, KnowledgeBaseID: "b", Title: "allowed B"},
		{ID: "b-denied", TenantID: 2, KnowledgeBaseID: "b", Title: "restricted B secret"},
		{ID: "d-public", TenantID: 4, KnowledgeBaseID: "d", Title: "Portal D secret"},
	} {
		require.NoError(t, db.Create(document).Error)
	}
	ctx := types.WithCaller(context.Background(), types.Caller{
		UserID: f.user.ID, TenantID: 1, Role: types.TenantRoleViewer,
	})
	ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: f.user.ID})
	ctx = types.WithExecutionTenant(ctx, 1)
	ws, err := access.NewWebWorkspaceAccessResolver(f, f, f).Resolve(ctx,
		&types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces})
	require.NoError(t, err)
	scope, err := access.NewWebKnowledgeReadScope(ctx, ws, kbs[:2], f, f, f)
	require.NoError(t, err)
	ctx, err = scope.Context(ctx)
	require.NoError(t, err)
	history := NewSearchConversationsTool(nil, f.user.ID, "current")
	historyResult, err := history.Execute(ctx, []byte(`{"query":"secret"}`))
	require.NoError(t, err)
	require.False(t, historyResult.Success)
	require.NotContains(t, historyResult.Output, "secret")
	require.Contains(t, historyResult.Error, "sources cannot be verified")
	tool := NewDatabaseQueryTool(db, types.SearchTargets{
		{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "a", TenantID: 1},
		{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "b", TenantID: 2},
	})
	query := []byte(`{"sql":"SELECT id, title FROM knowledges ORDER BY id"}`)
	result, err := tool.Execute(ctx, query)
	require.NoError(t, err)
	require.True(t, result.Success)
	require.Contains(t, result.Output, "allowed A")
	require.Contains(t, result.Output, "allowed B")
	require.NotContains(t, result.Output, "secret")
	require.Equal(t, uint64(1), types.CallerFromContext(ctx).TenantID)
	forged := NewDatabaseQueryTool(db, types.SearchTargets{{
		Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "d", TenantID: 4,
	}})
	_, err = forged.Execute(ctx, query)
	require.ErrorIs(t, err, access.ErrForbidden)
	f.selection.IDs = nil
	emptyScope, err := access.NewWebKnowledgeReadScope(ctx, ws, kbs[1:2], f, f, f)
	require.NoError(t, err)
	emptyCtx, err := emptyScope.Context(ctx)
	require.NoError(t, err)
	result, err = NewDatabaseQueryTool(db, tool.searchTargets[1:]).Execute(emptyCtx, query)
	require.NoError(t, err)
	require.NotContains(t, result.Output, "allowed B")
	require.Empty(t, result.Data["workspace_results"])
	f.selection.IDs = []string{"b-allowed"}
	f.user.IsActive = false
	_, err = tool.Execute(ctx, query)
	require.ErrorIs(t, err, access.ErrForbidden)
	f.user.IsActive = true
	f.revoked = true
	_, err = tool.Execute(ctx, query)
	require.ErrorIs(t, err, access.ErrForbidden)
}
