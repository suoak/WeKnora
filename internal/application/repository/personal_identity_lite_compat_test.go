package repository

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestPersonalIdentityKeyLiteKeepsOrdinaryLifecycle(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&types.TenantAPIKey{}, &types.APIKeyTenantScope{},
		&types.APIKeyKnowledgeBaseScope{}))
	repo := &tenantAPIKeyRepository{db: db}
	require.False(t, repo.SupportsPersonalIdentityKeys())
	require.False(t, db.Migrator().HasColumn(&types.TenantAPIKey{}, "identity_only"))
	require.False(t, db.Migrator().HasTable(&types.AuditLog{}), "historical Lite key storage needs no new PG ledger")
	owner := "synthetic-lite-owner"
	ctx := context.Background()
	key := &types.TenantAPIKey{
		ScopeType: types.APIKeyScopeUserMCP, OwnerUserID: &owner,
		Name: "legacy", ClientType: types.MCPClientGeneric, KeyHash: "synthetic-old",
		Capabilities: types.StringArray{"retrieve"},
	}
	require.NoError(t, repo.CreateAPIKey(ctx, key))
	_, err = repo.ReplaceUserMCPAPIKey(ctx, owner, &types.TenantAPIKey{
		ID: key.ID, Name: "renamed",
		ClientType: types.MCPClientGeneric, Capabilities: types.StringArray{"retrieve"},
	})
	require.NoError(t, err)
	_, err = repo.RotateUserMCPAPIKey(ctx, "other-owner", key.ID, key.KeyHash, "blocked", "hint", nil)
	require.ErrorIs(t, err, ErrTenantAPIKeyNotFound)
	_, err = repo.RotateUserMCPAPIKey(ctx, owner, key.ID, key.KeyHash, "synthetic-new", "hint", nil)
	require.NoError(t, err)
	_, err = repo.RotateUserMCPAPIKey(ctx, owner, key.ID, key.KeyHash, "stale", "hint", nil)
	require.ErrorIs(t, err, ErrTenantAPIKeyNotFound, "old-generation CAS remains enforced")
	require.NoError(t, repo.RevokeUserMCPAPIKey(ctx, owner, key.ID))
	rows, err := repo.ListUserMCPAPIKeys(ctx, owner)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.NotNil(t, rows[0].RevokedAt)
	identity := &types.TenantAPIKey{
		ScopeType: types.APIKeyScopeUserMCP, OwnerUserID: &owner,
		IdentityOnly: true, Name: "must-not-issue", KeyHash: "synthetic-identity", PersonalScopeMode: "fixed",
	}
	require.ErrorIs(t, repo.CreateAPIKey(ctx, identity), types.ErrPersonalIdentityUnavailable)
	require.False(t, db.Migrator().HasColumn(&types.TenantAPIKey{}, "identity_only"))
}
