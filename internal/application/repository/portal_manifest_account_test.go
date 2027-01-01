package repository

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestPortalManifestAccountContractDoesNotRequireSourceIDEnrollment(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	require.NoError(t, db.Exec("CREATE TABLE users(id TEXT PRIMARY KEY,is_active BOOLEAN,deleted_at DATETIME)").Error)
	require.NoError(t, db.Exec("INSERT INTO users(id,is_active) VALUES('alice',true)").Error)
	ctx := context.WithValue(
		context.Background(),
		types.PrincipalContextKey,
		types.Principal{Type: types.PrincipalWebUser, ID: "alice"},
	)
	ctx = types.WithCaller(ctx, types.Caller{UserID: "alice", TenantID: 99, Role: types.TenantRoleViewer})
	ctx = types.WithTenantAPIKeyScope(
		ctx,
		types.TenantAPIKeyScope{
			KeyID:        1,
			ScopeType:    types.APIKeyScopeUserMCP,
			Capabilities: types.StringArray{"retrieve", "enterprise_retrieve"},
		},
	)
	verifier := &KnowHubPersonalUserVerifier{DB: db}
	active, err := verifier.IsEnterpriseEmployee(ctx, "alice")
	require.NoError(t, err)
	require.True(t, active)
	require.False(t, db.Migrator().HasTable("source_id_account_ownership"))
	require.False(t, db.Migrator().HasTable("external_identities"))
	require.NoError(t, db.Exec("UPDATE users SET is_active=false WHERE id='alice'").Error)
	active, err = verifier.IsEnterpriseEmployee(ctx, "alice")
	require.NoError(t, err)
	require.False(t, active)
	// The raw manifest anchor independently enforces the same local eligibility.
	a := manifestAnchor{UserID: "alice", UserActive: false}
	require.False(t, a.validFor(manifestTestRequest(), db.NowFunc()))
}
