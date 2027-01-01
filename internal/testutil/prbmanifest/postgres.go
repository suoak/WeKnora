//go:build prb_manifest_postgres

package prbmanifest

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

//go:embed schema.sql
var fixtureDDL string

type PostgresFixture struct {
	DB            *gorm.DB
	Schema, Token string
}

// Open never connects before validating the isolated DSN, and sets search_path
// on EVERY pooled connection via pgx RuntimeParams, not one SET on a random Conn.
func Open(t *testing.T) *PostgresFixture {
	t.Helper()
	dsn := os.Getenv(PostgresDSNEnv)
	if err := ValidateDSN(dsn); err != nil {
		t.Fatal(err)
	}
	config, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal("isolated PostgreSQL configuration rejected")
	}
	admin := stdlib.OpenDB(*config)
	admin.SetMaxOpenConns(2)
	t.Cleanup(func() { _ = admin.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var version int
	if admin.QueryRowContext(ctx, "SELECT current_setting('server_version_num')::int").Scan(&version) != nil || version < 170000 || version >= 180000 {
		t.Fatal("isolated PG17 is required")
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		t.Fatal("fixture entropy unavailable")
	}
	schema := "prb_" + hex.EncodeToString(random[:])
	if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal("fixture role cannot create isolated schema")
	}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if _, err := admin.ExecContext(cleanup, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error("owned fixture schema cleanup failed")
		}
	})
	config.RuntimeParams["search_path"] = schema + ",public"
	pool := stdlib.OpenDB(*config)
	pool.SetMaxOpenConns(4)
	pool.SetMaxIdleConns(2)
	t.Cleanup(func() { _ = pool.Close() })
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: pool}), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal("isolated GORM connection unavailable")
	}
	f := &PostgresFixture{DB: db, Schema: schema, Token: "mcp_fixture_" + hex.EncodeToString(random[:])}
	for _, statement := range strings.Split(fixtureDDL, "\n-- statement\n") {
		f.Exec(t, statement)
	}
	db = types.EnableLegacyReadGuards(db)
	db = types.EnablePrivateKBGuards(db)
	db, err = types.EnableEvaluationCorpusGuards(db)
	if err != nil {
		t.Fatal("fixture evaluation guards unavailable")
	}
	db, err = types.EnableAssetLifecycleGuards(db)
	if err != nil {
		t.Fatal("fixture lifecycle guards unavailable")
	}
	f.DB = db
	f.Exec(t, `INSERT INTO tenants(id,name) VALUES(1,'Caller'),(99,'Published');INSERT INTO users(id,username,email,tenant_id) VALUES('alice','alice','alice@fixture.invalid',1);INSERT INTO tenant_members(user_id,tenant_id) VALUES('alice',1);INSERT INTO tenant_portal_configs(tenant_id) VALUES(99)`)
	digest := sha256.Sum256([]byte(f.Token))
	f.Exec(t, `INSERT INTO tenant_api_keys(id,owner_user_id,key_hash) VALUES(1,'alice',?)`, hex.EncodeToString(digest[:]))
	f.Exec(t, `INSERT INTO api_key_tenant_scopes(api_key_id,tenant_id) VALUES(1,1)`)
	return f
}

func (f *PostgresFixture) Exec(t *testing.T, q string, args ...any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := f.DB.WithContext(ctx).Exec(q, args...).Error; err != nil {
		t.Fatalf("synthetic fixture statement failed (%T)", err)
	}
}
func (f *PostgresFixture) SeedKB(t *testing.T, kb string, n int) {
	t.Helper()
	if n < 0 || n > 9886 {
		t.Fatal("fixture size outside approved bound")
	}
	f.Exec(t, `INSERT INTO knowledge_bases(id,tenant_id,name) VALUES(?,99,?)`, kb, kb)
	f.Exec(t, `INSERT INTO knowledges(id,tenant_id,knowledge_base_id,title,file_name)
 SELECT ?||'-d-'||lpad(n::text,5,'0'),99,?,'ordinary '||n, 'file-'||n||'.md' FROM generate_series(1,?)n`, kb, kb, n)
}
func Doc(kb string, n int) string { return fmt.Sprintf("%s-d-%05d", kb, n) }

// Extensions must be installed by the isolated job's bootstrap administrator,
// not by the fixture login. Missing native resources fail, never skip.
func (f *PostgresFixture) Index(t *testing.T) {
	t.Helper()
	var extensions int64
	if f.DB.Raw("SELECT count(*) FROM pg_extension WHERE extname IN ('vector','pg_search')").Scan(&extensions).Error != nil || extensions != 2 {
		t.Fatal("isolated PG17 requires vector and pg_search extensions")
	}
	f.Exec(t, `CREATE TABLE embeddings(id serial PRIMARY KEY,source_id varchar(64) NOT NULL,source_type int NOT NULL,chunk_id varchar(64),knowledge_id varchar(64),knowledge_base_id varchar(64),tag_id text DEFAULT '',content text,dimension int NOT NULL DEFAULT 3,embedding halfvec,is_enabled boolean DEFAULT true,created_at timestamptz DEFAULT now(),updated_at timestamptz DEFAULT now(),UNIQUE(source_id,source_type))`)
	f.Exec(t, `INSERT INTO embeddings(source_id,source_type,chunk_id,knowledge_id,knowledge_base_id,content,embedding) SELECT id,0,id,knowledge_id,knowledge_base_id,content,'[1,0,0]'::halfvec FROM chunks`)
	f.Exec(t, `CREATE INDEX fixture_bm25 ON embeddings USING bm25(id,knowledge_base_id,content,knowledge_id,chunk_id) WITH(key_field='id',text_fields='{"content":{"tokenizer":{"type":"chinese_lindera"}}}')`)
}
func (f *PostgresFixture) Context() context.Context {
	ctx := types.WithPrincipal(context.Background(), types.Principal{Type: types.PrincipalWebUser, ID: "alice"})
	ctx = types.WithCaller(ctx, types.Caller{UserID: "alice", TenantID: 1, Role: types.TenantRoleViewer})
	return types.WithTenantAPIKeyScope(ctx, types.TenantAPIKeyScope{KeyID: 1, ScopeType: types.APIKeyScopeUserMCP, Capabilities: types.StringArray{"retrieve", "enterprise_retrieve"}})
}
