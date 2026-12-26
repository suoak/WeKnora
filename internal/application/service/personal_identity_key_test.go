package service

import (
	"context"
	"errors"
	"testing"

	apprepo "github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type identityKeyServiceRepository struct{ *fakeTenantAPIKeyRepo }

func (*identityKeyServiceRepository) SupportsPersonalIdentityKeys() bool { return true }

func TestPersonalIdentityKeyServiceIssuanceIsExplicitAndEmpty(t *testing.T) {
	t.Setenv("SYSTEM_AES_KEY", "")
	repo := &identityKeyServiceRepository{newFakeTenantAPIKeyRepo()}
	svc := NewTenantAPIKeyService(repo)
	ctx := types.WithPrincipal(context.Background(), types.Principal{Type: types.PrincipalWebUser, ID: "owner"})
	req := interfaces.TenantAPIKeyCreateRequest{
		IdentityOnly: true, OwnerUserID: "owner", ScopeType: types.APIKeyScopeUserMCP, Name: "identity",
	}
	result, err := svc.CreateAPIKey(ctx, req)
	require.NoError(t, err)
	require.NoError(t, result.APIKey.ValidatePersonalIdentityKey())
	require.Empty(t, result.APIKey.Capabilities)
	require.Empty(t, result.APIKey.TenantScopes)
	require.Empty(t, result.APIKey.APIKey, "no plaintext credential persistence without encryption")
	require.NotEmpty(t, result.Token)
	for _, change := range []func(*interfaces.TenantAPIKeyCreateRequest){
		func(r *interfaces.TenantAPIKeyCreateRequest) { r.IdentityOnly = false },
		func(r *interfaces.TenantAPIKeyCreateRequest) { r.OwnerUserID = "other" },
		func(r *interfaces.TenantAPIKeyCreateRequest) { r.Capabilities = []string{"retrieve"} },
		func(r *interfaces.TenantAPIKeyCreateRequest) { r.PersonalScopeMode = "dynamic_all" },
		func(r *interfaces.TenantAPIKeyCreateRequest) { r.FullAccess = true },
		func(r *interfaces.TenantAPIKeyCreateRequest) { r.KnowledgeBaseIDs = []string{"kb"} },
		func(r *interfaces.TenantAPIKeyCreateRequest) {
			r.TenantScopes = []types.APIKeyTenantScope{{TenantID: 1}}
		},
	} {
		invalid := req
		change(&invalid)
		_, err := svc.CreateAPIKey(ctx, invalid)
		require.Error(t, err)
	}
	_, err = svc.CreateAPIKey(context.Background(), req)
	require.Error(t, err)
	machine := types.WithTenantAPIKeyScope(ctx, types.TenantAPIKeyScope{KeyID: 1})
	_, err = svc.CreateAPIKey(machine, req)
	require.Error(t, err)
	_, err = NewTenantAPIKeyService(newFakeTenantAPIKeyRepo()).CreateAPIKey(ctx, req)
	require.Error(t, err, "unsupported repository must fail closed")
}

func TestPersonalIdentityKeyMetadataWaitsForAudit(t *testing.T) {
	t.Setenv("SYSTEM_AES_KEY", "")
	repo := &identityKeyServiceRepository{newFakeTenantAPIKeyRepo()}
	svc := NewTenantAPIKeyService(repo)
	ctx := types.WithPrincipal(context.Background(), types.Principal{Type: types.PrincipalWebUser, ID: "owner"})
	created, err := svc.CreateAPIKey(ctx, interfaces.TenantAPIKeyCreateRequest{
		IdentityOnly: true, OwnerUserID: "owner", ScopeType: types.APIKeyScopeUserMCP, Name: "identity",
	})
	require.NoError(t, err)
	personal := svc.(interfaces.UserMCPAPIKeyService)
	metadata, err := personal.GetUserMCPAPIKey(ctx, "owner", created.APIKey.ID)
	require.NoError(t, err)
	require.True(t, metadata.IdentityOnly)
	require.Equal(t, 1, repo.accessAudits)
	repo.auditErr = errors.New("SYNTHETIC_PRIVATE_AUDIT_FAILURE_CANARY")
	metadata, err = personal.GetUserMCPAPIKey(ctx, "owner", created.APIKey.ID)
	require.Nil(t, metadata)
	require.ErrorIs(t, err, types.ErrPersonalIdentityUnavailable)
	require.NotContains(t, err.Error(), "CANARY")
	require.Equal(t, 1, repo.accessAudits)
}

type identityMetadataFailureRepository struct {
	*fakeTenantAPIKeyRepo
	err error
}

func (r *identityMetadataFailureRepository) ListUserMCPAPIKeys(context.Context, string) ([]*types.TenantAPIKey, error) {
	return nil, r.err
}

func (r *identityMetadataFailureRepository) GetUserMCPAPIKey(
	context.Context, string, uint64,
) (*types.TenantAPIKey, error) {
	return nil, r.err
}

func TestPersonalIdentityKeyMetadataStorageErrorsAreFixed(t *testing.T) {
	repo := &identityMetadataFailureRepository{
		fakeTenantAPIKeyRepo: newFakeTenantAPIKeyRepo(),
		err:                  errors.New("SYNTHETIC_PRIVATE_STORAGE_DSN_CANARY"),
	}
	personal := NewTenantAPIKeyService(repo).(interfaces.UserMCPAPIKeyService)
	rows, err := personal.ListUserMCPAPIKeys(context.Background(), "owner")
	require.Nil(t, rows)
	require.ErrorIs(t, err, types.ErrPersonalIdentityUnavailable)
	require.NotContains(t, err.Error(), "CANARY")
	key, err := personal.GetUserMCPAPIKey(context.Background(), "owner", 1)
	require.Nil(t, key)
	require.ErrorIs(t, err, types.ErrPersonalIdentityUnavailable)
	require.NotContains(t, err.Error(), "CANARY")
	repo.err = apprepo.ErrTenantAPIKeyNotFound
	_, err = personal.GetUserMCPAPIKey(context.Background(), "owner", 1)
	require.ErrorIs(t, err, apprepo.ErrTenantAPIKeyNotFound)
	repo.err = nil
	_, err = personal.GetUserMCPAPIKey(context.Background(), "owner", 1)
	require.ErrorIs(t, err, apprepo.ErrTenantAPIKeyNotFound, "nil metadata may not escape as a successful response")
}
