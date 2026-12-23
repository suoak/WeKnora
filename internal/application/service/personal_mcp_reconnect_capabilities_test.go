package service

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

func TestPersonalMCPReconnectCreatePreservesExactRevokedCapabilities(t *testing.T) {
	ctx := context.Background()
	repo := newFakeTenantAPIKeyRepo()
	svc := NewTenantAPIKeyService(repo)
	scopes := []types.APIKeyTenantScope{{TenantID: 7, KBScopeMode: types.APIKeyKBScopeAll}}
	created, err := svc.CreateAPIKey(ctx, interfaces.TenantAPIKeyCreateRequest{
		ScopeType: types.APIKeyScopeUserMCP, OwnerUserID: "owner", Name: "delete-only",
		Capabilities: []string{"retrieve", "delete_content"}, TenantScopes: scopes,
	})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"retrieve", "delete_content"}, []string(created.APIKey.Capabilities))

	userSvc := svc.(interfaces.UserMCPAPIKeyService)
	revoked, err := userSvc.ReplaceUserMCPAPIKey(ctx, "owner", &types.TenantAPIKey{
		ID: created.APIKey.ID, Name: "delete-revoked", Capabilities: types.StringArray{"retrieve"},
		TenantScopes: created.APIKey.TenantScopes,
	})
	require.NoError(t, err)
	require.Equal(t, types.StringArray{"retrieve"}, revoked.Capabilities)
	rotated, err := userSvc.RotateUserMCPAPIKey(ctx, "owner", created.APIKey.ID,
		interfaces.UserMCPAPIKeyRotateRequest{})
	require.NoError(t, err)
	require.Equal(t, types.StringArray{"retrieve"}, rotated.APIKey.Capabilities)

	reconnected, err := svc.CreateAPIKey(ctx, interfaces.TenantAPIKeyCreateRequest{
		ScopeType: types.APIKeyScopeUserMCP, OwnerUserID: "owner", Name: "reconnect",
		Capabilities: []string{"retrieve"}, PreserveCapabilities: true, TenantScopes: scopes,
	})
	require.NoError(t, err)
	require.Equal(t, types.StringArray{"retrieve"}, reconnected.APIKey.Capabilities)
	require.NotContains(t, reconnected.APIKey.Capabilities, "add_content")
	require.NotContains(t, reconnected.APIKey.Capabilities, "delete_content")

	ordinary, err := svc.CreateAPIKey(ctx, interfaces.TenantAPIKeyCreateRequest{
		ScopeType: types.APIKeyScopeUserMCP, OwnerUserID: "owner", Name: "ordinary",
		Capabilities: []string{"retrieve"}, TenantScopes: scopes,
	})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"retrieve", "add_content"}, []string(ordinary.APIKey.Capabilities))

	omitted, err := svc.CreateAPIKey(ctx, interfaces.TenantAPIKeyCreateRequest{
		ScopeType: types.APIKeyScopeUserMCP, OwnerUserID: "owner", Name: "nil-compat",
		Capabilities: nil, PreserveCapabilities: true, TenantScopes: scopes,
	})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"retrieve", "chat", "add_content"}, []string(omitted.APIKey.Capabilities))

	_, err = svc.CreateAPIKey(ctx, interfaces.TenantAPIKeyCreateRequest{
		ScopeType: types.APIKeyScopeUserMCP, OwnerUserID: "owner", Name: "explicit-empty",
		Capabilities: []string{}, PreserveCapabilities: true, TenantScopes: scopes,
	})
	require.ErrorContains(t, err, "at least one user_mcp capability")
}
