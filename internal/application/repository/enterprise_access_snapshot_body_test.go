package repository

// These SQLite tests compare the ordinary snapshot wrapper with the unexported
// read-body helper invoked on caller-owned test transactions. They are unit
// parity/transport evidence only: they do not attest production transaction
// provenance and do not execute PostgreSQL xmin queries.

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

type b1RecordedTxOptions struct {
	Set       bool
	Isolation sql.IsolationLevel
	ReadOnly  bool
}

type b1TxSnapshot struct {
	BeginCalls    int
	CommitCalls   int
	RollbackCalls int
	Options       []b1RecordedTxOptions
	SQLs          []string
}

type b1TxObserver struct {
	mu            sync.Mutex
	beginCalls    int
	commitCalls   int
	rollbackCalls int
	options       []b1RecordedTxOptions
	sqls          []string
}

func (o *b1TxObserver) recordBegin(opts *sql.TxOptions) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.beginCalls++
	recorded := b1RecordedTxOptions{}
	if opts != nil {
		recorded = b1RecordedTxOptions{Set: true, Isolation: opts.Isolation, ReadOnly: opts.ReadOnly}
	}
	o.options = append(o.options, recorded)
}

func (o *b1TxObserver) recordSQL(query string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.sqls = append(o.sqls, query)
}

func (o *b1TxObserver) recordCommit() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.commitCalls++
}

func (o *b1TxObserver) recordRollback() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.rollbackCalls++
}

func (o *b1TxObserver) snapshot() b1TxSnapshot {
	o.mu.Lock()
	defer o.mu.Unlock()
	return b1TxSnapshot{
		BeginCalls:    o.beginCalls,
		CommitCalls:   o.commitCalls,
		RollbackCalls: o.rollbackCalls,
		Options:       append([]b1RecordedTxOptions(nil), o.options...),
		SQLs:          append([]string(nil), o.sqls...),
	}
}

func (o *b1TxObserver) reset() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.beginCalls, o.commitCalls, o.rollbackCalls = 0, 0, 0
	o.options = nil
	o.sqls = nil
}

type b1ObservedDB struct {
	*sql.DB
	obs *b1TxObserver
}

func (p *b1ObservedDB) GetDBConn() (*sql.DB, error) { return p.DB, nil }

func (p *b1ObservedDB) BeginTx(ctx context.Context, opts *sql.TxOptions) (gorm.ConnPool, error) {
	p.obs.recordBegin(opts)
	tx, err := p.DB.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &b1ObservedTx{Tx: tx, obs: p.obs}, nil
}

type b1ObservedTx struct {
	*sql.Tx
	obs *b1TxObserver
}

func (tx *b1ObservedTx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	tx.obs.recordSQL(query)
	return tx.Tx.ExecContext(ctx, query, args...)
}

func (tx *b1ObservedTx) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	tx.obs.recordSQL(query)
	return tx.Tx.QueryContext(ctx, query, args...)
}

func (tx *b1ObservedTx) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	tx.obs.recordSQL(query)
	return tx.Tx.QueryRowContext(ctx, query, args...)
}

func (tx *b1ObservedTx) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	tx.obs.recordSQL(query)
	return tx.Tx.PrepareContext(ctx, query)
}

func (tx *b1ObservedTx) Commit() error {
	tx.obs.recordCommit()
	return tx.Tx.Commit()
}

func (tx *b1ObservedTx) Rollback() error {
	tx.obs.recordRollback()
	return tx.Tx.Rollback()
}

var (
	_ gorm.ConnPool         = (*b1ObservedTx)(nil)
	_ gorm.TxCommitter      = (*b1ObservedTx)(nil)
	_ gorm.ConnPool         = (*b1ObservedDB)(nil)
	_ gorm.ConnPoolBeginner = (*b1ObservedDB)(nil)
	_ gorm.GetDBConnector   = (*b1ObservedDB)(nil)
)

type b1RecordedStatement struct {
	SQL          string
	RowsAffected int64
	Err          error
}

type b1StatementRecorder struct {
	mu         sync.Mutex
	statements []b1RecordedStatement
}

func (r *b1StatementRecorder) add(statement b1RecordedStatement) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.statements = append(r.statements, statement)
}

func (r *b1StatementRecorder) snapshot() []b1RecordedStatement {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]b1RecordedStatement(nil), r.statements...)
}

func (r *b1StatementRecorder) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.statements = nil
}

type b1RecordingLogger struct {
	gormlogger.Interface
	rec *b1StatementRecorder
}

func (l *b1RecordingLogger) LogMode(level gormlogger.LogLevel) gormlogger.Interface {
	return &b1RecordingLogger{Interface: l.Interface.LogMode(level), rec: l.rec}
}

func (l *b1RecordingLogger) Trace(ctx context.Context, begin time.Time, fc func() (string, int64), err error) {
	if l.rec == nil {
		l.Interface.Trace(ctx, begin, fc, err)
		return
	}
	sqlText, rows := fc()
	l.rec.add(b1RecordedStatement{SQL: sqlText, RowsAffected: rows, Err: err})
	l.Interface.Trace(ctx, begin, func() (string, int64) { return sqlText, rows }, err)
}

func b1IsTransactionControl(sqlText string) bool {
	upper := strings.ToUpper(strings.TrimSpace(sqlText))
	for _, prefix := range []string{"BEGIN", "COMMIT", "END", "ROLLBACK", "SAVEPOINT", "RELEASE"} {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	return strings.Contains(upper, "SAVEPOINT")
}

var b1EnterpriseFixtureDDL = []string{
	`CREATE TABLE schema_migrations (version BIGINT PRIMARY KEY, dirty BOOLEAN NOT NULL)`,
	`INSERT INTO schema_migrations VALUES (3033,false)`,
	`CREATE TABLE users (id TEXT PRIMARY KEY,is_active BOOLEAN NOT NULL,deleted_at DATETIME)`,
	`INSERT INTO users VALUES ('A',true,NULL),('B',true,NULL),('C',true,NULL),('owner',true,NULL),('reviewer',true,NULL)`,
	`CREATE TABLE tenants (id INTEGER PRIMARY KEY,status TEXT,updated_at DATETIME,deleted_at DATETIME)`,
	`INSERT INTO tenants VALUES (1,'active','2026-10-20 00:00:00',NULL),(99,'active','2026-10-20 00:00:00',NULL)`,
	`CREATE TABLE tenant_members (tenant_id INTEGER,user_id TEXT,status TEXT,role TEXT)`,
	`INSERT INTO tenant_members VALUES (99,'B','active','viewer')`,
	`CREATE TABLE tenant_portal_configs (tenant_id INTEGER PRIMARY KEY,status TEXT)`,
	`INSERT INTO tenant_portal_configs VALUES (99,'published')`,
	`CREATE TABLE knowledge_bases (id TEXT PRIMARY KEY,tenant_id INTEGER,type TEXT,is_temporary BOOLEAN,updated_at DATETIME,deleted_at DATETIME)`,
	`INSERT INTO knowledge_bases VALUES ('public-kb',99,'document',false,'2026-10-20 00:00:00',NULL),('unapproved',99,'document',false,'2026-10-20 00:00:00',NULL)`,
	`CREATE TABLE knowledges (id TEXT PRIMARY KEY,tenant_id INTEGER,knowledge_base_id TEXT,type TEXT,parse_status TEXT,enable_status TEXT,channel TEXT,updated_at DATETIME,deleted_at DATETIME)`,
	`INSERT INTO knowledges VALUES ('doc',99,'public-kb','file','completed','enabled','web','2026-10-20 00:00:00',NULL)`,
	`CREATE TABLE chunks (id TEXT PRIMARY KEY,tenant_id INTEGER,knowledge_base_id TEXT,knowledge_id TEXT,content TEXT,content_revision INTEGER,is_enabled BOOLEAN,chunk_type TEXT,chunk_index INTEGER,updated_at DATETIME,deleted_at DATETIME)`,
	`INSERT INTO chunks VALUES ('chunk',99,'public-kb','doc','Synthetic approved knowledge: ERR_M2_42',1,true,'text',0,'2026-10-20 00:00:00',NULL)`,
	`CREATE TABLE tenant_api_keys (id INTEGER PRIMARY KEY,owner_user_id TEXT,scope_type TEXT,capabilities TEXT,revoked_at DATETIME,expires_at DATETIME,full_access BOOLEAN)`,
	`INSERT INTO tenant_api_keys VALUES (1,'A','user_mcp','["retrieve","enterprise_retrieve"]',NULL,NULL,false),(2,'C','user_mcp','["retrieve","enterprise_retrieve"]',NULL,NULL,false),(3,'A','user_mcp','["retrieve"]',NULL,NULL,false),(4,'B','user_mcp','["retrieve","enterprise_retrieve"]',NULL,NULL,false)`,
}

func newB1InstrumentedFixture(t *testing.T) (*enterpriseFixture, *b1TxObserver, *b1StatementRecorder) {
	t.Helper()
	var (
		obs = &b1TxObserver{}
		rec = &b1StatementRecorder{}
	)
	raw, err := sql.Open(sqlite.DriverName, filepath.Join(t.TempDir(), "synthetic.sqlite")+"?_foreign_keys=on&_busy_timeout=5000")
	require.NoError(t, err)
	raw.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = raw.Close() })
	db, err := gorm.Open(sqlite.New(sqlite.Config{
		DriverName: sqlite.DriverName,
		Conn:       &b1ObservedDB{DB: raw, obs: obs},
	}), &gorm.Config{Logger: &b1RecordingLogger{Interface: gormlogger.Default.LogMode(gormlogger.Silent), rec: rec}})
	require.NoError(t, err)
	for _, q := range b1EnterpriseFixtureDDL {
		require.NoError(t, db.Exec(q).Error, q)
	}
	require.NoError(t, db.AutoMigrate(&types.AuditLog{}))
	enterpriseMigration(t, db, "up")
	documentMigration(t, db, "sqlite", "up")
	f := &enterpriseFixture{
		db:        db,
		repo:      NewEnterpriseAccessRepository(db),
		employees: &syntheticEnterpriseDirectory{active: true},
	}
	obs.reset()
	rec.reset()
	return f, obs, rec
}

func b1OwnedTxSnapshot(
	t *testing.T, repo *EnterpriseAccessRepository, ctx context.Context,
	userID string, keyID uint64, kbID string, publicOnly, published bool,
) (*types.EnterpriseReadSnapshot, error) {
	t.Helper()
	tx := repo.db.WithContext(ctx).Begin(&sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	require.NoError(t, tx.Error)
	snapshot, err := repo.readSnapshotModeOnOwnedTx(ctx, tx, userID, keyID, kbID, publicOnly, published)
	require.NoError(t, tx.Rollback().Error)
	return snapshot, err
}

func b1PrivateContext(user string, key uint64) context.Context {
	return context.WithValue(enterpriseUserContext(user, key, true), types.UserIDContextKey, user)
}

func TestReadSnapshotModeOnOwnedTxMatchesOrdinaryWrapper(t *testing.T) {
	t.Run("approved_credential_policies_and_documents", func(t *testing.T) {
		f := newEnterpriseFixture(t)
		f.approveClean(t)
		ctx := enterpriseUserContext("A", 1, true)
		type mode struct {
			name              string
			publicOnly        bool
			published         bool
			wrapper           func(context.Context) (*types.EnterpriseReadSnapshot, error)
			expectVersionKind string
		}
		modes := []mode{
			{
				name: "document", publicOnly: false, published: false,
				wrapper: func(ctx context.Context) (*types.EnterpriseReadSnapshot, error) {
					return f.repo.LoadDocumentReadSnapshot(ctx, "A", 1, "public-kb")
				},
			},
			{
				name: "public_only", publicOnly: true, published: false,
				wrapper: func(ctx context.Context) (*types.EnterpriseReadSnapshot, error) {
					return f.repo.LoadEnterpriseReadSnapshot(ctx, "A", 1, "public-kb")
				},
			},
			{
				name: "published", publicOnly: false, published: true, expectVersionKind: "published-epoch-v1:",
				wrapper: func(ctx context.Context) (*types.EnterpriseReadSnapshot, error) {
					return f.repo.LoadPublishedDocumentReadSnapshot(ctx, "A", 1, "public-kb")
				},
			},
		}
		var canonical *types.EnterpriseReadSnapshot
		for _, m := range modes {
			t.Run(m.name, func(t *testing.T) {
				direct, err := b1OwnedTxSnapshot(t, f.repo, ctx, "A", 1, "public-kb", m.publicOnly, m.published)
				require.NoError(t, err)
				require.NotNil(t, direct)
				wrapper, err := m.wrapper(ctx)
				require.NoError(t, err)
				require.Equal(t, wrapper, direct)
				require.Equal(t, "A", direct.UserID)
				require.Equal(t, "public-kb", direct.KBID)
				require.True(t, direct.UserActive)
				require.Equal(t, uint64(99), direct.TenantID)
				require.True(t, direct.TenantActive)
				require.True(t, direct.PortalPublished)
				require.NotNil(t, direct.Credential.OwnerUserID)
				require.Equal(t, "A", *direct.Credential.OwnerUserID)
				require.Contains(t, direct.Credential.Capabilities, "enterprise_retrieve")
				require.Equal(t, types.EnterprisePolicyApproved, direct.Space.State)
				require.Equal(t, types.EnterprisePolicyApproved, direct.KB.State)
				require.Len(t, direct.Documents, 1)
				require.Equal(t, "doc", direct.Documents[0].ID)
				require.Equal(t, types.EnterprisePolicyApproved, direct.Documents[0].State)
				if m.expectVersionKind != "" {
					require.True(t, strings.HasPrefix(direct.Documents[0].CurrentVersion, m.expectVersionKind))
				} else {
					require.False(t, strings.HasPrefix(direct.Documents[0].CurrentVersion, "published-epoch-v1:"))
				}
				if m.name == "document" {
					canonical = direct
				}
				if m.name == "published" {
					require.NotEqual(t, canonical.Documents[0].CurrentVersion, direct.Documents[0].CurrentVersion)
				}
			})
		}
		t.Run("published_candidate_versions_sqlite", func(t *testing.T) {
			ctx := access.WithPortalCandidateVersions(ctx)
			wrapper, err := f.repo.LoadPublishedDocumentReadSnapshot(ctx, "A", 1, "public-kb")
			require.NoError(t, err)
			direct, err := b1OwnedTxSnapshot(t, f.repo, ctx, "A", 1, "public-kb", false, true)
			require.NoError(t, err)
			require.Equal(t, wrapper, direct)
			require.Empty(t, direct.CandidateEpoch)
			require.True(t, strings.HasPrefix(direct.Documents[0].CurrentVersion, "published-epoch-v1:"))
		})
	})

	t.Run("public_key_required_without_credential", func(t *testing.T) {
		f := newEnterpriseFixture(t)
		ctx := enterpriseUserContext("A", 0, true)
		wrapper, err := f.repo.LoadEnterpriseReadSnapshot(ctx, "A", 0, "public-kb")
		require.Error(t, err)
		require.Nil(t, wrapper)
		direct, directErr := b1OwnedTxSnapshot(t, f.repo, ctx, "A", 0, "public-kb", true, false)
		require.Error(t, directErr)
		require.Nil(t, direct)
		require.Equal(t, "public key required", directErr.Error())
		require.EqualError(t, directErr, err.Error())
	})

	t.Run("missing_rows_keep_dependency_errors", func(t *testing.T) {
		f := newEnterpriseFixture(t)
		for _, tc := range []struct {
			name string
			ctx  context.Context
			user string
			kb   string
		}{
			{name: "missing_user", ctx: enterpriseUserContext("missing", 1, true), user: "missing", kb: "public-kb"},
			{name: "missing_kb", ctx: enterpriseUserContext("A", 1, true), user: "A", kb: "missing-kb"},
			{name: "inactive_tenant_anchor", ctx: enterpriseUserContext("A", 1, true), user: "A", kb: "unapproved-but-tenant-disabled"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if tc.name == "inactive_tenant_anchor" {
					require.NoError(t, f.db.Exec(`INSERT INTO knowledge_bases VALUES ('inactive-kb',99,'document',false,'2026-10-20 00:00:00',NULL)`).Error)
					require.NoError(t, f.db.Exec(`UPDATE tenants SET status='disabled' WHERE id=99`).Error)
					tc.kb = "inactive-kb"
				}
				wrapper, err := f.repo.LoadDocumentReadSnapshot(tc.ctx, tc.user, 1, tc.kb)
				require.Error(t, err)
				require.Nil(t, wrapper)
				require.ErrorIs(t, err, gorm.ErrRecordNotFound)
				direct, directErr := b1OwnedTxSnapshot(t, f.repo, tc.ctx, tc.user, 1, tc.kb, false, false)
				require.Error(t, directErr)
				require.Nil(t, direct)
				require.ErrorIs(t, directErr, gorm.ErrRecordNotFound)
				require.EqualError(t, directErr, err.Error())
			})
		}
	})

	t.Run("invalid_credential_json_is_strict", func(t *testing.T) {
		f := newEnterpriseFixture(t)
		require.NoError(t, f.db.Exec(`UPDATE tenant_api_keys SET capabilities='not-json' WHERE id=1`).Error)
		ctx := enterpriseUserContext("A", 1, true)
		wrapper, err := f.repo.LoadDocumentReadSnapshot(ctx, "A", 1, "public-kb")
		require.Error(t, err)
		require.Nil(t, wrapper)
		direct, directErr := b1OwnedTxSnapshot(t, f.repo, ctx, "A", 1, "public-kb", false, false)
		require.Error(t, directErr)
		require.Nil(t, direct)
		require.EqualError(t, directErr, err.Error())
	})

	t.Run("resource_conflict_pending_and_public_denial", func(t *testing.T) {
		for _, tc := range []struct {
			name             string
			mutation         string
			policyConflict   bool
			pendingSpace     bool
			pendingKB        bool
			documentChanged  bool
			publicStillValid bool
		}{
			{
				name:           "tenant_updated",
				mutation:       `UPDATE tenants SET updated_at='2026-10-21 00:00:00' WHERE id=99`,
				policyConflict: true,
				pendingSpace:   true,
			},
			{
				name:           "kb_updated",
				mutation:       `UPDATE knowledge_bases SET updated_at='2026-10-21 00:00:00' WHERE id='public-kb'`,
				policyConflict: true,
				pendingKB:      true,
			},
			{
				name:            "knowledge_updated_changes_document_version_only",
				mutation:        `UPDATE knowledges SET updated_at='2026-10-21 00:00:00' WHERE id='doc'`,
				documentChanged: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newEnterpriseFixture(t)
				f.approveClean(t)
				before, err := b1OwnedTxSnapshot(t, f.repo, enterpriseUserContext("A", 1, true), "A", 1, "public-kb", false, false)
				require.NoError(t, err)
				require.NoError(t, f.db.Exec(tc.mutation).Error)
				ctx := enterpriseUserContext("A", 1, true)

				wrapper, err := f.repo.LoadEnterpriseReadSnapshot(ctx, "A", 1, "public-kb")
				direct, directErr := b1OwnedTxSnapshot(t, f.repo, ctx, "A", 1, "public-kb", true, false)
				if tc.policyConflict {
					require.ErrorIs(t, err, types.ErrEnterprisePolicyConflict)
					require.Nil(t, wrapper)
					require.ErrorIs(t, directErr, types.ErrEnterprisePolicyConflict)
					require.Nil(t, direct)
					require.EqualError(t, directErr, err.Error())
				} else {
					require.NoError(t, err)
					require.NoError(t, directErr)
					require.Equal(t, wrapper, direct)
				}

				docWrapper, err := f.repo.LoadDocumentReadSnapshot(ctx, "A", 1, "public-kb")
				require.NoError(t, err)
				docDirect, err := b1OwnedTxSnapshot(t, f.repo, ctx, "A", 1, "public-kb", false, false)
				require.NoError(t, err)
				require.Equal(t, docWrapper, docDirect)
				if tc.pendingSpace {
					require.Equal(t, types.EnterprisePolicyPending, docDirect.Space.State)
					require.Equal(t, types.EnterprisePolicyApproved, docDirect.KB.State)
				} else if tc.pendingKB {
					require.Equal(t, types.EnterprisePolicyApproved, docDirect.Space.State)
					require.Equal(t, types.EnterprisePolicyPending, docDirect.KB.State)
				} else {
					require.Equal(t, types.EnterprisePolicyApproved, docDirect.Space.State)
					require.Equal(t, types.EnterprisePolicyApproved, docDirect.KB.State)
				}
				if tc.documentChanged {
					require.NotEqual(t, before.Documents[0].CurrentVersion, docDirect.Documents[0].CurrentVersion)
				} else {
					require.Equal(t, before.Documents[0].CurrentVersion, docDirect.Documents[0].CurrentVersion)
				}
				// The public reader still refuses changed resources or documents.
				_, err = f.reader.Authorize(ctx, "public-kb")
				require.Error(t, err)
			})
		}
	})

	t.Run("private_guard_denial_and_owner_parity", func(t *testing.T) {
		f := newEnterpriseFixture(t)
		require.NoError(t, f.db.Exec(`CREATE TABLE feishu_private_kbs(kb_id TEXT PRIMARY KEY,owner_id TEXT)`).Error)
		require.NoError(t, f.db.Exec(`INSERT INTO feishu_private_kbs VALUES('public-kb','B')`).Error)
		f.repo.db = types.EnablePrivateKBGuards(f.db)
		require.True(t, types.PrivateKBGuardsEnabled(f.repo.db))

		deniedCtx := b1PrivateContext("A", 1)
		wrapper, err := f.repo.LoadDocumentReadSnapshot(deniedCtx, "A", 1, "public-kb")
		require.ErrorIs(t, err, types.ErrPrivateKnowledgeBase)
		require.Nil(t, wrapper)
		direct, directErr := b1OwnedTxSnapshot(t, f.repo, deniedCtx, "A", 1, "public-kb", false, false)
		require.ErrorIs(t, directErr, types.ErrPrivateKnowledgeBase)
		require.Nil(t, direct)
		publishedWrapper, err := f.repo.LoadPublishedDocumentReadSnapshot(deniedCtx, "A", 1, "public-kb")
		require.ErrorIs(t, err, types.ErrPrivateKnowledgeBase)
		require.Nil(t, publishedWrapper)
		publishedDirect, directErr := b1OwnedTxSnapshot(t, f.repo, deniedCtx, "A", 1, "public-kb", false, true)
		require.ErrorIs(t, directErr, types.ErrPrivateKnowledgeBase)
		require.Nil(t, publishedDirect)

		ownerCtx := b1PrivateContext("B", 4)
		wrapper, err = f.repo.LoadDocumentReadSnapshot(ownerCtx, "B", 4, "public-kb")
		require.NoError(t, err)
		direct, err = b1OwnedTxSnapshot(t, f.repo, ownerCtx, "B", 4, "public-kb", false, false)
		require.NoError(t, err)
		require.Equal(t, wrapper, direct)
		require.Equal(t, "B", direct.UserID)
		require.Len(t, direct.Documents, 1)
		publishedWrapper, err = f.repo.LoadPublishedDocumentReadSnapshot(ownerCtx, "B", 4, "public-kb")
		require.NoError(t, err)
		publishedDirect, err = b1OwnedTxSnapshot(t, f.repo, ownerCtx, "B", 4, "public-kb", false, true)
		require.NoError(t, err)
		require.Equal(t, publishedWrapper, publishedDirect)
		require.True(t, strings.HasPrefix(publishedDirect.Documents[0].CurrentVersion, "published-epoch-v1:"))
	})

	t.Run("pending_and_denied_policy_rows_match", func(t *testing.T) {
		f := newEnterpriseFixture(t)
		ctx := enterpriseUserContext("A", 1, true)
		unapprovedWrapper, err := f.repo.LoadDocumentReadSnapshot(ctx, "A", 1, "unapproved")
		require.NoError(t, err)
		unapprovedDirect, err := b1OwnedTxSnapshot(t, f.repo, ctx, "A", 1, "unapproved", false, false)
		require.NoError(t, err)
		require.Equal(t, unapprovedWrapper, unapprovedDirect)
		require.Equal(t, types.EnterprisePolicyPending, unapprovedDirect.Space.State)
		require.Equal(t, types.EnterprisePolicyPending, unapprovedDirect.KB.State)
		_, err = f.reader.Authorize(ctx, "unapproved")
		require.Error(t, err)

		f.approveClean(t)
		_, err = access.ChangeEnterprisePolicy(enterpriseWebContext("reviewer"), f.repo, syntheticPublicationAuthority{}, types.EnterprisePolicyChange{
			Target: types.EnterprisePolicyTarget{Kind: "kb", ID: "public-kb"}, Action: "revoke", Reason: "synthetic revoke denial",
		})
		require.NoError(t, err)
		revokedWrapper, err := f.repo.LoadDocumentReadSnapshot(ctx, "A", 1, "public-kb")
		require.NoError(t, err)
		revokedDirect, err := b1OwnedTxSnapshot(t, f.repo, ctx, "A", 1, "public-kb", false, false)
		require.NoError(t, err)
		require.Equal(t, revokedWrapper, revokedDirect)
		require.Equal(t, types.EnterprisePolicyRevoked, revokedDirect.KB.State)
		require.True(t, revokedDirect.PortalPublicBlocked)
		_, err = f.reader.Authorize(ctx, "public-kb")
		require.Error(t, err)
	})

	t.Run("portal_phase_memoization_unchanged", func(t *testing.T) {
		f := newEnterpriseFixture(t)
		f.approveClean(t)
		baseCtx := enterpriseUserContext("A", 1, true)
		ctx := access.WithPortalSnapshotReads(baseCtx)
		direct, err := b1OwnedTxSnapshot(t, f.repo, baseCtx, "A", 1, "public-kb", false, false)
		require.NoError(t, err)
		first, err := f.repo.LoadDocumentReadSnapshot(ctx, "A", 1, "public-kb")
		require.NoError(t, err)
		second, err := f.repo.LoadDocumentReadSnapshot(ctx, "A", 1, "public-kb")
		require.NoError(t, err)
		require.Equal(t, first, second)
		require.Equal(t, direct, first)
	})
}

func TestReadSnapshotModeOnOwnedTxEmitsNoNestedTransactionAndKeepsCallerCompletion(t *testing.T) {
	t.Run("direct_helper_uses_held_tx_and_caller_rolls_back", func(t *testing.T) {
		f, obs, rec := newB1InstrumentedFixture(t)
		f.approveClean(t)
		ctx := enterpriseUserContext("A", 1, true)
		obs.reset()
		rec.reset()
		owned := f.db.WithContext(ctx).Begin(&sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
		require.NoError(t, owned.Error)
		heldPool := owned.Statement.ConnPool
		require.NotNil(t, heldPool)

		type probeObservation struct {
			connPool any
			ctx      context.Context
		}
		var (
			probeMu sync.Mutex
			probes  []probeObservation
		)
		record := func(tx *gorm.DB) {
			probeMu.Lock()
			defer probeMu.Unlock()
			probes = append(probes, probeObservation{connPool: tx.Statement.ConnPool, ctx: tx.Statement.Context})
		}
		require.NoError(t, f.db.Callback().Query().Before("gorm:query").Register("b1_owned_tx_query_probe", record))
		require.NoError(t, f.db.Callback().Row().Before("gorm:row").Register("b1_owned_tx_row_probe", record))

		before := obs.snapshot()
		beforeLogged := len(rec.snapshot())
		snapshot, err := f.repo.readSnapshotModeOnOwnedTx(ctx, owned, "A", 1, "public-kb", false, false)
		require.NoError(t, err)
		require.NotNil(t, snapshot)
		require.Len(t, snapshot.Documents, 1)
		after := obs.snapshot()

		require.Equal(t, before.BeginCalls, after.BeginCalls, "helper must not open another transaction")
		require.Equal(t, before.CommitCalls, after.CommitCalls, "helper must not commit")
		require.Equal(t, before.RollbackCalls, after.RollbackCalls, "helper must not roll back")
		helperSQLs := after.SQLs[len(before.SQLs):]
		require.NotEmpty(t, helperSQLs)
		for _, query := range helperSQLs {
			require.False(t, b1IsTransactionControl(query), "helper emitted transaction control SQL: %s", query)
		}
		loggedAfter := rec.snapshot()
		for _, statement := range loggedAfter[beforeLogged:] {
			require.False(t, b1IsTransactionControl(statement.SQL), "helper logged transaction control SQL: %s", statement.SQL)
		}
		require.Equal(t, before.Options, after.Options)

		probeMu.Lock()
		observed := append([]probeObservation(nil), probes...)
		probeMu.Unlock()
		require.NotEmpty(t, observed)
		for _, observation := range observed {
			require.Same(t, heldPool, observation.connPool, "helper must keep the caller's held transaction")
			require.True(t, observation.ctx == ctx, "helper must keep the original transaction context")
		}

		require.Equal(t, before.RollbackCalls, obs.snapshot().RollbackCalls, "caller still owns completion")
		require.NoError(t, owned.Rollback().Error)
		final := obs.snapshot()
		require.Equal(t, before.RollbackCalls+1, final.RollbackCalls, "caller rollback completes the held transaction")
		require.Equal(t, before.CommitCalls, final.CommitCalls)
		require.Equal(t, before.BeginCalls, final.BeginCalls)
	})

	t.Run("direct_helper_uses_held_tx_and_caller_commits", func(t *testing.T) {
		f, obs, rec := newB1InstrumentedFixture(t)
		f.approveClean(t)
		ctx := enterpriseUserContext("A", 1, true)
		obs.reset()
		rec.reset()
		owned := f.db.WithContext(ctx).Begin(&sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
		require.NoError(t, owned.Error)
		before := obs.snapshot()
		beforeLogged := len(rec.snapshot())
		snapshot, err := f.repo.readSnapshotModeOnOwnedTx(ctx, owned, "A", 1, "public-kb", false, false)
		require.NoError(t, err)
		require.NotNil(t, snapshot)
		after := obs.snapshot()
		require.Equal(t, before.BeginCalls, after.BeginCalls)
		require.Equal(t, before.CommitCalls, after.CommitCalls)
		require.Equal(t, before.RollbackCalls, after.RollbackCalls)
		for _, query := range after.SQLs[len(before.SQLs):] {
			require.False(t, b1IsTransactionControl(query), query)
		}
		for _, statement := range rec.snapshot()[beforeLogged:] {
			require.False(t, b1IsTransactionControl(statement.SQL), statement.SQL)
		}
		require.NoError(t, owned.Commit().Error)
		final := obs.snapshot()
		require.Equal(t, before.CommitCalls+1, final.CommitCalls, "caller commit completes the held transaction")
		require.Equal(t, before.RollbackCalls, final.RollbackCalls)
		require.Equal(t, before.BeginCalls, final.BeginCalls)
	})

	t.Run("helper_error_does_not_end_held_tx", func(t *testing.T) {
		f, obs, rec := newB1InstrumentedFixture(t)
		ctx := enterpriseUserContext("A", 0, true)
		obs.reset()
		rec.reset()
		owned := f.db.WithContext(ctx).Begin(&sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
		require.NoError(t, owned.Error)
		before := obs.snapshot()
		beforeLogged := len(rec.snapshot())
		snapshot, err := f.repo.readSnapshotModeOnOwnedTx(ctx, owned, "A", 0, "public-kb", true, false)
		require.Error(t, err)
		require.Equal(t, "public key required", err.Error())
		require.Nil(t, snapshot)
		after := obs.snapshot()
		require.Equal(t, before.BeginCalls, after.BeginCalls)
		require.Equal(t, before.CommitCalls, after.CommitCalls)
		require.Equal(t, before.RollbackCalls, after.RollbackCalls)
		for _, query := range after.SQLs[len(before.SQLs):] {
			require.False(t, b1IsTransactionControl(query), query)
		}
		for _, statement := range rec.snapshot()[beforeLogged:] {
			require.False(t, b1IsTransactionControl(statement.SQL), statement.SQL)
		}
		require.NoError(t, owned.Rollback().Error)
		final := obs.snapshot()
		require.Equal(t, before.RollbackCalls+1, final.RollbackCalls)
		require.Equal(t, before.CommitCalls, final.CommitCalls)
	})

	t.Run("instrumentation_detects_nested_gorm_transaction", func(t *testing.T) {
		f, obs, rec := newB1InstrumentedFixture(t)
		ctx := enterpriseUserContext("A", 1, true)
		owned := f.db.WithContext(ctx).Begin(&sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
		require.NoError(t, owned.Error)
		before := obs.snapshot()
		beforeLogged := len(rec.snapshot())

		require.NoError(t, owned.Transaction(func(tx *gorm.DB) error { return nil }))
		nestedFailure := errors.New("synthetic nested savepoint failure")
		require.ErrorIs(t, owned.Transaction(func(tx *gorm.DB) error { return nestedFailure }), nestedFailure)

		after := obs.snapshot()
		var driverNested []string
		for _, query := range after.SQLs[len(before.SQLs):] {
			if b1IsTransactionControl(query) {
				driverNested = append(driverNested, query)
			}
		}
		var loggedNested []string
		for _, statement := range rec.snapshot()[beforeLogged:] {
			if b1IsTransactionControl(statement.SQL) {
				loggedNested = append(loggedNested, statement.SQL)
			}
		}
		require.NotEmpty(t, driverNested, "driver instrumentation must observe nested savepoint SQL")
		require.NotEmpty(t, loggedNested, "GORM logger instrumentation must observe nested savepoint SQL")
		hasSavepoint, hasRollbackTo := false, false
		for _, query := range append(driverNested, loggedNested...) {
			upper := strings.ToUpper(query)
			if strings.Contains(upper, "SAVEPOINT") && !strings.Contains(upper, "ROLLBACK TO") {
				hasSavepoint = true
			}
			if strings.Contains(upper, "ROLLBACK TO SAVEPOINT") {
				hasRollbackTo = true
			}
		}
		require.True(t, hasSavepoint)
		require.True(t, hasRollbackTo)
		require.Equal(t, before.BeginCalls, after.BeginCalls)
		require.Equal(t, before.CommitCalls, after.CommitCalls)
		require.Equal(t, before.RollbackCalls, after.RollbackCalls)
		require.NoError(t, owned.Rollback().Error)
	})

	t.Run("ordinary_wrapper_keeps_its_own_transaction_and_options", func(t *testing.T) {
		f, obs, _ := newB1InstrumentedFixture(t)
		f.approveClean(t)
		ctx := enterpriseUserContext("A", 1, true)
		obs.reset()
		snapshot, err := f.repo.LoadDocumentReadSnapshot(ctx, "A", 1, "public-kb")
		require.NoError(t, err)
		require.NotNil(t, snapshot)
		success := obs.snapshot()
		require.Equal(t, 1, success.BeginCalls)
		require.Equal(t, 1, success.CommitCalls)
		require.Zero(t, success.RollbackCalls)
		require.Len(t, success.Options, 1)
		require.Equal(t, b1RecordedTxOptions{Set: true, Isolation: sql.LevelRepeatableRead, ReadOnly: true}, success.Options[0])

		obs.reset()
		failed, err := f.repo.LoadDocumentReadSnapshot(ctx, "missing", 1, "public-kb")
		require.ErrorIs(t, err, gorm.ErrRecordNotFound)
		require.Nil(t, failed)
		rolledBack := obs.snapshot()
		require.Equal(t, 1, rolledBack.BeginCalls)
		require.Zero(t, rolledBack.CommitCalls)
		require.Equal(t, 1, rolledBack.RollbackCalls)
		require.Equal(t, []b1RecordedTxOptions{{Set: true, Isolation: sql.LevelRepeatableRead, ReadOnly: true}}, rolledBack.Options)
	})
}

func TestReadSnapshotModeDependenciesAndCancellationPreserveIdentity(t *testing.T) {
	t.Run("query_dependency_error", func(t *testing.T) {
		f := newEnterpriseFixture(t)
		failure := errors.New("synthetic enterprise snapshot dependency unavailable")
		require.NoError(t, f.db.Callback().Query().Before("gorm:query").Register("b1_snapshot_users_failure", func(tx *gorm.DB) {
			if tx.Statement.Table == "users" {
				_ = tx.AddError(failure)
			}
		}))
		ctx := enterpriseUserContext("A", 1, true)
		wrapper, err := f.repo.LoadDocumentReadSnapshot(ctx, "A", 1, "public-kb")
		require.ErrorIs(t, err, failure)
		require.Nil(t, wrapper)
		direct, directErr := b1OwnedTxSnapshot(t, f.repo, ctx, "A", 1, "public-kb", false, false)
		require.ErrorIs(t, directErr, failure)
		require.Nil(t, direct)
	})

	t.Run("canceled_context", func(t *testing.T) {
		f := newEnterpriseFixture(t)
		baseCtx := enterpriseUserContext("A", 1, true)
		canceledCtx, cancel := context.WithCancel(baseCtx)
		cancel()
		wrapper, err := f.repo.LoadDocumentReadSnapshot(canceledCtx, "A", 1, "public-kb")
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, wrapper)

		ctx, cancelOwned := context.WithCancel(baseCtx)
		owned := f.repo.db.WithContext(ctx).Begin(&sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
		require.NoError(t, owned.Error)
		cancelOwned()
		direct, directErr := f.repo.readSnapshotModeOnOwnedTx(ctx, owned, "A", 1, "public-kb", false, false)
		require.ErrorIs(t, directErr, context.Canceled)
		require.Nil(t, direct)
		_ = owned.Rollback()
	})

	t.Run("deadline_exceeded_context", func(t *testing.T) {
		f := newEnterpriseFixture(t)
		baseCtx := enterpriseUserContext("A", 1, true)
		expiredCtx, cancelExpired := context.WithDeadline(baseCtx, time.Now().Add(-time.Second))
		defer cancelExpired()
		wrapper, err := f.repo.LoadDocumentReadSnapshot(expiredCtx, "A", 1, "public-kb")
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Nil(t, wrapper)

		ctx, cancelOwned := context.WithTimeout(baseCtx, 500*time.Millisecond)
		defer cancelOwned()
		owned := f.repo.db.WithContext(ctx).Begin(&sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
		require.NoError(t, owned.Error)
		<-ctx.Done()
		direct, directErr := f.repo.readSnapshotModeOnOwnedTx(ctx, owned, "A", 1, "public-kb", false, false)
		require.ErrorIs(t, directErr, context.DeadlineExceeded)
		require.Nil(t, direct)
		_ = owned.Rollback()
	})

	t.Run("nil_store_guard", func(t *testing.T) {
		var nilRepo *EnterpriseAccessRepository
		snapshot, err := nilRepo.readSnapshotMode(context.Background(), "A", 1, "public-kb", false, false)
		require.Nil(t, snapshot)
		require.EqualError(t, err, "enterprise policy store unavailable")
		snapshot, err = (&EnterpriseAccessRepository{}).readSnapshotMode(context.Background(), "A", 1, "public-kb", true, true)
		require.Nil(t, snapshot)
		require.EqualError(t, err, "enterprise policy store unavailable")
		snapshot, err = nilRepo.LoadDocumentReadSnapshot(context.Background(), "A", 1, "public-kb")
		require.Nil(t, snapshot)
		require.EqualError(t, err, "enterprise policy store unavailable")
	})
}

func TestReadSnapshotModeOnOwnedTxUsesRepositoryVersionCacheAndPublishedEpochs(t *testing.T) {
	f := newEnterpriseFixture(t)
	f.approveClean(t)
	f.repo.versions = newDocumentVersionCache(65536)
	chunkQueries := 0
	require.NoError(t, f.db.Callback().Query().Before("gorm:query").Register("b1_count_snapshot_chunks", func(tx *gorm.DB) {
		if tx.Statement.Table == "chunks" {
			chunkQueries++
		}
	}))
	ctx := enterpriseUserContext("A", 1, true)
	canonicalDirect, err := b1OwnedTxSnapshot(t, f.repo, ctx, "A", 1, "public-kb", false, false)
	require.NoError(t, err)
	require.Equal(t, 1, chunkQueries, "cold canonical helper read needs exactly one chunk metadata scan")
	canonicalAgain, err := b1OwnedTxSnapshot(t, f.repo, ctx, "A", 1, "public-kb", false, false)
	require.NoError(t, err)
	require.Equal(t, canonicalDirect, canonicalAgain)
	require.Equal(t, 1, chunkQueries, "warm repository version cache avoids a chunk scan in the helper")

	chunkQueries = 0
	wrapperCanonical, err := f.repo.LoadDocumentReadSnapshot(ctx, "A", 1, "public-kb")
	require.NoError(t, err)
	require.Equal(t, canonicalDirect, wrapperCanonical)
	require.Zero(t, chunkQueries, "wrapper reuses the repository version cache warmed by the helper")

	f.repo.versions = newDocumentVersionCache(65536)
	chunkQueries = 0
	publishedCtx := access.WithPortalCandidateVersions(ctx)
	publishedDirect, err := b1OwnedTxSnapshot(t, f.repo, publishedCtx, "A", 1, "public-kb", false, true)
	require.NoError(t, err)
	require.Zero(t, chunkQueries, "published snapshot never scans chunks even with a cold cache")
	require.True(t, strings.HasPrefix(publishedDirect.Documents[0].CurrentVersion, "published-epoch-v1:"))
	require.NotEqual(t, canonicalDirect.Documents[0].CurrentVersion, publishedDirect.Documents[0].CurrentVersion)

	wrapperPublished, err := f.repo.LoadPublishedDocumentReadSnapshot(publishedCtx, "A", 1, "public-kb")
	require.NoError(t, err)
	require.Equal(t, publishedDirect, wrapperPublished)
	require.Zero(t, chunkQueries, "published wrapper also never scans chunk metadata")
}
