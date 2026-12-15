package service

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

func apiGrantTestKey(t *testing.T, f *grantAuthorityFixture, id uint64) context.Context {
	t.Helper()
	tenantID := f.tenantID
	require.NoError(t, f.db.Create(&types.TenantAPIKey{
		ID: id, TenantID: &tenantID, ScopeType: types.APIKeyScopeTenant, Name: "API resource acceptance",
		KeyHash:      strings.Repeat("a", 63) + strconv.FormatUint(id%10, 10),
		Capabilities: types.StringArray{string(types.APIKeyCapabilityRetrieve), string(types.APIKeyCapabilityChat)},
	}).Error)
	ctx := types.WithCaller(context.Background(), types.Caller{
		TenantID: tenantID,
		UserID:   "system-" + strconv.FormatUint(tenantID, 10), Role: types.TenantRoleOwner,
	})
	ctx = types.WithPrincipal(ctx, types.Principal{
		Type: types.PrincipalAPITenant,
		ID:   strconv.FormatUint(tenantID, 10),
	})
	// Deliberately overstate the cached request: live rows must remain authoritative.
	ctx = types.WithTenantAPIKeyScope(ctx, types.TenantAPIKeyScope{
		KeyID: id, ScopeType: types.APIKeyScopeTenant, FullAccess: true,
	})
	return types.WithExecutionTenant(ctx, tenantID)
}

func TestResourceGrantAPICredentialRevalidatesCurrentPolicy(t *testing.T) {
	for _, change := range []string{
		"capability", "kb_scope", "revoked", "expired", "principal_mode", "document_policy",
	} {
		t.Run(change, func(t *testing.T) {
			f := newGrantAuthorityFixture(t)
			ctx := apiGrantTestKey(t, f, 102)
			token := f.issue(ctx, t)
			_, err := f.catalog.ResolveAccessGrant(context.Background(), token)
			require.NoError(t, err, "valid API reads must survive anonymous capability transport")
			switch change {
			case "capability":
				require.NoError(t, f.db.Exec(`UPDATE tenant_api_keys SET capabilities='[]' WHERE id=102`).Error)
			case "kb_scope":
				require.NoError(t, f.db.Exec(`UPDATE tenant_api_keys
SET knowledge_base_ids='["other-kb"]' WHERE id=102`).Error)
			case "revoked":
				require.NoError(t, f.db.Exec(`UPDATE tenant_api_keys
SET revoked_at=CURRENT_TIMESTAMP WHERE id=102`).Error)
			case "expired":
				require.NoError(t, f.db.Model(&types.TenantAPIKey{}).Where("id=102").
					Update("expires_at", time.Now().Add(-time.Hour)).Error)
			case "principal_mode":
				require.NoError(t, f.db.Exec(`UPDATE tenants SET api_principal_config=? WHERE id=?`,
					`{"mode":"direct_header","require_direct_header":true}`, f.tenantID).Error)
			case "document_policy":
				f.loader.document = NewDocumentReadPolicy(true, nil)
			}
			_, err = f.catalog.ResolveAccessGrant(context.Background(), token)
			require.Error(t, err, "current policy must retract an already minted URL")
			_, err = f.catalog.CreateAccessGrant(ctx, f.ref, time.Hour)
			require.Error(t, err, "stale full-access context must not re-mint a URL")
		})
	}
}

func TestResourceGrantAPICredentialCannotBecomePersonalKey(t *testing.T) {
	f := newGrantAuthorityFixture(t)
	ctx := apiGrantTestKey(t, f, 102)
	ctx = types.WithTenantAPIKeyScope(ctx, types.TenantAPIKeyScope{
		KeyID:     1,
		ScopeType: types.APIKeyScopeTenant, FullAccess: true,
	})
	_, err := f.catalog.CreateAccessGrant(ctx, f.ref, time.Hour)
	require.Error(t, err, "a Personal Key row cannot authenticate a tenant API principal")
}

func TestResourceGrantAPIContextUsesCurrentCredential(t *testing.T) {
	f := newGrantAuthorityFixture(t)
	ctx := apiGrantTestKey(t, f, 102)
	token := f.issue(ctx, t)
	contextual := f.catalog.(interface {
		ResolveAccessGrantContext(context.Context, string) (*types.StoredResource, context.Context, error)
	})
	_, verified, err := contextual.ResolveAccessGrantContext(context.Background(), token)
	require.NoError(t, err)
	scope, ok := types.TenantAPIKeyScopeFromContext(verified)
	require.True(t, ok)
	require.EqualValues(t, 102, scope.KeyID)
	require.False(t, scope.FullAccess, "the original request's overstated full-access flag is discarded")
	require.Equal(t, types.TenantRoleViewer, types.CallerFromContext(verified).Role)
}

func TestResourceGrantAPIMessageIsolatedByCurrentKeyOwner(t *testing.T) {
	f := newGrantAuthorityFixture(t)
	ctx := apiGrantTestKey(t, f, 102)
	other := apiGrantTestKey(t, f, 103)
	session := &types.Session{TenantID: f.tenantID, UserID: types.SessionOwnerIDFromContext(ctx)}
	require.NoError(t, f.db.Create(session).Error)
	ref, err := f.catalog.Register(ctx, f.tenantID, "local://1/exports/api-image.png",
		interfaces.ResourceRegistration{Kind: "image", ContentHash: strings.Repeat("a", 64)})
	require.NoError(t, err)
	message := &types.Message{SessionID: session.ID, Role: "assistant", Content: "![](" + ref + ")"}
	require.NoError(t, f.db.Create(message).Error)
	require.NoError(t, f.catalog.Bind(ctx, ref, types.ResourceOwnerMessage, message.ID,
		types.ResourceRelationExtractedImage))
	token, err := f.catalog.CreateAccessGrant(ctx, ref, time.Hour)
	require.NoError(t, err)
	_, err = f.catalog.ResolveAccessGrant(context.Background(), token)
	require.NoError(t, err)
	_, err = f.catalog.CreateAccessGrant(other, ref, time.Hour)
	require.Error(t, err, "another valid key in the workspace cannot borrow this API session")
	require.NoError(t, f.db.Exec(`UPDATE sessions SET deleted_at=CURRENT_TIMESTAMP WHERE id=?`, session.ID).Error)
	_, err = f.catalog.ResolveAccessGrant(context.Background(), token)
	require.Error(t, err)
}

func TestResourceGrantAPIExternalIdentityRechecksPrincipalMode(t *testing.T) {
	f := newGrantAuthorityFixture(t)
	ctx := apiGrantTestKey(t, f, 102)
	require.NoError(t, f.db.Exec(`UPDATE tenants SET api_principal_config=? WHERE id=?`,
		`{"mode":"direct_header","require_direct_header":true}`, f.tenantID).Error)
	ctx = types.WithPrincipal(ctx, types.Principal{
		Type: types.PrincipalAPIExternalUser,
		ID:   strconv.FormatUint(f.tenantID, 10) + ":api-reader",
	})
	token := f.issue(ctx, t)
	_, err := f.catalog.ResolveAccessGrant(context.Background(), token)
	require.NoError(t, err)
	require.NoError(t, f.db.Exec(`UPDATE tenants SET api_principal_config=NULL WHERE id=?`, f.tenantID).Error)
	_, err = f.catalog.ResolveAccessGrant(context.Background(), token)
	require.Error(t, err)
}

func TestResourceGrantAPIDownloadRetainsExistingKBPolicy(t *testing.T) {
	f := newGrantAuthorityFixture(t)
	ctx := apiGrantTestKey(t, f, 102)
	require.NoError(t, f.catalog.Bind(ctx, f.ref, types.ResourceOwnerKnowledge, f.docID,
		types.ResourceRelationSourceFile))
	token := f.issue(ctx, t)
	resource, err := f.catalog.Resolve(ctx, f.ref)
	require.NoError(t, err)
	var grant types.ResourceAccessGrant
	require.NoError(t, f.db.Where("resource_id=?", resource.ID).Take(&grant).Error)
	require.Equal(t, string(types.ResourceDownload), grant.Operation)
	_, err = f.catalog.ResolveAccessGrant(context.Background(), token)
	require.NoError(t, err)
	require.NoError(t, f.db.Exec(`UPDATE tenant_api_keys SET knowledge_base_ids='["other-kb"]' WHERE id=102`).Error)
	_, err = f.catalog.ResolveAccessGrant(context.Background(), token)
	require.Error(t, err, "download still requires current key and KB authority")
}

func TestResourceGrantAPIDiscardsRealCompatibilityUser(t *testing.T) {
	f := newGrantAuthorityFixture(t)
	ctx := apiGrantTestKey(t, f, 102)
	ctx = types.WithCaller(ctx, types.Caller{TenantID: f.tenantID, UserID: f.userID, Role: types.TenantRoleOwner})
	token := f.issue(ctx, t)
	var grant types.ResourceAccessGrant
	require.NoError(t, f.db.Where("credential_key_id=?", 102).Take(&grant).Error)
	require.Empty(t, grant.IssuerUserID, "the compatibility user must not enter the machine capability ledger")
	verified, err := f.loader.RevalidateIssuedGrantContext(context.Background(), &grant)
	require.NoError(t, err)
	require.Empty(t, types.CallerFromContext(verified).UserID)
	grant.IssuerUserID = f.userID
	_, err = f.loader.liveTenantAPIGrantContext(context.Background(), &grant)
	require.Error(t, err, "old polluted grant identities must not be reconstructed")
	require.NoError(t, f.db.Exec(`INSERT INTO feishu_private_kbs(kb_id,owner_id) VALUES(?,?)`, f.kbID, f.userID).Error)
	_, err = f.catalog.ResolveAccessGrant(context.Background(), token)
	require.Error(t, err)
	_, err = f.catalog.CreateAccessGrant(ctx, f.ref, time.Hour)
	require.Error(t, err, "the real compatibility account does not authorize its private KB for an API key")
}

func TestResourceGrantAPIChatOnlyCanUseIndependentOwnerBinding(t *testing.T) {
	for _, ownerType := range []string{types.ResourceOwnerMessage, types.ResourceOwnerTemporaryDocument} {
		t.Run(ownerType, func(t *testing.T) {
			f := newGrantAuthorityFixture(t)
			ctx := apiGrantTestKey(t, f, 102)
			require.NoError(t, f.db.Exec(`UPDATE tenant_api_keys SET capabilities='["chat"]' WHERE id=102`).Error)
			session := &types.Session{TenantID: f.tenantID, UserID: types.SessionOwnerIDFromContext(ctx)}
			require.NoError(t, f.db.Create(session).Error)
			var ownerID string
			if ownerType == types.ResourceOwnerMessage {
				message := &types.Message{SessionID: session.ID, Role: "assistant", Content: "![](" + f.ref + ")"}
				require.NoError(t, f.db.Create(message).Error)
				ownerID = message.ID
			} else {
				document := &types.TemporaryDocument{
					ID: "api-multi-owner", TenantID: f.tenantID,
					SessionID: session.ID, ResourceRef: f.ref, FileName: "image.png", FileType: "png",
					Status: types.TemporaryDocumentStatusReady, ExpiresAt: time.Now().Add(time.Hour),
				}
				require.NoError(t, f.db.Create(document).Error)
				ownerID = document.ID
			}
			require.NoError(t, f.catalog.Bind(ctx, f.ref, ownerType, ownerID, types.ResourceRelationExtractedImage))
			token := f.issue(ctx, t)
			var grant types.ResourceAccessGrant
			require.NoError(t, f.db.Where("credential_key_id=?", 102).Take(&grant).Error)
			require.Equal(t, ownerType, grant.OwnerType,
				"denied knowledge access must not veto an authorized independent owner")
			_, err := f.catalog.ResolveAccessGrant(context.Background(), token)
			require.NoError(t, err)
			require.NoError(t, f.db.Exec(`UPDATE tenant_api_keys
SET knowledge_base_ids='["other-kb"]' WHERE id=102`).Error)
			_, err = f.catalog.ResolveAccessGrant(context.Background(), token)
			require.Error(t, err, "KB-restricted chat cannot keep an unrestricted file capability")
		})
	}
}

func TestResourceGrantAPISharedKBReadDoesNotImplyDownload(t *testing.T) {
	f := newGrantAuthorityFixture(t)
	ctx := apiGrantTestKey(t, f, 102)
	require.NoError(t, f.db.Exec(`UPDATE tenant_api_keys SET tenant_id=99 WHERE id=102`).Error)
	ctx = types.WithCaller(ctx, types.Caller{TenantID: 99, UserID: "D", Role: types.TenantRoleOwner})
	ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalAPITenant, ID: "99"})
	ctx = types.WithExecutionTenant(ctx, 99)
	f.shares.shared[f.kbID] = types.OrgRoleViewer
	token := f.issue(ctx, t)
	_, err := f.catalog.ResolveAccessGrant(context.Background(), token)
	require.NoError(t, err)
	require.NoError(t, f.catalog.Bind(ctx, f.ref, types.ResourceOwnerKnowledge, f.docID,
		types.ResourceRelationSourceFile))
	_, err = f.catalog.CreateAccessGrant(ctx, f.ref, time.Hour)
	require.Error(t, err, "a Viewer share does not authorize original-file download")
	_, err = f.catalog.ResolveAccessGrant(context.Background(), token)
	require.Error(t, err, "old derived-image URLs cannot serve newly bound original bytes")
}

func TestResourceGrantAPISignedModeWithoutSecretRetractsExternalIdentity(t *testing.T) {
	f := newGrantAuthorityFixture(t)
	ctx := apiGrantTestKey(t, f, 102)
	require.NoError(t, f.db.Exec(`UPDATE tenants SET api_principal_config=? WHERE id=?`,
		`{"mode":"direct_header"}`, f.tenantID).Error)
	ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalAPIExternalUser, ID: "1:api-reader"})
	token := f.issue(ctx, t)
	require.NoError(t, f.db.Exec(`UPDATE tenants SET api_principal_config=? WHERE id=?`,
		`{"mode":"signed_token"}`, f.tenantID).Error)
	_, err := f.catalog.ResolveAccessGrant(context.Background(), token)
	require.Error(t, err)
	_, err = f.catalog.CreateAccessGrant(ctx, f.ref, time.Hour)
	require.Error(t, err)
}
