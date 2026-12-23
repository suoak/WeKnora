package service

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type webDocIntegrationMembers struct{ db *gorm.DB }

func (m webDocIntegrationMembers) GetMembership(
	ctx context.Context,
	user string,
	tenant uint64,
) (*types.TenantMember, error) {
	var row types.TenantMember
	err := m.db.WithContext(ctx).
		Where("user_id=? AND tenant_id=? AND deleted_at IS NULL", user, tenant).
		Take(&row).
		Error
	return &row, err
}

func (m webDocIntegrationMembers) ListByUser(ctx context.Context, user string) ([]*types.TenantMember, error) {
	var rows []*types.TenantMember
	err := m.db.WithContext(ctx).Where("user_id=? AND deleted_at IS NULL", user).Find(&rows).Error
	return rows, err
}

type (
	webDocIntegrationTenants struct{ db *gorm.DB }
	webDocIntegrationUsers   struct{ db *gorm.DB }
)

func (m webDocIntegrationUsers) GetUserByID(ctx context.Context, id string) (*types.User, error) {
	var row types.User
	err := m.db.WithContext(ctx).Where("id=?", id).Take(&row).Error
	return &row, err
}

func (m webDocIntegrationTenants) GetTenantsByIDs(ctx context.Context, ids []uint64) (map[uint64]*types.Tenant, error) {
	var rows []*types.Tenant
	err := m.db.WithContext(ctx).Where("id IN ?", ids).Find(&rows).Error
	result := map[uint64]*types.Tenant{}
	for _, row := range rows {
		result[row.ID] = row
	}
	return result, err
}

type webDocIntegrationKBs struct {
	interfaces.KnowledgeBaseService
	repo interfaces.KnowledgeBaseRepository
}

func (s webDocIntegrationKBs) GetRepository() interfaces.KnowledgeBaseRepository { return s.repo }

type webDocIntegrationKnowledge struct {
	interfaces.KnowledgeService
	rows interfaces.KnowledgeRepository
}

func (s webDocIntegrationKnowledge) GetKnowledgeByIDOnly(ctx context.Context, id string) (*types.Knowledge, error) {
	return s.rows.GetKnowledgeByIDOnly(ctx, id)
}

type webDocIntegrationShares struct{ interfaces.KBShareService }

func (webDocIntegrationShares) ListSharedKnowledgeBases(
	context.Context,
	uint64,
	types.TenantRole,
) ([]*types.SharedKnowledgeBaseInfo, error) {
	return nil, nil
}

func TestWebDocumentProductionAdaptersUnionDedupePreviewAndLiveRevocation(t *testing.T) {
	f := fixture.New(t)
	f.Portal(t)
	rows := repository.NewKnowledgeRepository(f.DB)
	users := webDocIntegrationUsers{f.DB}
	ws := access.NewWebWorkspaceAccessResolver(users, webDocIntegrationMembers{f.DB}, webDocIntegrationTenants{f.DB})
	a := &webDocumentAdapters{
		workspaces: ws, store: f.Store,
		kbs:       webDocIntegrationKBs{repo: repository.NewKnowledgeBaseRepository(f.DB)},
		knowledge: webDocIntegrationKnowledge{rows: rows}, rows: rows, chunks: repository.NewChunkRepository(f.DB),
		shares: webDocIntegrationShares{},
	}
	a.public = &access.WebPortalPublicResolver{
		Enabled: true, Directory: f.Store, Store: f.Store, Users: users,
		Employees: &repository.KnowHubWebUserEmployeeVerifier{DB: f.DB},
	}
	s := &WebDocumentSearchService{resolve: a.resolve, preview: a.previewDocument}
	ctx := fixture.Web("A", 1)
	// No target membership is required for Portal; add another real member
	// workspace afterwards and prove overlapping grants do not duplicate docs.
	request := WebDocumentSearchRequest{Query: fixture.PublicText, Scope: "all", Limit: 50}
	result, err := s.Search(ctx, request)
	require.NoError(t, err)
	require.NotEmpty(t, result.Documents)
	require.Contains(t, result.Meta.Reasons, "body_unavailable", "no registry/index cannot masquerade as complete")
	seen := map[string]bool{}
	for _, hit := range result.Documents {
		require.False(t, seen[hit.DocumentID])
		seen[hit.DocumentID] = true
		require.NotContains(t, hit.Title, fixture.Canary)
	}
	require.True(t, seen["public-doc"])
	require.NoError(t, f.DB.Exec(
		"INSERT INTO tenant_members(user_id,tenant_id,role,status) VALUES('A',99,'viewer','active')").Error)
	targets, _, err := a.resolve(ctx, request)
	require.NoError(t, err)
	owners := map[string]bool{}
	overlap := false
	for _, target := range targets {
		require.False(t, owners[target.id], "one scheduled target per actual owner/KB")
		owners[target.id] = true
		if target.grant.Descriptor().ID == "public-kb" {
			require.GreaterOrEqual(t, len(target.alternatives), 2)
			overlap = true
		}
	}
	require.True(t, overlap)
	result, err = s.Search(ctx, request)
	require.NoError(t, err)
	count := 0
	for _, hit := range result.Documents {
		if hit.DocumentID == "public-doc" {
			count++
		}
	}
	require.Equal(t, 1, count)
	preview, err := s.Preview(ctx, "public-doc")
	require.NoError(t, err)
	require.NotEmpty(t, preview.Chunks)
	_, err = s.PreviewAt(ctx, "public-doc", "public-two-chunk")
	require.ErrorIs(t, err, access.ErrForbidden, "an unrelated document locator is never body authority")
	for _, hit := range preview.Chunks {
		require.NotContains(t, hit.Snippet, fixture.Canary)
	}
	_, err = s.Search(
		ctx,
		WebDocumentSearchRequest{Query: fixture.PublicText, Scope: "current_kb", KBID: "denied", Limit: 10},
	)
	require.ErrorIs(t, err, access.ErrForbidden)
	require.NoError(t, f.DB.Exec("UPDATE users SET is_active=false WHERE id='A'").Error)
	_, err = s.Preview(ctx, "public-doc")
	require.Error(t, err)
}

func TestWebDocumentMemberAndSharedParsedContextsDenyInheritedRawFile(t *testing.T) {
	f := fixture.New(t)
	f.Portal(t)
	rows := repository.NewKnowledgeRepository(f.DB)
	require.NoError(t, f.DB.Exec(
		"INSERT INTO tenant_members(user_id,tenant_id,role,status) VALUES('A',99,'viewer','active')").Error)
	require.NoError(t, f.DB.Exec("UPDATE tenant_members SET role='admin' WHERE user_id='B'").Error)
	require.NoError(t, f.DB.Create(&types.Organization{
		ID: "web-text-org", Name: "Synthetic", OwnerID: "B", OwnerTenantID: 99,
	}).Error)
	for _, row := range []types.OrganizationTenantMember{
		{ID: "source", OrganizationID: "web-text-org", TenantID: 99, Role: types.OrgRoleAdmin},
		{ID: "recipient", OrganizationID: "web-text-org", TenantID: 1, Role: types.OrgRoleViewer},
	} {
		require.NoError(t, f.DB.Create(&row).Error)
	}
	require.NoError(t, f.DB.Create(&types.KnowledgeBaseShare{
		ID: "web-text-share", KnowledgeBaseID: "public-kb", OrganizationID: "web-text-org",
		SharedByUserID: "B", SourceTenantID: 99, Permission: types.OrgRoleViewer,
	}).Error)
	ctx := fixture.Web("A", 1)
	resolver := access.NewWebWorkspaceAccessResolver(webDocIntegrationUsers{f.DB},
		webDocIntegrationMembers{f.DB}, webDocIntegrationTenants{f.DB})
	ws, err := resolver.Resolve(ctx, &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces})
	require.NoError(t, err)
	lookup := f.Store.WebMemberPolicyLookup(ws, 99)
	kb, err := lookup.GetKnowledgeBaseByIDOnly(ctx, "public-kb")
	require.NoError(t, err)
	scope, err := access.NewWebKnowledgeReadScope(ctx, ws, []*types.KnowledgeBase{kb}, lookup, nil, rows)
	require.NoError(t, err)
	member, err := access.NewWebMemberTextTarget(ctx, scope, kb, f.Store)
	require.NoError(t, err)
	shares := NewKBShareService(repository.NewKBShareRepository(f.DB), repository.NewOrganizationRepository(f.DB),
		repository.NewKnowledgeBaseRepository(f.DB), rows, repository.NewChunkRepository(f.DB), nil)
	grant, err := access.ResolveWebSharedRead(ctx, ws, 1, kb, f.Store.WebSharedPolicyLookup(), shares, nil)
	require.NoError(t, err)
	shared, err := grant.TextTarget(ctx, f.Store)
	require.NoError(t, err)
	publicResolver := &access.WebPortalPublicResolver{
		Enabled: true, Directory: f.Store, Store: f.Store,
		Users: webDocIntegrationUsers{f.DB}, Employees: &repository.KnowHubWebUserEmployeeVerifier{DB: f.DB},
	}
	publicGrant, err := publicResolver.ResolveKnowledgeBase(ctx, "public-kb")
	require.NoError(t, err)
	for _, target := range []*access.WebTextTarget{member, shared, publicGrant.TextTarget()} {
		read, err := target.ParsedDocumentContext(ctx, "public-doc")
		require.NoError(t, err)
		row, err := rows.GetKnowledgeByIDOnly(read, "public-doc")
		require.NoError(t, err)
		require.Equal(t, "public-doc", row.ID)
		require.Equal(t, types.CallerFromContext(ctx), types.CallerFromContext(read))
		require.Nil(t, read.Value(types.KBGrantsContextKey))
		search, err := target.Context(ctx)
		require.NoError(t, err)
		for _, textContext := range []context.Context{read, search} {
			for _, enabled := range []bool{false, true} {
				service := &knowledgeService{documentACL: NewDocumentReadPolicy(enabled, nil)}
				for _, id := range []string{"public-doc", "denied-doc", "unpublished-sibling"} {
					inherited := context.WithValue(textContext, exactPublishedFileKey{}, &exactPublishedFileSnapshot{
						knowledge: id, filename: "secret.docx", data: []byte("raw secret"),
					})
					file, _, err := service.GetKnowledgeFile(inherited, id)
					require.ErrorIs(t, err, types.ErrExactDocumentScope)
					require.Nil(t, file)
				}
			}
		}
	}
}
