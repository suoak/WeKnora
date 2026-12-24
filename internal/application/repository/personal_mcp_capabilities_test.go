package repository

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestPersonalMCPPersistenceAndLegacyRotationPreserveExplicitCapabilitiesAndScopes(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&types.TenantAPIKey{}, &types.APIKeyTenantScope{},
		&types.APIKeyKnowledgeBaseScope{}))
	repo := &tenantAPIKeyRepository{db: db}
	owner := "owner"
	key := &types.TenantAPIKey{
		ScopeType: types.APIKeyScopeUserMCP, OwnerUserID: &owner, Name: "personal", KeyHash: "initial",
		Capabilities: types.StringArray{"enterprise_retrieve"},
		TenantScopes: []types.APIKeyTenantScope{{
			TenantID: 7, KBScopeMode: types.APIKeyKBScopeSelected,
			KnowledgeBases: []types.APIKeyKnowledgeBaseScope{{KnowledgeBaseID: "fixed", SourceType: "owned"}},
		}},
	}
	require.NoError(t, repo.CreateAPIKey(context.Background(), key))
	require.ElementsMatch(t, []string{"enterprise_retrieve", "retrieve", "add_content"}, []string(key.Capabilities))
	// Simulate a real historical persisted key, bypassing today's creation policy.
	require.NoError(t, db.Exec(`UPDATE tenant_api_keys SET capabilities='["enterprise_retrieve","retrieve"]'`).Error)
	_, err = repo.RotateUserMCPAPIKey(context.Background(), "other", key.ID, "initial", "stolen", "hint", nil)
	require.ErrorIs(t, err, ErrTenantAPIKeyNotFound)
	legacy, err := repo.GetUserMCPAPIKey(context.Background(), owner, key.ID)
	require.NoError(t, err)
	require.NotContains(t, legacy.Capabilities, "add_content", "unauthorized rotation must not change capabilities")
	rotated, err := repo.RotateUserMCPAPIKey(context.Background(), owner, key.ID, "initial", "rotated", "hint", nil)
	require.NoError(t, err)
	require.Equal(t, legacy.Capabilities, rotated.Capabilities)
	require.Equal(t, legacy.TenantScopes, rotated.TenantScopes, "rotation cannot replace fixed knowledge scopes")
	_, err = repo.RotateUserMCPAPIKey(context.Background(), owner, key.ID, "initial", "stale", "hint", nil)
	require.ErrorIs(t, err, ErrTenantAPIKeyNotFound)
	_, err = repo.ReplaceUserMCPAPIKey(context.Background(), owner, &types.TenantAPIKey{
		ID: key.ID, Name: "empty", TenantScopes: rotated.TenantScopes,
	})
	require.ErrorContains(t, err, "at least one user_mcp capability")
	updated, err := repo.ReplaceUserMCPAPIKey(context.Background(), owner, &types.TenantAPIKey{
		ID: key.ID, Name: "updated", Capabilities: types.StringArray{"retrieve"}, TenantScopes: rotated.TenantScopes,
	})
	require.NoError(t, err)
	require.Equal(t, types.StringArray{"retrieve"}, updated.Capabilities)
	require.Equal(t, legacy.TenantScopes[0].KnowledgeBases[0].KnowledgeBaseID,
		updated.TenantScopes[0].KnowledgeBases[0].KnowledgeBaseID)
	// Persist an explicitly supported delete-only key, revoke just deletion,
	// then rotate and reload: no layer may restore creation privileges.
	for _, remaining := range []types.StringArray{
		{"retrieve"},
		{"retrieve", "add_content"},
		{"retrieve", "enterprise_retrieve"},
	} {
		key.Capabilities = append(append(types.StringArray(nil), remaining...), "delete_content")
		_, err = repo.ReplaceUserMCPAPIKey(context.Background(), owner, key)
		require.NoError(t, err)
		key.Capabilities = remaining
		_, err = repo.ReplaceUserMCPAPIKey(context.Background(), owner, key)
		require.NoError(t, err)
		saved, err := repo.GetUserMCPAPIKey(context.Background(), owner, key.ID)
		require.NoError(t, err)
		require.Equal(t, remaining, saved.Capabilities)
		_, err = repo.RotateUserMCPAPIKey(context.Background(), owner, key.ID, saved.KeyHash,
			saved.KeyHash+"-next", "hint", nil)
		require.NoError(t, err)
		saved, err = repo.GetUserMCPAPIKey(context.Background(), owner, key.ID)
		require.NoError(t, err)
		require.Equal(t, remaining, saved.Capabilities)
	}
}
