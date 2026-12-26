package service

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type personalRequestTestKeys struct {
	interfaces.TenantAPIKeyService
	interfaces.UserMCPAPIKeyService
	lookups, touches, scopes int
}

func (s *personalRequestTestKeys) AuthenticateAPIKey(context.Context, string) (*types.TenantAPIKey, error) {
	s.lookups++
	return &types.TenantAPIKey{ID: 7}, nil
}
func (s *personalRequestTestKeys) RecordAPIKeyUsed(uint64) { s.touches++ }
func (s *personalRequestTestKeys) GetUserMCPTenantScope(
	context.Context, uint64, uint64,
) (*types.APIKeyTenantScope, error) {
	s.scopes++
	return &types.APIKeyTenantScope{}, nil
}

type personalRequestTestUsers struct {
	interfaces.UserService
	lookups int
}

func (s *personalRequestTestUsers) GetUserByID(context.Context, string) (*types.User, error) {
	s.lookups++
	return &types.User{ID: "owner", IsActive: true}, nil
}

func TestPersonalRequestIdentityLookupIsRequestLocal(t *testing.T) {
	keys, users := &personalRequestTestKeys{}, &personalRequestTestUsers{}
	for request := 0; request < 2; request++ {
		requestKeys, requestUsers := NewPersonalRequestServices(keys, users)
		for resolution := 0; resolution < 3; resolution++ {
			_, err := requestKeys.AuthenticateAPIKey(context.Background(), "synthetic-opaque")
			require.NoError(t, err)
			_, err = requestUsers.GetUserByID(context.Background(), "owner")
			require.NoError(t, err)
			requestKeys.(interfaces.TenantAPIKeyUsageRecorder).RecordAPIKeyUsed(7)
			_, err = requestKeys.(interfaces.UserMCPAPIKeyService).GetUserMCPTenantScope(context.Background(), 7, 9)
			require.NoError(t, err)
		}
		_, err := requestKeys.AuthenticateAPIKey(context.Background(), "changed-credential")
		require.EqualError(t, err, "personal request credential changed")
	}
	require.Equal(t, 2, keys.lookups)
	require.Equal(t, 2, keys.touches)
	require.Equal(t, 2, users.lookups)
	require.Equal(t, 6, keys.scopes, "workspace authorization must remain uncached")
}
