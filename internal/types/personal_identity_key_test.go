package types

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestPersonalIdentityKeyShape(t *testing.T) {
	owner := "owner"
	valid := TenantAPIKey{
		IdentityOnly: true, OwnerUserID: &owner,
		ScopeType: APIKeyScopeUserMCP, PersonalScopeMode: "fixed",
	}
	require.NoError(t, valid.ValidatePersonalIdentityKey())
	for _, mutate := range []func(*TenantAPIKey){
		func(k *TenantAPIKey) { k.IdentityOnly = false },
		func(k *TenantAPIKey) { k.OwnerUserID = nil },
		func(k *TenantAPIKey) { id := uint64(1); k.TenantID = &id },
		func(k *TenantAPIKey) { k.ScopeType = APIKeyScopePlatform },
		func(k *TenantAPIKey) { k.FullAccess = true },
		func(k *TenantAPIKey) { k.PersonalScopeMode = "dynamic_all" },
		func(k *TenantAPIKey) { k.Capabilities = StringArray{"retrieve"} },
		func(k *TenantAPIKey) { k.KnowledgeBaseIDs = StringArray{"kb"} },
		func(k *TenantAPIKey) { k.TenantScopes = []APIKeyTenantScope{{TenantID: 1}} },
	} {
		key := valid
		mutate(&key)
		require.Error(t, key.ValidatePersonalIdentityKey())
	}
}

func TestPersonalIdentityKeyLiteKeepsHistoricalSchema(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&TenantAPIKey{}))
	require.False(t, db.Migrator().HasColumn(&TenantAPIKey{}, "identity_only"))
	key := TenantAPIKey{Name: "ordinary", KeyHash: "ordinary-hash", PersonalScopeMode: "fixed"}
	require.NoError(t, db.Create(&key).Error)
	var loaded TenantAPIKey
	require.NoError(t, db.First(&loaded, key.ID).Error)
	require.False(t, loaded.IdentityOnly)
	owner := "owner"
	identity := TenantAPIKey{
		IdentityOnly: true, Name: "identity", KeyHash: "identity-hash",
		ScopeType: APIKeyScopeUserMCP, PersonalScopeMode: "fixed", OwnerUserID: &owner,
	}
	require.ErrorIs(t, db.Create(&identity).Error, ErrPersonalIdentityUnsupported)
	var count int64
	require.NoError(t, db.Model(&TenantAPIKey{}).Count(&count).Error)
	require.Equal(t, int64(1), count)
}
