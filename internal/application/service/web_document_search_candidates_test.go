package service

import (
	"fmt"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestWebDocumentPublicCandidateBoundaryFiltersBeforeCap(t *testing.T) {
	f := fixture.New(t)
	f.Portal(t)
	require.NoError(t, f.DB.Exec("UPDATE tenant_portal_configs SET status='draft' WHERE tenant_id=1").Error)
	require.NoError(t, f.DB.Exec("INSERT INTO feishu_private_kbs(kb_id,owner_id) VALUES('private-kb','B')").Error)
	ctx := fixture.Web("A", 1)
	// The unpublished tenant must not consume the published candidate budget.
	for i := range 140 {
		require.NoError(t, f.DB.Create(&types.KnowledgeBase{
			ID: fmt.Sprintf("unpublished-%03d", i), TenantID: 1, Name: "private metadata", Type: "document",
		}).Error)
	}
	rows, capped, err := f.Store.ListWebPortalCandidates(ctx, nil, 128)
	require.NoError(t, err)
	require.False(t, capped)
	for _, row := range rows {
		require.Equal(t, uint64(99), row.TenantID)
		require.NotEqual(t, "private-kb", row.ID)
	}
	for i := range 129 {
		require.NoError(t, f.DB.Create(&types.KnowledgeBase{
			ID: fmt.Sprintf("published-%03d", i), TenantID: 99, Name: "internal candidate", Type: "document",
		}).Error)
	}
	rows, capped, err = f.Store.ListWebPortalCandidates(ctx, nil, 128)
	require.NoError(t, err)
	require.True(t, capped)
	require.Len(t, rows, 128)
	rows, capped, err = f.Store.ListWebPortalCandidates(ctx, []string{"public-kb"}, 128)
	require.NoError(t, err)
	require.False(t, capped)
	require.Len(t, rows, 1)
	require.Equal(t, "public-kb", rows[0].ID)
	rows, _, err = f.Store.ListWebPortalCandidates(ctx, []string{}, 128)
	require.NoError(t, err)
	require.Empty(t, rows)
	// Original MCP candidate enumeration deliberately retains its old semantics.
	original, err := f.Store.ListPortalMCPCandidates(ctx)
	require.NoError(t, err)
	require.Greater(t, len(original), len(rows)+140)
}

func TestWebDocumentSharedIdentityCatalogSurvivesHeldAndPrivateSiblings(t *testing.T) {
	f, a, _ := newWebClockFixture(t)
	types.EnableLegacyReadGuards(f.DB)
	ctx := fixture.Web("A", 1)
	require.NoError(t, f.DB.Create(&types.KnowledgeBase{
		ID: "candidate-held-kb", TenantID: 99,
		Name: "Held sibling", Type: "document", CreatorID: "B",
	}).Error)
	require.NoError(t, f.DB.Exec("UPDATE tenant_members SET role='owner' WHERE user_id='B' AND tenant_id=99").Error)
	require.NoError(t, f.DB.Create(&types.Organization{
		ID: "candidate-org", Name: "Synthetic", OwnerID: "B", OwnerTenantID: 99,
	}).Error)
	for _, member := range []types.OrganizationTenantMember{
		{ID: "candidate-src", OrganizationID: "candidate-org", TenantID: 99, Role: types.OrgRoleAdmin},
		{ID: "candidate-dst", OrganizationID: "candidate-org", TenantID: 1, Role: types.OrgRoleViewer},
	} {
		require.NoError(t, f.DB.Create(&member).Error)
	}
	for _, kb := range []string{"public-kb", "candidate-held-kb", "private-kb"} {
		require.NoError(t, f.DB.Create(&types.KnowledgeBaseShare{
			ID: "candidate-" + kb, KnowledgeBaseID: kb, OrganizationID: "candidate-org",
			SourceTenantID: 99, SharedByUserID: "B", Permission: types.OrgRoleViewer,
		}).Error)
	}
	require.NoError(t, f.DB.Exec("INSERT INTO feishu_private_kbs(kb_id,owner_id) VALUES('private-kb','B')").Error)
	require.NoError(t, f.DB.Create(&types.DataSource{
		ID: "candidate-held", TenantID: 99, KnowledgeBaseID: "candidate-held-kb", Type: "feishu_drive",
		Status: "error", LegacyAccessState: "hold", Config: types.JSON(`{}`),
	}).Error)
	shares := NewKBShareService(repository.NewKBShareRepository(f.DB), repository.NewOrganizationRepository(f.DB),
		repository.NewKnowledgeBaseRepository(f.DB), a.rows, a.chunks, nil)
	a.shares = shares
	ws, err := a.workspaces.Resolve(ctx, &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces})
	require.NoError(t, err)
	rows, capped, err := f.Store.ListWebSharedCandidates(ctx, ws, 1, "", 128)
	require.NoError(t, err)
	require.False(t, capped)
	ids := []string{}
	for _, row := range rows {
		ids = append(ids, row.ID)
		require.Empty(t, row.Name, "identity discovery does not preload canonical/source metadata")
	}
	require.ElementsMatch(t, []string{"public-kb", "candidate-held-kb"}, ids)
	targets, reasons, err := a.resolve(ctx, WebDocumentSearchRequest{Scope: "all"})
	require.NoError(t, err)
	require.NotContains(t, reasons, "share_catalog_unavailable")
	found := false
	for _, target := range targets {
		if target.grant.Descriptor().ID == "public-kb" {
			found = true
		}
		require.NotEqual(t, "private-kb", target.grant.Descriptor().ID)
	}
	require.True(t, found, "a denied sibling cannot erase a healthy independently admitted share")
	_, _, err = f.Store.ListWebSharedCandidates(ctx, ws, 12345, "", 128)
	require.ErrorIs(t, err, access.ErrForbidden)
	require.NoError(t, f.DB.Exec("UPDATE users SET is_active=false WHERE id='B'").Error)
	rows, _, err = f.Store.ListWebSharedCandidates(ctx, ws, 1, "", 128)
	require.NoError(t, err)
	require.Empty(t, rows, "a source owner account revocation removes discovery candidates")
}
