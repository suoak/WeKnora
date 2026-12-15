package service

import (
	"context"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

// Anonymous /r/ redemption must reconstruct the persisted human principal and
// credential from the grant row. A PRIVATE KB owner with a Personal Key can read
// the bytes with no request identity; the private-KB guard sees the issued owner,
// not the anonymous requester.
func TestResourceGrantRevalidationReconstructsPrivateKBOwnerIdentity(t *testing.T) {
	f := newGrantAuthorityFixture(t)
	f.db = types.EnablePrivateKBGuards(f.db)
	require.NoError(t, f.db.Exec(`INSERT INTO feishu_private_kbs(kb_id,owner_id) VALUES(?,?)`,
		f.kbID, f.userID).Error)

	keyed := types.WithTenantAPIKeyScope(grantWebContext(f.userID, f.tenantID), types.TenantAPIKeyScope{
		KeyID: 1, ScopeType: types.APIKeyScopeUserMCP,
		Capabilities: types.StringArray{string(types.APIKeyCapabilityRetrieve)},
	})
	token := f.issue(t, keyed)

	var stored types.ResourceAccessGrant
	require.NoError(t, f.db.First(&stored).Error)
	require.EqualValues(t, 1, stored.CredentialKeyID)

	// Plain anonymous transport context, exactly what the browser sends.
	resource, err := f.catalog.ResolveAccessGrant(context.Background(), token)
	require.NoError(t, err)
	require.Equal(t, f.tenantID, resource.TenantID)

	// A requester-supplied context naming someone else must neither block a
	// legitimate persisted issuer nor authorize an unauthorized one.
	otherCtx := types.WithTenantAPIKeyScope(grantWebContext("B", f.tenantID), types.TenantAPIKeyScope{
		KeyID: 999, ScopeType: types.APIKeyScopeUserMCP,
		Capabilities: types.StringArray{string(types.APIKeyCapabilityRetrieve)},
	})
	resource, err = f.catalog.ResolveAccessGrant(otherCtx, token)
	require.NoError(t, err, "foreign request values must not block the legitimate persisted issuer")
	require.Equal(t, f.tenantID, resource.TenantID)

	// Revoking the persisted key retracts the anonymous link.
	require.NoError(t, f.db.Exec(`UPDATE tenant_api_keys SET revoked_at=CURRENT_TIMESTAMP WHERE id=1`).Error)
	_, err = f.catalog.ResolveAccessGrant(context.Background(), token)
	require.Error(t, err)

	// Restoring the key does not stand in for a revoked owner account.
	require.NoError(t, f.db.Exec(`UPDATE tenant_api_keys SET revoked_at=NULL WHERE id=1`).Error)
	require.NoError(t, f.db.Exec(`UPDATE users SET is_active=0 WHERE id=?`, f.userID).Error)
	_, err = f.catalog.ResolveAccessGrant(context.Background(), token)
	require.Error(t, err)
}

// A private KB owned by another user cannot be read or linked by a member who is
// not its owner, even with their own valid web identity or Personal Key.
func TestResourceGrantPrivateKBDeniesOtherOwner(t *testing.T) {
	f := newGrantAuthorityFixture(t)
	f.db = types.EnablePrivateKBGuards(f.db)
	require.NoError(t, f.db.Exec(`INSERT INTO feishu_private_kbs(kb_id,owner_id) VALUES(?,?)`,
		f.kbID, f.userID).Error)
	require.NoError(t, f.db.Exec(`INSERT INTO tenant_members(user_id,tenant_id,role,status)
VALUES('B',1,'viewer','active')`).Error)

	_, err := f.catalog.CreateAccessGrant(grantWebContext("B", f.tenantID), f.ref, time.Hour)
	require.ErrorIs(t, err, access.ErrForbidden)
	require.Zero(t, f.grantCount(t))

	// A link minted for the owner stops resolving when the persisted private
	// owner changes to someone else.
	token := f.issue(t, grantWebContext(f.userID, f.tenantID))
	require.NoError(t, f.db.Exec(`UPDATE feishu_private_kbs SET owner_id='B' WHERE kb_id=?`, f.kbID).Error)
	_, err = f.catalog.ResolveAccessGrant(context.Background(), token)
	require.Error(t, err)
}

// Redemption keeps the request cancellation signal and stops before expensive
// policy work when the download was aborted.
func TestResourceGrantRevalidationPreservesCancellation(t *testing.T) {
	f := newGrantAuthorityFixture(t)
	f.issue(t, grantWebContext(f.userID, f.tenantID))
	var stored types.ResourceAccessGrant
	require.NoError(t, f.db.First(&stored).Error)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := f.loader.RevalidateIssuedGrant(ctx, &stored)
	require.ErrorIs(t, err, context.Canceled)
}
