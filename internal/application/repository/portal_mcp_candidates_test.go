package repository

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestListPortalMCPCandidatesForSubjectIsSupersetAndHonorsTenantScope(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:mcp-prefilter?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	for _, statement := range []string{
		`CREATE TABLE tenants (id INTEGER PRIMARY KEY, name TEXT, status TEXT, deleted_at DATETIME)`,
		`CREATE TABLE tenant_members (id INTEGER PRIMARY KEY AUTOINCREMENT, user_id TEXT, tenant_id INTEGER,
		 role TEXT, status TEXT, deleted_at DATETIME)`,
		`CREATE TABLE tenant_portal_configs (tenant_id INTEGER PRIMARY KEY, status TEXT)`,
		`CREATE TABLE tenant_api_keys (id INTEGER PRIMARY KEY, scope_type TEXT, owner_user_id TEXT,
		 full_access BOOLEAN, revoked_at DATETIME, expires_at DATETIME)`,
		`CREATE TABLE api_key_tenant_scopes (id INTEGER PRIMARY KEY AUTOINCREMENT, api_key_id INTEGER,
		 tenant_id INTEGER, kb_scope_mode TEXT)`,
		`CREATE TABLE knowledge_bases (id TEXT PRIMARY KEY, tenant_id INTEGER, name TEXT, type TEXT,
		 is_temporary BOOLEAN, deleted_at DATETIME, embedding_model_id TEXT, indexing_strategy TEXT)`,
		`CREATE TABLE organizations (id TEXT PRIMARY KEY, deleted_at DATETIME)`,
		`CREATE TABLE organization_tenant_members (id TEXT PRIMARY KEY, organization_id TEXT,
		 tenant_id INTEGER, role TEXT)`,
		`CREATE TABLE kb_shares (id TEXT PRIMARY KEY, knowledge_base_id TEXT, organization_id TEXT,
		 shared_by_user_id TEXT, source_tenant_id INTEGER, permission TEXT, deleted_at DATETIME)`,
		`CREATE TABLE custom_agents (id TEXT, tenant_id INTEGER, is_builtin BOOLEAN, deleted_at DATETIME,
		 PRIMARY KEY (id, tenant_id))`,
		`CREATE TABLE agent_shares (id TEXT PRIMARY KEY, agent_id TEXT, organization_id TEXT,
		 shared_by_user_id TEXT, source_tenant_id INTEGER, permission TEXT, deleted_at DATETIME)`,
		`INSERT INTO tenants VALUES (1,'One','active',NULL),(2,'Two','active',NULL),(3,'Three','active',NULL)`,
		`INSERT INTO tenant_portal_configs VALUES (1,'published'),(2,'published'),(3,'draft')`,
		`INSERT INTO tenant_members(user_id,tenant_id,role,status) VALUES ('alice',1,'viewer','active')`,
		`INSERT INTO api_key_tenant_scopes(api_key_id,tenant_id,kb_scope_mode) VALUES (1,1,'all')`,
		`INSERT INTO knowledge_bases(id,tenant_id,name,type,is_temporary) VALUES
		 ('kb-own',1,'Own','document',false),
		 ('kb-pub-two',2,'Published Two','document',false),
		 ('kb-draft-three',3,'Draft Three','document',false),
		 ('kb-other',2,'Other','document',false)`,
	} {
		require.NoError(t, db.Exec(statement).Error, statement)
	}
	repo := NewEnterpriseAccessRepository(db)
	ctx := context.Background()
	scope := types.TenantAPIKeyScope{
		KeyID: 1, ScopeType: types.APIKeyScopeUserMCP,
		Capabilities: types.StringArray{"retrieve", "enterprise_retrieve"},
	}

	rows, err := repo.ListPortalMCPCandidatesForSubject(ctx, "alice", scope)
	require.NoError(t, err)
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	require.ElementsMatch(t, []string{"kb-own", "kb-pub-two", "kb-other"}, ids,
		"superset includes own tenant and published tenants, excludes unpublished unrelated tenant")

	// Without enterprise_retrieve, published-only tenants are not a candidate
	// superset; only membership/scope tenants remain.
	rows, err = repo.ListPortalMCPCandidatesForSubject(ctx, "alice", types.TenantAPIKeyScope{
		KeyID: 1, ScopeType: types.APIKeyScopeUserMCP, Capabilities: types.StringArray{"retrieve"},
	})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "kb-own", rows[0].ID)

	// Organization shares add candidate KBs from other tenants.
	for _, statement := range []string{
		`INSERT INTO organizations VALUES ('org-1',NULL)`,
		`INSERT INTO organization_tenant_members VALUES ('m1','org-1',1,'viewer'),('m2','org-1',2,'viewer')`,
		`INSERT INTO kb_shares VALUES ('share-1','kb-other','org-1','alice',2,'viewer',NULL)`,
	} {
		require.NoError(t, db.Exec(statement).Error, statement)
	}
	rows, err = repo.ListPortalMCPCandidatesForSubject(ctx, "alice", types.TenantAPIKeyScope{
		KeyID: 1, ScopeType: types.APIKeyScopeUserMCP, Capabilities: types.StringArray{"retrieve"},
	})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"kb-own", "kb-other"}, []string{rows[0].ID, rows[1].ID})

	// Shared agents from an active source tenant add that tenant as a superset.
	for _, statement := range []string{
		`INSERT INTO custom_agents(id,tenant_id,is_builtin,deleted_at) VALUES ('agent-1',3,0,NULL)`,
		`INSERT INTO agent_shares(id,agent_id,organization_id,shared_by_user_id,source_tenant_id,permission,deleted_at)
		 VALUES ('as-1','agent-1','org-1','bob',3,'viewer',NULL)`,
		`INSERT INTO organization_tenant_members(id,organization_id,tenant_id,role) VALUES ('m3','org-1',3,'viewer')`,
	} {
		require.NoError(t, db.Exec(statement).Error, statement)
	}
	rows, err = repo.ListPortalMCPCandidatesForSubject(ctx, "alice", types.TenantAPIKeyScope{
		KeyID: 1, ScopeType: types.APIKeyScopeUserMCP, Capabilities: types.StringArray{"retrieve"},
	})
	require.NoError(t, err)
	ids = ids[:0]
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	require.ElementsMatch(t, []string{"kb-own", "kb-other", "kb-draft-three"}, ids,
		"shared agent source tenant is added to the candidate superset")

	// A lookup failure falls back to the unfiltered directory (never broadens
	// authorization, only avoids dropping candidates).
	require.NoError(t, db.Exec(`DROP TABLE kb_shares`).Error)
	rows, err = repo.ListPortalMCPCandidatesForSubject(ctx, "alice", scope)
	require.NoError(t, err)
	require.Len(t, rows, 4, "fallback to unfiltered candidates keeps the superset conservative")
}
