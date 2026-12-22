package service

import (
	"fmt"
	"testing"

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
