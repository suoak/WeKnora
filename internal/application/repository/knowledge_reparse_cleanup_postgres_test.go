package repository

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// This fixture uses only an explicitly admitted disposable loopback instance.
// Actual endpoint, role, database and PG version are checked on the exact SQL
// connection performing CREATE; no URL query can replace the effective host.
func reparseCleanupPG(t *testing.T) *gorm.DB {
	t.Helper()
	raw := os.Getenv("REPARSE_TEST_DSN")
	if raw == "" {
		if os.Getenv("REQUIRE_REPARSE_POSTGRES") == "1" {
			t.Fatal("missing disposable REPARSE_TEST_DSN")
		}
		t.Skip("requires isolated PG17 reparse fixture")
	}
	u, err := url.Parse(raw)
	require.NoError(t, err)
	require.Contains(t, []string{"postgres", "postgresql"}, u.Scheme)
	require.Equal(t, "127.0.0.1", u.Hostname())
	require.NotEmpty(t, u.Port())
	require.Equal(t, "/weknora_reparse_test", u.Path)
	require.Empty(t, u.Fragment)
	require.Equal(t, "sslmode=disable", u.RawQuery)
	require.NotNil(t, u.User)
	cfg, err := pgx.ParseConfig(raw)
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1", cfg.Host)
	require.Equal(t, "weknora_reparse_test", cfg.Database)
	require.Equal(t, u.User.Username(), cfg.User)
	require.Nil(t, cfg.TLSConfig)
	require.Empty(t, cfg.Fallbacks)
	// No service file, inherited search_path or multi-host fallback is used.
	cfg.RuntimeParams = map[string]string{}
	admin := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = admin.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	conn, err := admin.Conn(ctx)
	require.NoError(t, err)
	defer func() { assert.NoError(t, conn.Close()) }()
	var database, role, host string
	var version int
	require.NoError(t, conn.QueryRowContext(ctx, "SELECT"+""+""+""+""+""+""+""+""+""+""+""+""+
		""+""+""+""+""+""+""+
		" current_database(),current_user,host(inet_server_addr()),current_setting('server_version_num')::integer").
		Scan(&database, &role, &host, &version))
	require.Equal(t, cfg.Database, database)
	require.Equal(t, cfg.User, role)
	require.Equal(t, "127.0.0.1", host)
	require.Equal(t, 17, version/10000)
	name := "weknora_reparse_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	_, err = conn.ExecContext(ctx, "CREATE DATABASE "+name)
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := admin.ExecContext(cleanup, "DROP DATABASE "+name)
		require.NoError(t, err)
	})
	child := cfg.Copy()
	child.Database = name
	pool := stdlib.OpenDB(*child)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: pool}), &gorm.Config{})
	require.NoError(t, err)
	// These tests exercise repository transactions, not the full app migration.
	require.NoError(t, db.AutoMigrate(&types.Tenant{}, &types.KnowledgeBase{}, &types.Knowledge{},
		&types.TaskPendingOp{}, &types.KnowledgeProcessingSpan{}, &types.User{}, &types.TenantMember{},
		&types.KnowledgeReparseCleanup{}))
	return db
}

func TestReparseCleanupPostgresAccounting(t *testing.T) {
	db := reparseCleanupPG(t)
	for _, mode := range []string{"normal", "rollback", "concurrent_ack", "commit_lost"} {
		t.Run(mode, func(t *testing.T) {
			tenant := types.Tenant{ID: uint64(time.Now().UnixNano()), Name: "synthetic", StorageUsed: 100}
			require.NoError(t, db.Create(&tenant).Error)
			kb := types.KnowledgeBase{ID: uuid.NewString(), TenantID: tenant.ID, Name: "synthetic", Type: "document"}
			require.NoError(t, db.Create(&kb).Error)
			user := types.User{ID: uuid.NewString(), Username: uuid.NewString(), Email: uuid.NewString() +
				"@synthetic.invalid", PasswordHash: "synthetic-unused", IsActive: true, TenantID: tenant.ID}
			require.NoError(t, db.Create(&user).Error)
			require.NoError(t, db.Create(&types.TenantMember{
				UserID: user.ID, TenantID: tenant.ID,
				Role: types.TenantRoleContributor, Status: types.TenantMemberStatusActive,
			}).Error)
			k := types.Knowledge{
				ID: uuid.NewString(), TenantID: tenant.ID, KnowledgeBaseID: kb.ID, Type: "file",
				FilePath: "synthetic-source", StorageSize: 20, ParseStatus: types.ParseStatusCompleted,
				EnableStatus: "enabled",
			}
			require.NoError(t, db.Create(&k).Error)
			require.NoError(t, db.Create(&types.KnowledgeProcessingSpan{
				KnowledgeID: k.ID, Attempt: 1,
				Kind: types.SpanKindRoot, SpanID: uuid.NewString(), Name: "knowledge_processing",
				Status: types.SpanStatusDone,
			}).Error)
			base, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			ctx := context.WithValue(base, types.UserIDContextKey, user.ID)
			ctx = types.WithCaller(ctx, types.Caller{
				UserID: user.ID, TenantID: tenant.ID,
				Role: types.TenantRoleContributor,
			})
			ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: user.ID})
			ctx, err := access.WithKBTaskWrite(ctx, &kb, tenant.ID)
			require.NoError(t, err)
			r := &knowledgeRepository{db: db}
			run, err := r.PrepareReparseCleanup(ctx, &k, 1, strings.Repeat("a", 64))
			require.NoError(t, err)
			require.NoError(t, r.TransitionReparseCleanup(ctx, run, "prepared", "external_started"))
			require.NoError(t, r.TransitionReparseCleanup(ctx, run, "external_started", "external_done"))
			if mode == "rollback" {
				require.NoError(t, db.Exec("CREATE OR REPLACE FUNCTION synthetic_reparse_refuse_debit() RETURNS tr"+
					"igger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'synthetic debit re"+"fusal'; END $$").Error)
				require.NoError(t, db.
					Exec(fmt.Sprintf("CREATE TRIGGER synthetic_reparse_refuse BEFORE UPDATE OF storage_used "+
						"ON tenants FOR EACH ROW WHEN (OLD.id=%d) EXECUTE FUNCTION synthetic_re"+
						"parse_refuse_debit()", tenant.ID)).Error)
				require.ErrorContains(t, r.SettleReparseCleanup(ctx, run, &k), "synthetic debit refusal")
				var unchanged types.Knowledge
				require.NoError(t, db.First(&unchanged, "id=?", k.ID).Error)
				require.EqualValues(t, 20, unchanged.StorageSize)
				var receipt types.KnowledgeReparseCleanup
				require.NoError(t, db.First(&receipt, "id=?", run.ID).Error)
				require.Equal(t, "external_done", receipt.State)
				require.NoError(t, db.Exec("DROP TRIGGER synthetic_reparse_refuse ON tenants").Error)
			}
			if mode == "commit_lost" {
				pool, err := db.DB()
				require.NoError(t, err)
				armed := &atomic.Bool{}
				armed.Store(true)
				faultDB := db.Session(&gorm.Session{NewDB: true})
				faultDB.Statement = &gorm.Statement{DB: faultDB, Context: ctx, ConnPool: &legacyAckLossPool{
					DB:    pool,
					armed: armed,
				}}
				fault := &knowledgeRepository{db: faultDB}
				require.ErrorContains(t, fault.
					SettleReparseCleanup(ctx, run, &k), "acknowledgement loss AFTER real PostgreSQL COMMIT")
				require.False(t, armed.Load(), "the actual COMMIT fault was reached")
			}
			if mode == "concurrent_ack" {
				start := make(chan struct{})
				results := make(chan error, 2)
				var workers sync.WaitGroup
				for i := 0; i < 2; i++ {
					workers.Add(1)
					go func() { defer workers.Done(); <-start; results <- r.SettleReparseCleanup(ctx, run, &k) }()
				}
				close(start)
				workers.Wait()
				close(results)
				for err := range results {
					require.NoError(t, err)
				}
			} else {
				require.NoError(t, r.SettleReparseCleanup(ctx, run, &k))
			}
			require.NoError(t, r.SettleReparseCleanup(ctx, run, &k))
			wrong := *run
			wrong.Owner = uuid.NewString()
			require.ErrorIs(t, r.SettleReparseCleanup(ctx, &wrong, &k), types.ErrReparseCleanupReview)
			var got types.Knowledge
			require.NoError(t, db.First(&got, "id=?", k.ID).Error)
			require.Zero(t, got.StorageSize)
			var account types.Tenant
			require.NoError(t, db.First(&account, tenant.ID).Error)
			require.EqualValues(t, 80, account.StorageUsed)
		})
	}
}

func newReparseRaceFixture(t *testing.T, db *gorm.DB) (*knowledgeRepository, *types.Knowledge, context.Context) {
	t.Helper()
	tenant := types.Tenant{ID: uint64(time.Now().UnixNano()), Name: "synthetic", StorageUsed: 100}
	require.NoError(t, db.Create(&tenant).Error)
	kb := types.KnowledgeBase{ID: uuid.NewString(), TenantID: tenant.ID, Name: "synthetic", Type: "document"}
	require.NoError(t, db.Create(&kb).Error)
	user := types.User{ID: uuid.NewString(), Username: uuid.NewString(), Email: uuid.NewString() +
		"@synthetic.invalid", PasswordHash: "synthetic-unused", IsActive: true, TenantID: tenant.ID}
	require.NoError(t, db.Create(&user).Error)
	require.NoError(t, db.Create(&types.TenantMember{
		UserID: user.ID, TenantID: tenant.ID,
		Role: types.TenantRoleContributor, Status: types.TenantMemberStatusActive,
	}).Error)
	k := types.Knowledge{
		ID: uuid.NewString(), TenantID: tenant.ID, KnowledgeBaseID: kb.ID, Type: "file",
		FilePath: "synthetic-source", StorageSize: 20, ParseStatus: types.ParseStatusCompleted,
		EnableStatus: "enabled",
	}
	require.NoError(t, db.Create(&k).Error)
	require.NoError(t, db.Create(&types.KnowledgeProcessingSpan{
		KnowledgeID: k.ID, Attempt: 1,
		Kind: types.SpanKindRoot, SpanID: uuid.NewString(), Name: "knowledge_processing",
		Status: types.SpanStatusDone,
	}).Error)
	base, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	ctx := context.WithValue(base, types.UserIDContextKey, user.ID)
	ctx = types.WithCaller(ctx, types.Caller{UserID: user.ID, TenantID: tenant.ID, Role: types.TenantRoleContributor})
	ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: user.ID})
	ctx, err := access.WithKBTaskWrite(ctx, &kb, tenant.ID)
	require.NoError(t, err)
	r := &knowledgeRepository{db: db}
	return r, &k, ctx
}
