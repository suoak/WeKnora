package service

import (
	"context"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

func TestResourceGrantWebTemporaryOwnerUsesCurrentSessionPolicy(t *testing.T) {
	mutations := []string{
		"deleted", "member_revoked", "content_changed", "detached", "expired", "tenant_disabled", "tenant_deleted",
	}
	for _, mutation := range mutations {
		t.Run(mutation, func(t *testing.T) {
			f := newGrantAuthorityFixture(t)
			ctx := grantWebContext(f.userID, f.tenantID)
			session := &types.Session{TenantID: f.tenantID, UserID: f.userID}
			require.NoError(t, f.db.Create(session).Error)
			ref, err := f.catalog.Register(ctx, f.tenantID, "local://1/exports/temporary.md",
				interfaces.ResourceRegistration{Kind: "file", ContentHash: "temporary-hash"})
			require.NoError(t, err)
			document := &types.TemporaryDocument{
				ID: "grant-temporary", TenantID: f.tenantID,
				SessionID: session.ID, ResourceRef: ref, FileName: "temporary.md", FileType: "md",
				Status: types.TemporaryDocumentStatusReady, ExpiresAt: time.Now().Add(time.Hour),
			}
			require.NoError(t, f.db.Create(document).Error)
			require.NoError(t, f.catalog.Bind(ctx, ref, types.ResourceOwnerTemporaryDocument,
				document.ID, types.ResourceRelationAttachment))
			f.ref = ref
			require.NoError(t, f.db.Exec("INSERT INTO tenant_members(user_id,tenant_id,role,status) "+
				"VALUES('B',1,'viewer','active')").Error)
			_, err = f.catalog.CreateAccessGrant(grantWebContext("B", f.tenantID), ref, time.Hour)
			require.Error(t, err, "another active workspace member cannot mint a known temporary handle")
			token := f.issue(ctx, t)
			_, err = f.catalog.ResolveAccessGrant(context.Background(), token)
			require.NoError(t, err)
			switch mutation {
			case "deleted":
				require.NoError(t, f.db.Delete(document).Error)
			case "member_revoked":
				require.NoError(t, f.db.Exec(
					"UPDATE tenant_members SET status='inactive' WHERE user_id=? AND tenant_id=?",
					f.userID, f.tenantID).Error)
			case "content_changed":
				resource, resolveErr := f.catalog.Resolve(ctx, ref)
				require.NoError(t, resolveErr)
				require.NoError(t, f.db.Exec("UPDATE resources SET content_hash='changed' WHERE id=?",
					resource.ID).Error)
			case "detached":
				require.NoError(t, f.db.Model(document).Update("resource_ref", "resource://other").Error)
			case "expired":
				require.NoError(t, f.db.Model(document).Update("expires_at", time.Now().Add(-time.Minute)).Error)
			case "tenant_disabled":
				require.NoError(t, f.db.Exec("UPDATE tenants SET status='disabled' WHERE id=?", f.tenantID).Error)
			case "tenant_deleted":
				require.NoError(t, f.db.Exec("UPDATE tenants SET deleted_at=CURRENT_TIMESTAMP WHERE id=?",
					f.tenantID).Error)
			}
			_, err = f.catalog.ResolveAccessGrant(context.Background(), token)
			require.Error(t, err)
			_, err = f.catalog.CreateAccessGrant(ctx, ref, time.Hour)
			if mutation == "content_changed" {
				require.NoError(t, err, "current owner may obtain a new grant for the current content")
			} else {
				require.Error(t, err, "stale authenticated context must not mint a replacement capability")
			}
		})
	}
}
