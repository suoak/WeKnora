package repository

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestPublishedSnapshotSetPostgresLiveEquivalence(t *testing.T) {
	dsn := os.Getenv("PORTAL_SET_PROOF_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("disposable set-proof PostgreSQL not configured")
	}
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	require.Contains(t, []string{"localhost", "127.0.0.1"}, u.Hostname())
	require.Equal(t, "/portal_set_proof_test", u.Path, "this test only accepts its disposable local database")
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = pool.Close() })
	schema := fmt.Sprintf("set_proof_%d", time.Now().UnixNano())
	require.NoError(t, db.Exec("CREATE SCHEMA "+schema).Error)
	t.Cleanup(func() { require.NoError(t, db.Exec("DROP SCHEMA "+schema+" CASCADE").Error) })
	require.NoError(t, db.Exec("SET search_path TO "+schema).Error)
	for _, q := range []string{
		`CREATE TABLE users(id VARCHAR(36) PRIMARY KEY,is_active BOOLEAN,deleted_at TIMESTAMPTZ)`,
		`INSERT INTO users VALUES ('A',true,NULL)`,
		`CREATE TABLE tenants(id INTEGER PRIMARY KEY,status TEXT,updated_at TIMESTAMPTZ,deleted_at TIMESTAMPTZ)`,
		`INSERT INTO tenants VALUES (99,'active','2026-10-20',NULL)`,
		`CREATE TABLE knowledge_bases(id VARCHAR(36) PRIMARY KEY,tenant_id INTEGER,type TEXT,
		 is_temporary BOOLEAN,updated_at TIMESTAMPTZ,deleted_at TIMESTAMPTZ)`,
		`INSERT INTO knowledge_bases VALUES ('public-kb',99,'document',false,'2026-10-20',NULL),
		 ('empty-kb',99,'document',false,'2026-10-20',NULL)`,
		`CREATE TABLE knowledges(id VARCHAR(36) PRIMARY KEY,tenant_id INTEGER,knowledge_base_id VARCHAR(36),
		 type TEXT,parse_status TEXT,enable_status TEXT,channel TEXT,updated_at TIMESTAMPTZ,deleted_at TIMESTAMPTZ)`,
		`INSERT INTO knowledges VALUES ('doc',99,'public-kb','file','completed','enabled','web','2026-10-20',NULL)`,
		`CREATE TABLE chunks(id TEXT PRIMARY KEY,knowledge_id TEXT,content_revision INTEGER,
		 updated_at TIMESTAMPTZ,is_enabled BOOLEAN,deleted_at TIMESTAMPTZ)`,
		`INSERT INTO chunks VALUES ('chunk','doc',1,'2026-10-20',true,NULL)`,
		`CREATE TABLE tenant_api_keys(id BIGINT PRIMARY KEY,owner_user_id TEXT,scope_type TEXT,
		 capabilities JSONB,revoked_at TIMESTAMPTZ,expires_at TIMESTAMPTZ,full_access BOOLEAN)`,
		`INSERT INTO tenant_api_keys VALUES (1,'A','user_mcp','["retrieve","enterprise_retrieve"]',NULL,NULL,false)`,
		`CREATE TABLE tenant_portal_configs(tenant_id INTEGER PRIMARY KEY,status TEXT)`,
		`INSERT INTO tenant_portal_configs VALUES (99,'published')`,
	} {
		require.NoError(t, db.Exec(q).Error)
	}
	for _, name := range []string{"003034_enterprise_publication", "003035_document_access"} {
		migration, err := os.ReadFile("../../../migrations/versioned/" + name + ".up.sql")
		require.NoError(t, err)
		require.NoError(t, db.Exec(string(migration)).Error)
	}
	repo := NewEnterpriseAccessRepository(db)
	check := func() map[string]*types.EnterpriseReadSnapshot {
		t.Helper()
		got, err := repo.LoadPublishedDocumentReadSnapshots(
			context.Background(),
			"A",
			1,
			[]string{"public-kb", "empty-kb"},
		)
		require.NoError(t, err)
		for id, row := range got {
			want, err := repo.LoadPublishedDocumentReadSnapshot(context.Background(), "A", 1, id)
			require.NoError(t, err)
			require.Equal(t, want, row)
		}
		return got
	}
	before := check()
	for _, q := range []string{
		`UPDATE chunks SET content_revision=content_revision+1 WHERE id='chunk'`,
		`UPDATE tenant_api_keys SET revoked_at=clock_timestamp() WHERE id=1`,
		`UPDATE tenant_portal_configs SET status='draft' WHERE tenant_id=99`,
		`UPDATE users SET is_active=false WHERE id='A'`,
	} {
		require.NoError(t, db.Exec(q).Error)
		check()
	}
	after := check()
	require.NotEqual(t, before["public-kb"].Documents[0].CurrentVersion, after["public-kb"].Documents[0].CurrentVersion)
}

type proofQueryCount struct {
	logger.Interface
	calls atomic.Int64
}

func (l *proofQueryCount) Trace(_ context.Context, _ time.Time, _ func() (string, int64), _ error) {
	l.calls.Add(1)
}

func TestPublishedSnapshotSetSQLScalesByBatchInsteadOfKB(t *testing.T) {
	f := newEnterpriseFixture(t)
	ids := []string{"public-kb"}
	for i := 1; i < 71; i++ {
		id := fmt.Sprintf("batch-kb-%03d", i)
		require.NoError(
			t,
			f.db.Exec(
				`INSERT INTO knowledge_bases VALUES (?,99,'document',false,'2026-10-20 00:00:00',NULL)`,
				id,
			).Error,
		)
		ids = append(ids, id)
	}
	counts := &proofQueryCount{Interface: logger.Default}
	f.repo.db = f.db.Session(&gorm.Session{Logger: counts})
	var oneSet int64
	for _, n := range []int{1, 10, 30, 71} {
		counts.calls.Store(0)
		_, err := f.repo.LoadPublishedDocumentReadSnapshots(context.Background(), "A", 1, ids[:n])
		require.NoError(t, err)
		setCalls := counts.calls.Load()
		if n == 1 {
			oneSet = setCalls
		}
		require.Equal(t, oneSet, setCalls, "set SQL count is independent of KB count below document batch limit")
		counts.calls.Store(0)
		for _, id := range ids[:n] {
			_, err := f.repo.LoadPublishedDocumentReadSnapshot(context.Background(), "A", 1, id)
			require.NoError(t, err)
		}
		atomicCalls := counts.calls.Load()
		t.Logf("synthetic KBs=%d atomic statements=%d set statements=%d", n, atomicCalls, setCalls)
		if n == 71 {
			require.Less(t, setCalls*10, atomicCalls)
		}
	}
}

func TestPublishedSnapshotSetMatchesAtomicReadsAndLiveMutations(t *testing.T) {
	f := newEnterpriseFixture(t)
	f.approveClean(t)
	ctx := enterpriseUserContext("A", 1, true)
	ids := []string{"public-kb", "unapproved", "public-kb"}
	check := func() map[string]*types.EnterpriseReadSnapshot {
		t.Helper()
		set, err := f.repo.LoadPublishedDocumentReadSnapshots(ctx, "A", 1, ids)
		require.NoError(t, err)
		require.Len(t, set, 2)
		for id, got := range set {
			want, err := f.repo.LoadPublishedDocumentReadSnapshot(ctx, "A", 1, id)
			require.NoError(t, err)
			require.Equal(t, want, got, "set metadata must preserve the existing policy/version wire representation")
		}
		return set
	}
	before := check()
	for _, statement := range []string{
		`UPDATE chunks SET content='changed without timestamp',content_revision=content_revision+1 WHERE id='chunk'`,
		`UPDATE knowledges SET enable_status='disabled' WHERE id='doc'`,
		`UPDATE tenant_portal_configs SET status='draft' WHERE tenant_id=99`,
		`UPDATE tenant_api_keys SET revoked_at=CURRENT_TIMESTAMP WHERE id=1`,
		`UPDATE users SET is_active=false WHERE id='A'`,
	} {
		require.NoError(t, f.db.Exec(statement).Error)
		check()
	}
	after := check()
	require.NotEqual(t, before["public-kb"].Documents[0].CurrentVersion, after["public-kb"].Documents[0].CurrentVersion)
	require.Nil(t, before["public-kb"].Credential.RevokedAt, "later set reads must not mutate prior facts")
	require.NotNil(t, after["public-kb"].Credential.RevokedAt)
	require.False(t, after["public-kb"].PortalPublished)
	require.False(t, after["public-kb"].UserActive)
}

func TestPublishedSnapshotSetOwnsMutableFactsBetweenKBs(t *testing.T) {
	f := newEnterpriseFixture(t)
	f.approveClean(t)
	rows, err := f.repo.LoadPublishedDocumentReadSnapshots(context.Background(), "A", 1,
		[]string{"public-kb", "unapproved"})
	require.NoError(t, err)
	first, other := rows["public-kb"], rows["unapproved"]
	*first.Credential.OwnerUserID = "mutated"
	first.Credential.Capabilities[0] = "mutated"
	*first.Space.ReviewedBy = "mutated"
	*first.Space.ReviewedAt = first.Space.ReviewedAt.Add(time.Hour)
	require.Equal(t, "A", *other.Credential.OwnerUserID)
	require.Equal(t, "retrieve", other.Credential.Capabilities[0])
	require.Equal(t, "reviewer", *other.Space.ReviewedBy)
	require.NotEqual(t, *first.Space.ReviewedAt, *other.Space.ReviewedAt)
}

func TestPublishedSnapshotSetPreservesIsolationAndFailsClosed(t *testing.T) {
	f := newEnterpriseFixture(t)
	ctx := context.Background()
	for _, ids := range [][]string{{"missing"}, {"public-kb", "missing"}, {""}} {
		set, err := f.repo.LoadPublishedDocumentReadSnapshots(ctx, "A", 1, ids)
		require.Error(t, err)
		require.Nil(t, set)
	}
	require.NoError(t, f.db.Exec(`UPDATE knowledges SET tenant_id=1 WHERE id='doc'`).Error)
	set, err := f.repo.LoadPublishedDocumentReadSnapshots(ctx, "A", 1, []string{"public-kb"})
	require.Error(t, err)
	require.Nil(t, set, "a corrupt document must not cross the KB/space relation")
}

func TestPublishedSnapshotSetRetainsPersistedPrivateOwnerGuard(t *testing.T) {
	f := newEnterpriseFixture(t)
	require.NoError(t, f.db.Exec(`CREATE TABLE feishu_private_kbs(kb_id TEXT PRIMARY KEY,owner_id TEXT)`).Error)
	require.NoError(t, f.db.Exec(`INSERT INTO feishu_private_kbs VALUES ('public-kb','B')`).Error)
	f.repo.db = types.EnablePrivateKBGuards(f.db)
	ctx := context.WithValue(enterpriseUserContext("A", 1, true), types.UserIDContextKey, "A")
	set, err := f.repo.LoadPublishedDocumentReadSnapshots(ctx, "A", 1, []string{"public-kb"})
	require.ErrorIs(t, err, types.ErrPrivateKnowledgeBase)
	require.Nil(t, set)
	ctx = context.WithValue(enterpriseUserContext("B", 4, true), types.UserIDContextKey, "B")
	set, err = f.repo.LoadPublishedDocumentReadSnapshots(ctx, "B", 4, []string{"public-kb"})
	require.NoError(t, err)
	require.Len(t, set, 1)
}

func TestPublishedSnapshotSetParentVersionMatchesCanonicalHash(t *testing.T) {
	f := newEnterpriseFixture(t)
	// Includes the empty KB wire representation and approvals at both levels.
	for _, target := range []types.EnterprisePolicyTarget{
		{Kind: "space", ID: "99"}, {Kind: "kb", ID: "public-kb"}, {Kind: "kb", ID: "unapproved"},
	} {
		want, _, err := resourceVersion(f.db, target)
		require.NoError(t, err)
		var children []map[string]interface{}
		kb := ""
		if target.Kind == "kb" {
			kb = target.ID
			require.NoError(
				t,
				f.db.Table("knowledges").
					Select("id,tenant_id").
					Where("knowledge_base_id=? AND deleted_at IS NULL", kb).
					Order("id").
					Find(&children).
					Error,
			)
		}
		// Read the exact timestamps from the source rather than reconstructing.
		var timestamp struct{ UpdatedAt time.Time }
		table, id := "tenants", "99"
		if kb != "" {
			table, id = "knowledge_bases", kb
		}
		require.NoError(t, f.db.Table(table).Select("updated_at").Where("id=?", id).Take(&timestamp).Error)
		got, err := publishedParentVersion(target, 99, kb, timestamp.UpdatedAt, children)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
}
