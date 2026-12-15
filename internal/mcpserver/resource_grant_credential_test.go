package mcpserver

import (
	"context"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func stringPtr(value string) *string { return &value }

// The outbound MCP rewrite is the only place the workspace MCP surface mints a
// capability. The persisted row must carry the server-derived issuer, not
// anything the MCP client supplied, and the endpoint itself must revalidate at
// redemption: disabling it retracts every URL it minted. Denials keep minting
// zero rows (TestMCPResourceURLsRequireExistingPreviewPermission).
func TestMCPResourceURLsPersistServerOwnedIssuer(t *testing.T) {
	f := newResourceURLFixture(t)

	result := f.rewrite(mcp.NewToolResultText(f.ref))
	text := result.Content[0].(mcp.TextContent).Text
	const prefix = "https://weknora.example/prefix/r/"
	require.True(t, strings.HasPrefix(text, prefix), "text=%q", text)
	token := strings.TrimPrefix(text, prefix)

	var grant types.ResourceAccessGrant
	require.NoError(t, f.db.First(&grant).Error)
	require.EqualValues(t, types.ResourceGrantAuthorityVersion, grant.AuthorityVersion)
	require.Equal(t, types.PrincipalMCPEndpoint, grant.IssuerPrincipalType)
	require.Equal(t, "1:"+f.ep.ID, grant.IssuerPrincipalID)
	require.EqualValues(t, 1, grant.IssuerTenantID)
	require.Zero(t, grant.CredentialKeyID, "an endpoint call presents no Personal key")
	require.Equal(t, types.ResourceOwnerKnowledge, grant.OwnerType)
	require.Equal(t, "doc-1", grant.OwnerID)
	require.Equal(t, "kb-1", grant.KnowledgeBaseID)
	require.Equal(t, string(types.ResourceRead), grant.Operation)
	require.NotEmpty(t, grant.ContentHash)

	// Redemption is unauthenticated transport: it replays the persisted issuer
	// and the exact binding, and the live endpoint row still authorizes it.
	resource, err := f.srv.resourceCatalog.ResolveAccessGrant(context.Background(), token)
	require.NoError(t, err)
	require.Equal(t, uint64(2), resource.TenantID)

	require.NoError(t, f.db.Model(&types.MCPEndpoint{}).Where("id=?", f.ep.ID).
		Update("enabled", false).Error)
	_, err = f.srv.resourceCatalog.ResolveAccessGrant(context.Background(), token)
	require.EqualError(t, err, "resource access grant is invalid or expired")
}

// personalGrantRowFixture adds the live identity rows a Personal MCP call
// carries in production: an active user, an active workspace membership and a
// live user_mcp key scoped to that workspace.
func personalGrantRowFixture(t *testing.T) *resourceURLFixture {
	t.Helper()
	f := newResourceURLFixture(t)
	require.NoError(t, f.db.AutoMigrate(
		&types.User{}, &types.TenantMember{}, &types.TenantAPIKey{},
		&types.APIKeyTenantScope{}, &types.APIKeyKnowledgeBaseScope{},
	))
	require.NoError(t, f.db.Create(&types.User{
		ID: "A", Username: "A", Email: "A@example.invalid",
		PasswordHash: "synthetic-not-password", TenantID: 1, IsActive: true,
	}).Error)
	require.NoError(t, f.db.Create(&types.TenantMember{
		UserID: "A", TenantID: 1, Role: types.TenantRoleViewer,
		Status: types.TenantMemberStatusActive,
	}).Error)
	require.NoError(t, f.db.Create(&types.TenantAPIKey{
		ID: 1, OwnerUserID: stringPtr("A"), ScopeType: types.APIKeyScopeUserMCP,
		Name: "personal", KeyHash: "synthetic-personal-key-hash",
		Capabilities: types.StringArray{string(types.APIKeyCapabilityRetrieve)},
	}).Error)
	require.NoError(t, f.db.Create(&types.APIKeyTenantScope{
		APIKeyID: 1, TenantID: 1, KBScopeMode: types.APIKeyKBScopeAll,
	}).Error)
	// The human fact composition reads these migration-managed tables. They are
	// empty here; they must exist so a missing-row answer is "no private owner /
	// no share / no policy" rather than a SQL error that denies by accident.
	for _, ddl := range []string{
		`CREATE TABLE IF NOT EXISTS feishu_private_kbs(kb_id TEXT PRIMARY KEY, owner_id TEXT)`,
		`CREATE TABLE IF NOT EXISTS data_sources(id TEXT PRIMARY KEY, tenant_id INTEGER,
knowledge_base_id TEXT, type TEXT, legacy_access_state TEXT, deleted_at DATETIME)`,
		`CREATE TABLE IF NOT EXISTS kb_shares(id TEXT PRIMARY KEY, organization_id TEXT,
knowledge_base_id TEXT, permission TEXT, updated_at DATETIME, deleted_at DATETIME)`,
		`CREATE TABLE IF NOT EXISTS feishu_legacy_resources(id TEXT PRIMARY KEY, tenant_id INTEGER,
knowledge_base_id TEXT, knowledge_id TEXT, state TEXT, source_revision TEXT,
generation INTEGER, updated_at DATETIME)`,
		`CREATE TABLE IF NOT EXISTS knowledge_asset_policies(tenant_id INTEGER,
knowledge_base_id TEXT, settings TEXT NOT NULL DEFAULT '{}',
core_protected BOOLEAN NOT NULL DEFAULT FALSE, version INTEGER NOT NULL DEFAULT 1,
PRIMARY KEY(tenant_id,knowledge_base_id))`,
	} {
		require.NoError(t, f.db.Exec(ddl).Error)
	}
	return f
}

// personalGrantContext is the identity a Personal MCP request carries after
// authentication: a web user, the execution workspace and the live key scope.
func personalGrantContext() context.Context {
	ctx := types.WithPrincipal(
		types.WithCaller(context.Background(), types.Caller{
			TenantID: 1, UserID: "A", Role: types.TenantRoleViewer,
		}), types.Principal{Type: types.PrincipalWebUser, ID: "A"})
	ctx = types.WithTenantAPIKeyScope(ctx, types.TenantAPIKeyScope{
		KeyID: 1, ScopeType: types.APIKeyScopeUserMCP,
		Capabilities: types.StringArray{string(types.APIKeyCapabilityRetrieve)},
	})
	ctx = context.WithValue(ctx, types.TenantIDContextKey, uint64(1))
	return context.WithValue(ctx, types.TenantInfoContextKey, &types.Tenant{ID: 1})
}

// A Personal MCP URL must record the exact key that authorized it, because
// redemption rechecks that row live. Revoking the key retracts the URL and
// leaves the reference unrewritten with no replacement capability row.
func TestMCPResourceURLsPersistPersonalKeyCredential(t *testing.T) {
	f := personalGrantRowFixture(t)
	f.ctx = personalGrantContext()

	result := f.rewrite(mcp.NewToolResultText(f.ref))
	text := result.Content[0].(mcp.TextContent).Text
	const prefix = "https://weknora.example/prefix/r/"
	require.True(t, strings.HasPrefix(text, prefix), "text=%q", text)
	token := strings.TrimPrefix(text, prefix)

	var grant types.ResourceAccessGrant
	require.NoError(t, f.db.First(&grant).Error)
	require.EqualValues(t, 1, grant.CredentialKeyID, "the issuance key must be persisted")
	require.Equal(t, types.PrincipalWebUser, grant.IssuerPrincipalType)
	require.Equal(t, "A", grant.IssuerUserID)

	resource, err := f.srv.resourceCatalog.ResolveAccessGrant(context.Background(), token)
	require.NoError(t, err)
	require.Equal(t, uint64(2), resource.TenantID)

	// Revoking the key retracts the URL and mints nothing in its place.
	require.NoError(t, f.db.Exec(`DELETE FROM resource_access_grants`).Error)
	require.NoError(t, f.db.Exec(`UPDATE tenant_api_keys SET revoked_at=CURRENT_TIMESTAMP WHERE id=1`).Error)
	result = f.rewrite(mcp.NewToolResultText(f.ref))
	require.Equal(t, f.ref, result.Content[0].(mcp.TextContent).Text)
	var count int64
	require.NoError(t, f.db.Model(&types.ResourceAccessGrant{}).Count(&count).Error)
	require.Zero(t, count, "a revoked credential must never mint a capability")
}
