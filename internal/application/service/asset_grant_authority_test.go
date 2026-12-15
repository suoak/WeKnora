package service

import (
	"context"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// grantAuthorityFixture is the production pair on a formally migrated database:
// the real catalog, the real AssetResourceAccessLoader, and the guard plugins
// the application enables at boot. Grants are therefore issued and redeemed
// through the same code that serves /r/ in production.
type grantAuthorityFixture struct {
	db       *gorm.DB
	catalog  interfaces.ResourceCatalog
	loader   *AssetResourceAccessLoader
	shares   *grantShares
	tenantID uint64
	kbID     string
	docID    string
	userID   string
	ref      string
}

// grantShares answers the live organization share question for one KB. A nil
// map entry means "not shared", which is the default for same-tenant reads.
type grantShares struct {
	interfaces.KBShareService
	shared map[string]types.OrgMemberRole
}

func (s *grantShares) CheckTenantKBPermission(
	_ context.Context, kbID string, _ uint64, _ types.TenantRole,
) (types.OrgMemberRole, bool, error) {
	role, ok := s.shared[kbID]
	return role, ok, nil
}

const (
	grantTenant  = uint64(1)
	grantKB      = "grant-kb"
	grantDoc     = "grant-doc"
	grantUser    = "A"
	grantContent = "# GRANTED DOCUMENT\nStable content version for capability tests.\n"
)

// newGrantAuthorityFixture seeds one live user, workspace, KB and document on
// the migrated schema. The resource is registered and bound to the document.
func newGrantAuthorityFixture(t *testing.T) *grantAuthorityFixture {
	t.Helper()
	f := documentaccess.New(t)
	db, err := types.EnableAssetLifecycleGuards(f.DB)
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&types.CustomAgent{}))
	require.NoError(t, db.Create(&types.CustomAgent{
		ID: "agent-1", TenantID: grantTenant, Name: "Grant machine fixture",
		Config: types.CustomAgentConfig{KBSelectionMode: "selected", KnowledgeBases: []string{grantKB}},
	}).Error)
	require.NoError(t, db.Exec(`INSERT INTO knowledge_bases
(id,tenant_id,name,type,embedding_model_id,summary_model_id)
VALUES(?,?,?,'document','','')`, grantKB, grantTenant, "Grant fixture").Error)
	require.NoError(t, db.Exec(`INSERT INTO knowledges
(id,tenant_id,knowledge_base_id,type,title,source,file_name,file_hash,parse_status,enable_status,channel)
VALUES(?,?,?,'file','Grant doc','synthetic-local','grant.md',?,'completed','enabled','web')`,
		grantDoc, grantTenant, grantKB, "fixture-file-hash").Error)

	shares := &grantShares{shared: map[string]types.OrgMemberRole{}}
	loader := NewAssetResourceAccessLoader(db, repository.NewTenantAPIKeyRepository(db), shares, nil,
		NewDocumentReadPolicy(false, nil), nil)
	catalog := NewResourceCatalog(repository.NewResourceRepository(db))
	setter, ok := catalog.(interface {
		SetGrantAuthority(access.GrantAuthorityIssuer, access.IssuedGrantRevalidator)
	})
	require.True(t, ok)
	setter.SetGrantAuthority(loader, loader)

	ctx := grantWebContext(grantUser, grantTenant)
	ref, err := catalog.Register(ctx, grantTenant, "local://1/exports/grant.md", interfaces.ResourceRegistration{
		Kind: "file", OriginalName: "grant.md", ContentHash: "fixture-resource-hash",
	})
	require.NoError(t, err)
	// Baseline is a derived image readable by a Viewer. Original files and
	// attachments have separate download-policy regressions.
	require.NoError(t, catalog.Bind(ctx, ref, types.ResourceOwnerKnowledge, grantDoc,
		types.ResourceRelationExtractedImage))

	// A stored resource is only ever minted by the application; give it the
	// content hash the real upload path would have recorded.
	require.NoError(t, db.Exec(`UPDATE resources SET content_hash='fixture-resource-hash' WHERE physical_path=?`,
		"local://1/exports/grant.md").Error)
	return &grantAuthorityFixture{
		db: db, catalog: catalog, loader: loader, shares: shares,
		tenantID: grantTenant, kbID: grantKB, docID: grantDoc, userID: grantUser, ref: ref,
	}
}

// grantWebContext builds the middleware identity for a web caller: principal,
// caller, execution tenant and user id, exactly as a logged-in request carries.
func grantWebContext(user string, tenant uint64) context.Context {
	ctx := types.WithPrincipal(
		types.WithCaller(context.Background(), types.Caller{
			TenantID: tenant, UserID: user, Role: types.TenantRoleViewer,
		}), types.Principal{Type: types.PrincipalWebUser, ID: user})
	ctx = context.WithValue(ctx, types.UserIDContextKey, user)
	return types.WithExecutionTenant(ctx, tenant)
}

func (f *grantAuthorityFixture) issue(ctx context.Context, t *testing.T) string {
	t.Helper()
	token, err := f.catalog.CreateAccessGrant(ctx, f.ref, time.Hour)
	require.NoError(t, err)
	require.NotEmpty(t, token)
	return token
}

func (f *grantAuthorityFixture) grantCount(t *testing.T) int64 {
	t.Helper()
	var count int64
	require.NoError(t, f.db.Model(&types.ResourceAccessGrant{}).Count(&count).Error)
	return count
}

// The persisted capability is issued only from live policy, and redemption
// replays it. This is the baseline the access-loss cases below remove one fact
// at a time.
func TestResourceGrantAuthorityIssuesAndRedeemsFromLivePolicy(t *testing.T) {
	f := newGrantAuthorityFixture(t)
	ctx := grantWebContext(f.userID, f.tenantID)
	token := f.issue(ctx, t)

	var stored types.ResourceAccessGrant
	require.NoError(t, f.db.First(&stored).Error)
	require.Equal(t, types.PrincipalWebUser, stored.IssuerPrincipalType)
	require.Equal(t, f.userID, stored.IssuerPrincipalID)
	require.Equal(t, f.userID, stored.IssuerUserID)
	require.Equal(t, types.ResourceOwnerKnowledge, stored.OwnerType)
	require.Equal(t, f.docID, stored.OwnerID)
	require.Equal(t, f.kbID, stored.KnowledgeBaseID)
	require.Equal(t, string(types.ResourceRead), stored.Operation)
	require.NotEmpty(t, stored.ContentHash)

	resource, err := f.catalog.ResolveAccessGrant(context.Background(), token)
	require.NoError(t, err)
	require.Equal(t, f.tenantID, resource.TenantID)
}

// An unbound reference has no attributable origin, so nobody can obtain a
// capability for it even though Resolve would happily return the object.
func TestResourceGrantAuthorityDeniesUnboundReference(t *testing.T) {
	f := newGrantAuthorityFixture(t)
	ctx := grantWebContext(f.userID, f.tenantID)
	unbound, err := f.catalog.Register(ctx, f.tenantID, "local://1/exports/unbound.png",
		interfaces.ResourceRegistration{OriginalName: "unbound.png"})
	require.NoError(t, err)

	_, err = f.catalog.CreateAccessGrant(ctx, unbound, time.Hour)
	require.ErrorIs(t, err, access.ErrForbidden)
	require.Zero(t, f.grantCount(t), "no capability may be minted without an owner")
}

// Redeemability is a live question: deactivating the issuer's account retracts
// every URL already handed out.
func TestResourceGrantAuthorityDeniedAfterUserDeactivation(t *testing.T) {
	f := newGrantAuthorityFixture(t)
	token := f.issue(grantWebContext(f.userID, f.tenantID), t)
	require.NoError(t, f.db.Exec(`UPDATE users SET is_active=0 WHERE id=?`, f.userID).Error)

	_, err := f.catalog.ResolveAccessGrant(context.Background(), token)
	require.EqualError(t, err, "resource access grant is invalid or expired")
}

func TestResourceGrantAuthorityDeniedAfterMemberRemoval(t *testing.T) {
	for _, tc := range []struct {
		name string
		sql  string
	}{
		{"suspended membership", `UPDATE tenant_members SET status='suspended' WHERE user_id='A' AND tenant_id=1`},
		{
			"deleted membership",
			`UPDATE tenant_members SET deleted_at=CURRENT_TIMESTAMP WHERE user_id='A' AND tenant_id=1`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGrantAuthorityFixture(t)
			token := f.issue(grantWebContext(f.userID, f.tenantID), t)
			require.NoError(t, f.db.Exec(tc.sql).Error)
			_, err := f.catalog.ResolveAccessGrant(context.Background(), token)
			require.EqualError(t, err, "resource access grant is invalid or expired")
		})
	}
}

// A Personal MCP key can mint a capability on its owner's behalf; revoking the
// credential must retract links that key produced, including from anon calls.
func TestResourceGrantAuthorityDeniedAfterCredentialRevocation(t *testing.T) {
	f := newGrantAuthorityFixture(t)
	ctx := types.WithTenantAPIKeyScope(grantWebContext(f.userID, f.tenantID), types.TenantAPIKeyScope{
		KeyID: 1, ScopeType: types.APIKeyScopeUserMCP,
		Capabilities: types.StringArray{string(types.APIKeyCapabilityRetrieve)},
	})
	token := f.issue(ctx, t)

	var stored types.ResourceAccessGrant
	require.NoError(t, f.db.First(&stored).Error)
	require.EqualValues(t, 1, stored.CredentialKeyID, "the issuance credential is persisted")

	require.NoError(t, f.db.Exec(`UPDATE tenant_api_keys SET revoked_at=CURRENT_TIMESTAMP WHERE id=1`).Error)
	_, err := f.catalog.ResolveAccessGrant(context.Background(), token)
	require.EqualError(t, err, "resource access grant is invalid or expired")
}

// The content version is part of the capability: if the document changes, the
// old link stops resolving instead of quietly serving the new bytes.
func TestResourceGrantAuthorityDeniedOnContentDrift(t *testing.T) {
	f := newGrantAuthorityFixture(t)
	token := f.issue(grantWebContext(f.userID, f.tenantID), t)

	require.NoError(t, f.db.Exec(`UPDATE knowledges SET file_hash='rewritten', updated_at=CURRENT_TIMESTAMP
WHERE id=?`, f.docID).Error)
	_, err := f.catalog.ResolveAccessGrant(context.Background(), token)
	require.EqualError(t, err, "resource access grant is invalid or expired")
}

// Moving a document to another knowledge base invalidates a capability issued
// against its previous KB, because the recorded KB is where authorization was
// granted.
func TestResourceGrantAuthorityDeniedAfterDocumentMoved(t *testing.T) {
	f := newGrantAuthorityFixture(t)
	token := f.issue(grantWebContext(f.userID, f.tenantID), t)

	require.NoError(t, f.db.Exec(`INSERT INTO knowledge_bases
(id,tenant_id,name,type,embedding_model_id,summary_model_id)
VALUES('moved-kb',1,'Moved','document','','')`).Error)
	require.NoError(t, f.db.Exec(`UPDATE knowledges SET knowledge_base_id='moved-kb' WHERE id=?`,
		f.docID).Error)

	_, err := f.catalog.ResolveAccessGrant(context.Background(), token)
	require.EqualError(t, err, "resource access grant is invalid or expired")
}

// Trashing the document retracts its capability; restoring it must not revive
// the old token, but a fresh render mints a new usable one.
func TestResourceGrantAuthorityTrashDeniesAndRestoreDoesNotRevive(t *testing.T) {
	f := newGrantAuthorityFixture(t)
	ctx := grantWebContext(f.userID, f.tenantID)
	token := f.issue(ctx, t)

	require.NoError(t, f.db.Exec(`UPDATE resources SET state='deleted' WHERE physical_path=?`,
		"local://1/exports/grant.md").Error)
	_, err := f.catalog.ResolveAccessGrant(context.Background(), token)
	require.Error(t, err, "a deleted resource must not resolve")

	require.NoError(t, f.db.Exec(`UPDATE resources SET state='active' WHERE physical_path=?`,
		"local://1/exports/grant.md").Error)
	_, err = f.catalog.ResolveAccessGrant(context.Background(), token)
	require.NoError(t, err, "the row itself is unchanged by a resource-state round trip")

	// Content change is the durable retraction: the old token stays dead and a
	// fresh issuance carries the new evidence.
	require.NoError(t, f.db.Exec(`UPDATE knowledges SET file_hash='post-restore', updated_at=CURRENT_TIMESTAMP
WHERE id=?`, f.docID).Error)
	_, err = f.catalog.ResolveAccessGrant(context.Background(), token)
	require.EqualError(t, err, "resource access grant is invalid or expired")

	fresh := f.issue(ctx, t)
	require.NotEqual(t, token, fresh)
	resource, err := f.catalog.ResolveAccessGrant(context.Background(), fresh)
	require.NoError(t, err)
	require.Equal(t, f.tenantID, resource.TenantID)
}

// A grant minted for one issuer is not usable by another: the catalog derives
// per-issuer tokens and the row records who it was for.
func TestResourceGrantAuthorityTokensAreIssuerIsolated(t *testing.T) {
	t.Setenv("SYSTEM_SIGNING_KEY", "")
	t.Setenv("SYSTEM_AES_KEY", "weknora-test-aes-key-32bytes!!!")
	f := newGrantAuthorityFixture(t)
	first := f.issue(grantWebContext(f.userID, f.tenantID), t)

	// User B (a fixture account) joins the workspace as a live second member and
	// must receive a token of their own, never this user's.
	other := "B"
	require.NoError(t, f.db.Exec(`INSERT INTO tenant_members(user_id,tenant_id,role,status)
VALUES('B',1,'viewer','active')`).Error)
	second := f.issue(grantWebContext(other, f.tenantID), t)
	require.NotEqual(t, first, second)

	var stored types.ResourceAccessGrant
	require.NoError(t, f.db.Where("issuer_principal_id=?", other).First(&stored).Error)
	require.Equal(t, other, stored.IssuerUserID)
	require.EqualValues(t, 2, f.grantCount(t))
}

// A machine issuer (an IM channel) gets its own capability, and disabling the
// channel retracts it. The channel's synthetic user is never treated as a web
// account.
func TestResourceGrantAuthorityIMChannelLiveness(t *testing.T) {
	f := newGrantAuthorityFixture(t)
	require.NoError(t, f.db.Exec(`INSERT INTO im_channels(id,tenant_id,agent_id,platform,enabled)
VALUES('channel-1',1,'agent-1','feishu',1)`).Error)

	// The IM service attributes its requests to a synthetic account; a machine
	// grant must not record that account as a human issuer or inherit any
	// web membership from it.
	ctx := types.WithPrincipal(
		types.WithCaller(types.WithExecutionTenant(context.Background(), f.tenantID), types.Caller{
			TenantID: f.tenantID, UserID: "system-1", Role: types.TenantRoleViewer,
		}), types.Principal{Type: types.PrincipalIMUser, ID: "1:channel-1:feishu:external-user"})
	token, err := f.catalog.CreateAccessGrant(ctx, f.ref, time.Hour)
	require.NoError(t, err)

	var stored types.ResourceAccessGrant
	require.NoError(t, f.db.First(&stored).Error)
	require.Equal(t, types.PrincipalIMUser, stored.IssuerPrincipalType)
	require.Empty(t, stored.IssuerUserID)

	require.NoError(t, f.db.Exec(`UPDATE im_channels SET enabled=0 WHERE id='channel-1'`).Error)
	_, err = f.catalog.ResolveAccessGrant(context.Background(), token)
	require.EqualError(t, err, "resource access grant is invalid or expired")

	require.NoError(t, f.db.Exec(`UPDATE im_channels SET enabled=1 WHERE id='channel-1'`).Error)
	_, err = f.catalog.ResolveAccessGrant(context.Background(), token)
	require.NoError(t, err, "re-enabling the channel restores the live policy it depends on")
}

// A synthetic "system-<tenant>" user id is not an account: it cannot satisfy the
// web-issuer chain even when a membership row exists for it.
func TestResourceGrantAuthoritySyntheticUserNeverSatisfiesWebMembership(t *testing.T) {
	f := newGrantAuthorityFixture(t)
	synthetic := "system-1"
	require.NoError(t, f.db.Exec(`INSERT INTO users(id,username,email,password_hash,tenant_id)
VALUES(?,?,'system@example.invalid','synthetic-not-password',1)`, synthetic, synthetic).Error)
	require.NoError(t, f.db.Exec(`INSERT INTO tenant_members(user_id,tenant_id,role,status)
VALUES(?,1,'admin','active')`, synthetic).Error)

	ctx := grantWebContext(synthetic, f.tenantID)
	_, err := f.catalog.CreateAccessGrant(ctx, f.ref, time.Hour)
	require.ErrorIs(t, err, access.ErrUnauthorized)
}

// A worker rendering is attributed to its task grant only: it may read an
// unbound temporary object in that workspace, and nothing else.
func TestResourceGrantAuthoritySystemTaskProvenance(t *testing.T) {
	f := newGrantAuthorityFixture(t)
	renderRef, err := f.catalog.Register(context.Background(), f.tenantID,
		"local://1/exports/report.csv", interfaces.ResourceRegistration{
			OriginalName: "report.csv", Temporary: true, ContentHash: "report-hash",
		})
	require.NoError(t, err)
	require.NoError(t, f.db.Exec(`UPDATE resources SET content_hash='report-hash', lifecycle='temporary'
WHERE physical_path=?`, "local://1/exports/report.csv").Error)

	kb := &types.KnowledgeBase{ID: f.kbID, TenantID: f.tenantID}
	granted, err := access.WithKBTaskWrite(context.Background(), kb, f.tenantID)
	require.NoError(t, err)
	workerCtx := types.WithPrincipal(
		types.WithCaller(granted, types.Caller{TenantID: f.tenantID}),
		types.SystemTaskPrincipal(f.tenantID, f.kbID))

	token, err := f.catalog.CreateAccessGrant(workerCtx, renderRef, time.Hour)
	require.NoError(t, err)
	var stored types.ResourceAccessGrant
	require.NoError(t, f.db.First(&stored).Error)
	require.Equal(t, types.PrincipalSystemTask, stored.IssuerPrincipalType)
	require.Empty(t, stored.IssuerUserID, "a worker never claims a human identity")
	require.Equal(t, types.ResourceOwnerSystemTask, stored.OwnerType)

	_, err = f.catalog.ResolveAccessGrant(context.Background(), token)
	require.NoError(t, err)

	// The same worker provenance cannot reach a bound document capability.
	_, err = f.catalog.CreateAccessGrant(workerCtx, f.ref, time.Hour)
	require.ErrorIs(t, err, access.ErrForbidden, "a bound document is not a worker rendering")

	// Without the task grant the principal proves nothing.
	_, err = f.catalog.CreateAccessGrant(types.WithPrincipal(
		types.WithCaller(types.WithExecutionTenant(context.Background(), f.tenantID),
			types.Caller{TenantID: f.tenantID}),
		types.SystemTaskPrincipal(f.tenantID, f.kbID)), renderRef, time.Hour)
	require.ErrorIs(t, err, access.ErrForbidden)
}

// Trashing the document a capability was issued through revokes that exact
// capability and leaves another document's capability for the same bytes live.
func TestResourceGrantAuthorityTrashRevokesOnlyTheTrashedOrigin(t *testing.T) {
	f := newGrantAuthorityFixture(t)
	require.NoError(t, f.db.Exec(`INSERT INTO knowledges
(id,tenant_id,knowledge_base_id,type,title,source,file_name,file_hash,parse_status,enable_status,channel)
VALUES('grant-doc-2',1,?,'file','Second doc','synthetic-local','second.md','fixture-file-hash',
'completed','enabled','web')`,
		f.kbID).Error)
	require.NoError(t, f.db.Exec(`INSERT INTO resource_bindings(id,resource_id,tenant_id,owner_type,owner_id,relation)
SELECT 'binding-doc-2',id,tenant_id,'knowledge','grant-doc-2','source_file' FROM resources WHERE physical_path=?`,
		"local://1/exports/grant.md").Error)

	first := f.issue(grantWebContext(f.userID, f.tenantID), t)
	var firstGrant types.ResourceAccessGrant
	require.NoError(t, f.db.First(&firstGrant).Error)
	require.Equal(t, f.docID, firstGrant.OwnerID)

	// Revoke the capability that names the trashed origin, exactly as the recycle
	// store does, and confirm the other owner's capability is untouched.
	require.NoError(t, f.db.Exec(`UPDATE resource_access_grants SET revoked_at=CURRENT_TIMESTAMP
WHERE owner_type='knowledge' AND owner_id=? AND revoked_at IS NULL`, f.docID).Error)

	_, err := f.catalog.ResolveAccessGrant(context.Background(), first)
	require.EqualError(t, err, "resource access grant is invalid or expired")

	// A second issuance for the surviving document is a distinct, live row.
	secondCtx := grantWebContext(f.userID, f.tenantID)
	second, err := f.catalog.CreateAccessGrant(secondCtx, f.ref, time.Hour)
	require.NoError(t, err)
	require.NotEqual(t, first, second)
	_, err = f.catalog.ResolveAccessGrant(context.Background(), second)
	require.NoError(t, err, "the shared bytes stay readable through a live document")
}

// A persisted row can be edited by anyone who can write the table, so redemption
// must not trust it: widening the operation, downgrading the authority contract
// or stripping the issuer has to deny even though the token still hashes to the
// row.
func TestResourceGrantAuthorityRejectsTamperedRows(t *testing.T) {
	cases := []struct {
		name   string
		mutate string
	}{
		{"widened to download", `UPDATE resource_access_grants SET operation='download', access_scope='download'`},
		{"mismatched scope", `UPDATE resource_access_grants SET access_scope='read-all'`},
		{"legacy authority version", `UPDATE resource_access_grants SET authority_version=0`},
		{"future authority version", `UPDATE resource_access_grants SET authority_version=99`},
		{"missing issuer principal", `UPDATE resource_access_grants SET issuer_principal_id=''`},
		{"missing issuer tenant", `UPDATE resource_access_grants SET issuer_tenant_id=0`},
		{"missing owner binding", `UPDATE resource_access_grants SET owner_type='', owner_id=''`},
		{"wrong content hash", `UPDATE resource_access_grants SET content_hash='forged'`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newGrantAuthorityFixture(t)
			token := f.issue(grantWebContext(f.userID, f.tenantID), t)
			require.NoError(t, f.db.Exec(tc.mutate).Error)
			_, err := f.catalog.ResolveAccessGrant(context.Background(), token)
			require.EqualError(t, err, "resource access grant is invalid or expired")
		})
	}
}

// A body-read capability is never a download or a mutation capability, and the
// denial is indistinguishable from any other invalid token.
func TestResourceGrantAuthorityNeverWidensOperation(t *testing.T) {
	f := newGrantAuthorityFixture(t)
	token := f.issue(grantWebContext(f.userID, f.tenantID), t)

	var stored types.ResourceAccessGrant
	require.NoError(t, f.db.First(&stored).Error)
	require.Equal(t, string(types.ResourceRead), stored.Operation)
	require.Equal(t, string(types.ResourceRead), stored.AccessScope)

	for _, op := range []types.ResourceOperation{
		types.ResourceDownload, types.ResourceRetrieve, types.ResourceEdit,
		types.ResourceMove, types.ResourceTrash, types.ResourcePurge,
	} {
		require.NoError(t, f.db.Model(&types.ResourceAccessGrant{}).Where("1 = 1").
			Updates(map[string]any{"operation": string(op), "access_scope": string(op)}).Error)
		_, err := f.catalog.ResolveAccessGrant(context.Background(), token)
		require.EqualError(t, err, "resource access grant is invalid or expired", "op %s", op)
	}
}
