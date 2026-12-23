package repository

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestPersonalMCPReconnectCreatePersistsExactCapabilities(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&types.TenantAPIKey{}, &types.APIKeyTenantScope{},
		&types.APIKeyKnowledgeBaseScope{}))
	repo := &tenantAPIKeyRepository{db: db}
	ctx := context.Background()
	owner := "reconnect-owner"
	scopes := []types.APIKeyTenantScope{{TenantID: 7, KBScopeMode: types.APIKeyKBScopeAll}}

	key := &types.TenantAPIKey{
		ScopeType: types.APIKeyScopeUserMCP, OwnerUserID: &owner, Name: "reconnect",
		KeyHash: "reconnect-hash-1", Capabilities: types.StringArray{"retrieve"},
		PreserveCapabilities: true, TenantScopes: scopes,
	}
	require.NoError(t, repo.CreateAPIKey(ctx, key))
	require.Equal(t, types.StringArray{"retrieve"}, key.Capabilities)
	saved, err := repo.GetUserMCPAPIKey(ctx, owner, key.ID)
	require.NoError(t, err)
	require.Equal(t, types.StringArray{"retrieve"}, saved.Capabilities)
	rotated, err := repo.RotateUserMCPAPIKey(ctx, owner, key.ID, "reconnect-hash-1",
		"reconnect-hash-2", "hint", nil)
	require.NoError(t, err)
	require.Equal(t, types.StringArray{"retrieve"}, rotated.Capabilities)

	nilCompat := &types.TenantAPIKey{
		ScopeType: types.APIKeyScopeUserMCP, OwnerUserID: &owner, Name: "nil-compat",
		KeyHash: "reconnect-hash-3", PreserveCapabilities: true, TenantScopes: scopes,
	}
	require.NoError(t, repo.CreateAPIKey(ctx, nilCompat))
	require.ElementsMatch(t, []string{"retrieve", "add_content"}, []string(nilCompat.Capabilities))

	empty := &types.TenantAPIKey{
		ScopeType: types.APIKeyScopeUserMCP, OwnerUserID: &owner, Name: "explicit-empty",
		KeyHash: "reconnect-hash-4", Capabilities: types.StringArray{},
		PreserveCapabilities: true, TenantScopes: scopes,
	}
	err = repo.CreateAPIKey(ctx, empty)
	require.ErrorContains(t, err, "at least one user_mcp capability")
	var count int64
	require.NoError(t, db.Model(&types.TenantAPIKey{}).Where("key_hash=?", "reconnect-hash-4").Count(&count).Error)
	require.Zero(t, count)
}
