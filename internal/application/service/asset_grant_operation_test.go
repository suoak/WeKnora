package service

import (
	"context"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestResourceGrantOriginalDownloadUsesCurrentEditorPermission(t *testing.T) {
	f := newGrantAuthorityFixture(t)
	ctx := grantWebContext(f.userID, f.tenantID)
	imageToken := f.issue(t, ctx)
	resource, err := f.catalog.Resolve(ctx, f.ref)
	require.NoError(t, err)
	// Keep the derived-image relation too: it cannot downgrade the original.
	require.NoError(t, f.catalog.Bind(ctx, f.ref, types.ResourceOwnerKnowledge, f.docID,
		types.ResourceRelationSourceFile))
	_, err = f.catalog.ResolveAccessGrant(context.Background(), imageToken)
	require.Error(t, err, "a previously issued body-read link cannot serve original bytes")
	_, err = f.catalog.CreateAccessGrant(ctx, f.ref, time.Hour)
	require.Error(t, err, "viewer body access does not confer original-file download")
	require.NoError(t, f.db.Exec("UPDATE tenant_members SET role='contributor' WHERE user_id=? AND tenant_id=?",
		f.userID, f.tenantID).Error)
	token := f.issue(t, ctx)
	var grant types.ResourceAccessGrant
	require.NoError(t, f.db.Where("resource_id=? AND operation=?", resource.ID,
		string(types.ResourceDownload)).Take(&grant).Error)
	require.Equal(t, string(types.ResourceDownload), grant.AccessScope)
	_, err = f.catalog.ResolveAccessGrant(context.Background(), token)
	require.NoError(t, err)
	require.NoError(t, f.db.Exec("UPDATE tenant_members SET role='viewer' WHERE user_id=? AND tenant_id=?",
		f.userID, f.tenantID).Error)
	_, err = f.catalog.ResolveAccessGrant(context.Background(), token)
	require.Error(t, err, "live downgrade revokes the original-file capability")
}

func TestResourceGrantAttachmentUsesDownloadPermission(t *testing.T) {
	f := newGrantAuthorityFixture(t)
	ctx := grantWebContext(f.userID, f.tenantID)
	require.NoError(t, f.catalog.Bind(ctx, f.ref, types.ResourceOwnerKnowledge, f.docID,
		types.ResourceRelationAttachment))
	_, err := f.catalog.CreateAccessGrant(ctx, f.ref, time.Hour)
	require.Error(t, err)
}
