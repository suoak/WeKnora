package service

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apprepo "github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/Tencent/WeKnora/internal/utils"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func personalIdentityPGFixture(t *testing.T) (*gorm.DB, context.Context, interfaces.TenantAPIKeyService) {
	t.Helper()
	dsn := os.Getenv("MCP_USAGE_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("isolated MCP usage PostgreSQL fixture is not configured")
	}
	configuration, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid isolated PostgreSQL fixture configuration")
	}
	if configuration.Database != "mcp_usage" ||
		(configuration.Host != "127.0.0.1" && configuration.Host != "localhost") {
		t.Fatal("identity key test requires the local disposable mcp_usage database")
	}
	admin := stdlib.OpenDB(*configuration)
	t.Cleanup(func() { _ = admin.Close() })
	schema := "identity_key_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	quoted := pgx.Identifier{schema}.Sanitize()
	_, err = admin.ExecContext(context.Background(), "CREATE SCHEMA "+quoted)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = admin.ExecContext(context.Background(), "DROP SCHEMA "+quoted+" CASCADE") })
	configuration.RuntimeParams["search_path"] = schema
	pool := stdlib.OpenDB(*configuration)
	t.Cleanup(func() { _ = pool.Close() })
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: pool}), &gorm.Config{
		Logger: gormlogger.Default.LogMode(gormlogger.Silent), DisableForeignKeyConstraintWhenMigrating: true,
	})
	require.NoError(t, err)
	require.NoError(t, db.Exec(`CREATE TABLE users (
id varchar(36) PRIMARY KEY, is_active boolean NOT NULL DEFAULT true, deleted_at timestamptz)`).Error)
	require.NoError(t, db.AutoMigrate(&types.TenantAPIKey{}, &types.APIKeyTenantScope{},
		&types.APIKeyKnowledgeBaseScope{}, &types.AuditLog{}))
	// Apply the actual 003075 identity column/constraint SQL, rather than
	// inventing a permissive identity key schema for the fixture.
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "migrations", "versioned",
		"003075_business_data_governance.up.sql"))
	require.NoError(t, err)
	start := strings.Index(string(raw), "ALTER TABLE tenant_api_keys")
	require.GreaterOrEqual(t, start, 0)
	require.NoError(t, db.Exec(string(raw[start:])).Error)
	owner := "11111111-1111-1111-1111-111111111111"
	require.NoError(t, db.Exec("INSERT INTO users(id) VALUES (?)", owner).Error)
	ctx := types.WithPrincipal(context.Background(), types.Principal{Type: types.PrincipalWebUser, ID: owner})
	return db, ctx, NewTenantAPIKeyService(apprepo.NewTenantAPIKeyRepository(db))
}

func TestPersonalIdentityKeyPostgresOrdinaryEmptyScopeAuditRemainsAtomic(t *testing.T) {
	db, ctx, _ := personalIdentityPGFixture(t)
	principal, _ := types.PrincipalFromContext(ctx)
	owner := principal.ID
	repo := apprepo.NewTenantAPIKeyRepository(db)
	personal := repo.(interfaces.UserMCPAPIKeyRepository)
	key := &types.TenantAPIKey{
		ScopeType: types.APIKeyScopeUserMCP, OwnerUserID: &owner,
		Name: "synthetic-legacy-empty", ClientType: types.MCPClientGeneric,
		KeyHash: "synthetic-legacy-hash", Capabilities: types.StringArray{"retrieve"},
	}
	require.NoError(t, repo.CreateAPIKey(ctx, key))
	var before int64
	require.NoError(t, db.Model(&types.AuditLog{}).Count(&before).Error)
	require.EqualValues(t, 1, before, "PG empty-scope ordinary creation is still atomically audited")
	require.NoError(t, db.Exec(`CREATE FUNCTION ordinary_empty_audit_fault() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'synthetic ordinary audit fault'; END $$;
CREATE TRIGGER ordinary_empty_audit_fault BEFORE INSERT ON audit_logs
FOR EACH ROW EXECUTE FUNCTION ordinary_empty_audit_fault()`).Error)
	_, err := personal.RotateUserMCPAPIKey(ctx, owner, key.ID, key.KeyHash, "must-rollback", "hint", nil)
	require.Error(t, err)
	require.Error(t, personal.RevokeUserMCPAPIKey(ctx, owner, key.ID))
	create := &types.TenantAPIKey{
		ScopeType: types.APIKeyScopeUserMCP, OwnerUserID: &owner,
		Name: "blocked", ClientType: types.MCPClientGeneric, KeyHash: "blocked-create",
		Capabilities: types.StringArray{"retrieve"},
	}
	require.Error(t, repo.CreateAPIKey(ctx, create))
	var stored types.TenantAPIKey
	require.NoError(t, db.Session(&gorm.Session{SkipHooks: true}).First(&stored, key.ID).Error)
	require.Equal(t, key.KeyHash, stored.KeyHash)
	require.Nil(t, stored.RevokedAt)
	var keys, audits int64
	require.NoError(t, db.Model(&types.TenantAPIKey{}).Count(&keys).Error)
	require.NoError(t, db.Model(&types.AuditLog{}).Count(&audits).Error)
	require.EqualValues(t, 1, keys)
	require.Equal(t, before, audits)
}

func TestPersonalIdentityKeyPostgresLifecycleAndAuditAtomicity(t *testing.T) {
	t.Setenv("SYSTEM_AES_KEY", "0123456789abcdef0123456789abcdef")
	db, ctx, svc := personalIdentityPGFixture(t)
	principal, _ := types.PrincipalFromContext(ctx)
	owner := principal.ID
	personal := svc.(interfaces.UserMCPAPIKeyService)
	result, err := svc.CreateAPIKey(ctx, interfaces.TenantAPIKeyCreateRequest{
		IdentityOnly: true, ScopeType: types.APIKeyScopeUserMCP, OwnerUserID: owner, Name: "identity",
	})
	require.NoError(t, err)
	require.NoError(t, result.APIKey.ValidatePersonalIdentityKey())
	id := result.APIKey.ID
	var stored types.TenantAPIKey
	readStored := func() {
		require.NoError(t, db.Session(&gorm.Session{SkipHooks: true}).First(&stored, id).Error)
	}
	readStored()
	require.NotEqual(t, result.Token, stored.APIKey)
	require.True(t, strings.HasPrefix(stored.APIKey, utils.EncPrefix))
	metadata, err := personal.GetUserMCPAPIKey(ctx, owner, id)
	require.NoError(t, err)
	require.True(t, metadata.IdentityOnly)
	require.Empty(t, metadata.TenantScopes)
	require.Empty(t, metadata.Capabilities)
	var beforeFault, afterFault int64
	require.NoError(t, db.Model(&types.AuditLog{}).Count(&beforeFault).Error)
	// Failing the append must roll back create/update/rotate/revoke together
	// with its key mutation. This trigger exists only in the unique fixture schema.
	require.NoError(t, db.Exec(`CREATE FUNCTION identity_test_audit_fault() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'synthetic identity audit fault'; END $$;
CREATE TRIGGER identity_test_audit_fault BEFORE INSERT ON audit_logs
FOR EACH ROW EXECUTE FUNCTION identity_test_audit_fault();`).Error)
	_, err = svc.CreateAPIKey(ctx, interfaces.TenantAPIKeyCreateRequest{
		IdentityOnly: true, ScopeType: types.APIKeyScopeUserMCP, OwnerUserID: owner, Name: "must-rollback",
	})
	require.Error(t, err)
	var keys int64
	require.NoError(t, db.Model(&types.TenantAPIKey{}).Count(&keys).Error)
	require.Equal(t, int64(1), keys)
	oldHash := stored.KeyHash
	_, err = personal.ReplaceUserMCPAPIKey(ctx, owner, &types.TenantAPIKey{ID: id, IdentityOnly: true, Name: "blocked"})
	require.Error(t, err)
	_, err = personal.RotateUserMCPAPIKey(ctx, owner, id, interfaces.UserMCPAPIKeyRotateRequest{})
	require.Error(t, err)
	require.Error(t, personal.RevokeUserMCPAPIKey(ctx, owner, id))
	readStored()
	require.Equal(t, "identity", stored.Name)
	require.Equal(t, oldHash, stored.KeyHash)
	require.Nil(t, stored.RevokedAt)
	require.NoError(t, db.Model(&types.AuditLog{}).Count(&afterFault).Error)
	require.Equal(t, beforeFault, afterFault)
	live, err := svc.AuthenticateAPIKey(ctx, result.Token)
	require.NoError(t, err)
	require.NoError(t, live.ValidatePersonalIdentityKey())
	require.Equal(t, id, live.ID)
	require.NoError(t, db.Exec("DROP TRIGGER identity_test_audit_fault ON audit_logs").Error)
	futureExpiry := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	_, err = personal.ReplaceUserMCPAPIKey(ctx, owner, &types.TenantAPIKey{
		ID: id, IdentityOnly: true, Name: "renamed", ExpiresAt: &futureExpiry,
	})
	require.NoError(t, err)
	// A server-read stale snapshot may not overwrite a concurrent expiry
	// change, even when its key hash has not yet changed.
	_, err = personal.ReplaceUserMCPAPIKey(ctx, owner, &types.TenantAPIKey{
		ID: id, IdentityOnly: true, Name: "stale", KeyHash: metadata.KeyHash, UpdatedAt: metadata.UpdatedAt,
	})
	require.Error(t, err)
	rotator := apprepo.NewTenantAPIKeyRepository(db).(interfaces.UserMCPIdentityKeyRotator)
	_, err = rotator.RotateIdentityOnlyUserMCPAPIKey(ctx, owner, id, metadata.KeyHash, metadata.UpdatedAt,
		hashTenantAPIKey("synthetic-stale-generation"), "synthetic", nil, "")
	require.Error(t, err)
	readStored()
	require.NotNil(t, stored.ExpiresAt)
	require.True(t, stored.ExpiresAt.Equal(futureExpiry), "stale rotation cannot reset an updated expiry")
	_, err = personal.ReplaceUserMCPAPIKey(ctx, owner, &types.TenantAPIKey{
		ID: id, IdentityOnly: true, Name: "forbidden", Capabilities: types.StringArray{"retrieve"},
	})
	require.Error(t, err)
	rotated, err := personal.RotateUserMCPAPIKey(ctx, owner, id, interfaces.UserMCPAPIKeyRotateRequest{})
	require.NoError(t, err)
	require.True(t, rotated.APIKey.IdentityOnly)
	require.Empty(t, rotated.APIKey.Capabilities)
	require.Empty(t, rotated.APIKey.TenantScopes)
	require.NotNil(t, rotated.APIKey.ExpiresAt)
	require.True(t, rotated.APIKey.ExpiresAt.Equal(futureExpiry))
	_, err = svc.AuthenticateAPIKey(ctx, result.Token)
	require.Error(t, err)
	_, err = svc.AuthenticateAPIKey(ctx, rotated.Token)
	require.NoError(t, err)
	auditor := svc.(interfaces.UserMCPAPIKeyAccessAuditor)
	require.Error(t, auditor.CommitUserMCPKeyAccess(ctx, owner, id, oldHash, types.AuditActionUserMCPKeyRevealed))
	readStored()
	require.NoError(t, auditor.CommitUserMCPKeyAccess(ctx, owner, id, stored.KeyHash,
		types.AuditActionUserMCPKeyRevealed))
	require.NoError(t, personal.RevokeUserMCPAPIKey(ctx, owner, id))
	_, err = svc.AuthenticateAPIKey(ctx, rotated.Token)
	require.Error(t, err)
	var audits []types.AuditLog
	require.NoError(t, db.Order("id").Find(&audits).Error)
	actions := map[types.AuditAction]int{}
	for _, audit := range audits {
		require.Zero(t, audit.TenantID)
		require.Equal(t, "personal_identity", audit.ScopeType)
		require.NotContains(t, string(audit.Details), result.Token)
		require.NotContains(t, string(audit.Details), rotated.Token)
		actions[audit.Action]++
	}
	require.Equal(t, 1, actions[types.AuditActionUserMCPKeyCreated])
	require.Equal(t, 1, actions[types.AuditActionUserMCPKeyUpdated])
	require.Equal(t, 1, actions[types.AuditActionUserMCPKeyRotated])
	require.Equal(t, 1, actions[types.AuditActionUserMCPKeyRevealed])
	require.Equal(t, 1, actions[types.AuditActionUserMCPKeyRevoked])
	require.GreaterOrEqual(t, actions[types.AuditActionUserMCPKeyRead], 1)
}
