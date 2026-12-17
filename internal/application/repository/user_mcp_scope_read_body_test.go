package repository

// Native SQLite component parity tests for the uncalled private
// readUserMCPTenantScope body versus the unchanged ordinary
// GetUserMCPTenantScope method with automatic Preload. These fixtures use the
// actual model schema and the actual go-sqlite3 driver; they are component
// transport/result evidence only, not source/publication authority and not a
// PostgreSQL run.

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	sqliteDriver "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

type b2QueryCall struct {
	SQL        string
	Args       []interface{}
	Err        error
	NextErr    error
	RowCalls   int
	CloseCalls int
}

type b2ExecCall struct {
	SQL  string
	Args []interface{}
	Err  error
}

type b2QuerySnapshot struct {
	SQL        string
	Args       []interface{}
	Err        error
	NextErr    error
	RowCalls   int
	CloseCalls int
}

type b2ExecSnapshot struct {
	SQL  string
	Args []interface{}
	Err  error
}

type b2Snapshot struct {
	Queries         []b2QuerySnapshot
	Execs           []b2ExecSnapshot
	Events          []string
	Begins          []driver.TxOptions
	Commits         int
	Rollbacks       int
	FailQueryChecks int
	FailQueryFires  int
	FailNextChecks  int
	FailNextFires   int
}

// b2Recorder observes actual driver calls on one independent connection pool.
// It never substitutes successful rows: faults return sentinel errors.
type b2Recorder struct {
	mu              sync.Mutex
	queries         []*b2QueryCall
	execs           []b2ExecCall
	events          []string
	begins          []driver.TxOptions
	commits         int
	rollbacks       int
	failQueryChecks int
	failQueryFires  int
	failNextChecks  int
	failNextFires   int
	failQuery       func(sql string, args []interface{}) error
	failNext        func(sql string, args []interface{}, call int) error
}

// reset clears observations only. Configured fault hooks keep their own
// lifetime across resets so an injected case cannot be silently disarmed.
func (r *b2Recorder) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.queries = nil
	r.execs = nil
	r.events = nil
	r.begins = nil
	r.commits, r.rollbacks = 0, 0
	r.failQueryChecks, r.failQueryFires = 0, 0
	r.failNextChecks, r.failNextFires = 0, 0
}

func (r *b2Recorder) clearFaults() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failQuery, r.failNext = nil, nil
}

func (r *b2Recorder) setFailQuery(fn func(string, []interface{}) error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failQuery = fn
}

func (r *b2Recorder) setFailNext(fn func(string, []interface{}, int) error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failNext = fn
}

func (r *b2Recorder) event(name string) {
	r.events = append(r.events, name)
}

func (r *b2Recorder) snapshot() b2Snapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := b2Snapshot{
		Events:          append([]string(nil), r.events...),
		Begins:          append([]driver.TxOptions(nil), r.begins...),
		Commits:         r.commits,
		Rollbacks:       r.rollbacks,
		FailQueryChecks: r.failQueryChecks,
		FailQueryFires:  r.failQueryFires,
		FailNextChecks:  r.failNextChecks,
		FailNextFires:   r.failNextFires,
	}
	for _, call := range r.queries {
		out.Queries = append(out.Queries, b2QuerySnapshot{
			SQL: call.SQL, Args: b2CloneArgs(call.Args), Err: call.Err, NextErr: call.NextErr,
			RowCalls: call.RowCalls, CloseCalls: call.CloseCalls,
		})
	}
	for _, call := range r.execs {
		out.Execs = append(out.Execs, b2ExecSnapshot{SQL: call.SQL, Args: b2CloneArgs(call.Args), Err: call.Err})
	}
	return out
}

func b2CopyNamedArgs(args []driver.NamedValue) []interface{} {
	copied := make([]interface{}, 0, len(args))
	for _, arg := range args {
		copied = append(copied, arg.Value)
	}
	return copied
}

func b2CloneArgs(args []interface{}) []interface{} {
	if args == nil {
		return nil
	}
	copied := make([]interface{}, len(args))
	for i, arg := range args {
		if raw, ok := arg.([]byte); ok {
			copied[i] = append([]byte(nil), raw...)
			continue
		}
		copied[i] = arg
	}
	return copied
}

func b2NormalizeArg(arg interface{}) interface{} {
	if _, ok := arg.(time.Time); ok {
		return "<time>"
	}
	return arg
}

func b2NormalizeArgs(args []interface{}) []interface{} {
	if args == nil {
		return nil
	}
	out := make([]interface{}, len(args))
	for i, arg := range args {
		out[i] = b2NormalizeArg(arg)
	}
	return out
}

func b2IsTransactionControl(sqlText string) bool {
	upper := strings.ToUpper(strings.TrimSpace(sqlText))
	for _, prefix := range []string{"BEGIN", "COMMIT", "END", "ROLLBACK", "SAVEPOINT", "RELEASE"} {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	return strings.Contains(upper, "SAVEPOINT")
}

type b2Connector struct {
	dsn string
	rec *b2Recorder
}

func (c b2Connector) Driver() driver.Driver { return &sqliteDriver.SQLiteDriver{} }

func (c b2Connector) Connect(context.Context) (driver.Conn, error) {
	conn, err := (&sqliteDriver.SQLiteDriver{}).Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &b2ObservedConn{Conn: conn, rec: c.rec}, nil
}

type b2ObservedConn struct {
	driver.Conn
	rec *b2Recorder
}

func (c *b2ObservedConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	queryer, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, errors.New("underlying sqlite conn does not implement QueryerContext")
	}
	copied := b2CopyNamedArgs(args)
	call := &b2QueryCall{SQL: query, Args: copied}
	c.rec.mu.Lock()
	c.rec.queries = append(c.rec.queries, call)
	c.rec.event("query")
	fail := c.rec.failQuery
	c.rec.mu.Unlock()
	if fail != nil {
		c.rec.mu.Lock()
		c.rec.failQueryChecks++
		c.rec.mu.Unlock()
		if err := fail(query, b2CloneArgs(copied)); err != nil {
			c.rec.mu.Lock()
			c.rec.failQueryFires++
			call.Err = err
			c.rec.event("query_err")
			c.rec.mu.Unlock()
			return nil, err
		}
	}
	rows, err := queryer.QueryContext(ctx, query, args)
	c.rec.mu.Lock()
	call.Err = err
	if err != nil {
		c.rec.event("query_err")
	}
	c.rec.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return &b2ObservedRows{Rows: rows, rec: c.rec, call: call}, nil
}

func (c *b2ObservedConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	execer, ok := c.Conn.(driver.ExecerContext)
	if !ok {
		return nil, errors.New("underlying sqlite conn does not implement ExecerContext")
	}
	copied := b2CopyNamedArgs(args)
	c.rec.mu.Lock()
	idx := len(c.rec.execs)
	c.rec.execs = append(c.rec.execs, b2ExecCall{SQL: query, Args: copied})
	c.rec.event("exec")
	c.rec.mu.Unlock()
	result, err := execer.ExecContext(ctx, query, args)
	if err != nil {
		c.rec.mu.Lock()
		c.rec.execs[idx].Err = err
		c.rec.event("exec_err")
		c.rec.mu.Unlock()
		return nil, err
	}
	return result, nil
}

func (c *b2ObservedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	beginner, ok := c.Conn.(driver.ConnBeginTx)
	if !ok {
		return nil, errors.New("underlying sqlite conn does not implement ConnBeginTx")
	}
	c.rec.mu.Lock()
	c.rec.begins = append(c.rec.begins, opts)
	c.rec.event("begin")
	c.rec.mu.Unlock()
	tx, err := beginner.BeginTx(ctx, opts)
	if err != nil {
		c.rec.mu.Lock()
		c.rec.event("begin_err")
		c.rec.mu.Unlock()
		return nil, err
	}
	return &b2ObservedTx{Tx: tx, rec: c.rec}, nil
}

func (c *b2ObservedConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	preparer, ok := c.Conn.(driver.ConnPrepareContext)
	if !ok {
		return c.Conn.Prepare(query)
	}
	return preparer.PrepareContext(ctx, query)
}

type b2ObservedTx struct {
	driver.Tx
	rec *b2Recorder
}

func (t *b2ObservedTx) Commit() error {
	t.rec.mu.Lock()
	t.rec.commits++
	t.rec.event("commit")
	t.rec.mu.Unlock()
	return t.Tx.Commit()
}

func (t *b2ObservedTx) Rollback() error {
	t.rec.mu.Lock()
	t.rec.rollbacks++
	t.rec.event("rollback")
	t.rec.mu.Unlock()
	return t.Tx.Rollback()
}

type b2ObservedRows struct {
	driver.Rows
	rec  *b2Recorder
	call *b2QueryCall
}

func (r *b2ObservedRows) Next(dest []driver.Value) error {
	r.rec.mu.Lock()
	r.call.RowCalls++
	callNumber := r.call.RowCalls
	r.rec.event("next")
	fail := r.rec.failNext
	sqlText, args := r.call.SQL, b2CloneArgs(r.call.Args)
	r.rec.mu.Unlock()
	if fail != nil {
		r.rec.mu.Lock()
		r.rec.failNextChecks++
		r.rec.mu.Unlock()
		if err := fail(sqlText, args, callNumber); err != nil {
			r.rec.mu.Lock()
			r.rec.failNextFires++
			if r.call.NextErr == nil {
				r.call.NextErr = err
			}
			r.rec.event("next_err")
			r.rec.mu.Unlock()
			return err
		}
	}
	err := r.Rows.Next(dest)
	if err != nil && !errors.Is(err, io.EOF) {
		r.rec.mu.Lock()
		if r.call.NextErr == nil {
			r.call.NextErr = err
		}
		r.rec.event("next_err")
		r.rec.mu.Unlock()
	}
	return err
}

func (r *b2ObservedRows) Close() error {
	r.rec.mu.Lock()
	r.call.CloseCalls++
	r.rec.event("close")
	r.rec.mu.Unlock()
	return r.Rows.Close()
}

func (r *b2ObservedRows) ColumnTypeDatabaseTypeName(i int) string {
	if provider, ok := r.Rows.(driver.RowsColumnTypeDatabaseTypeName); ok {
		return provider.ColumnTypeDatabaseTypeName(i)
	}
	return ""
}

func (r *b2ObservedRows) ColumnTypeNullable(i int) (nullable, ok bool) {
	if provider, ok := r.Rows.(driver.RowsColumnTypeNullable); ok {
		return provider.ColumnTypeNullable(i)
	}
	return false, false
}

func (r *b2ObservedRows) ColumnTypeScanType(i int) reflect.Type {
	if provider, ok := r.Rows.(driver.RowsColumnTypeScanType); ok {
		return provider.ColumnTypeScanType(i)
	}
	return reflect.TypeOf(new(interface{})).Elem()
}

var (
	_ driver.Connector          = b2Connector{}
	_ driver.QueryerContext     = (*b2ObservedConn)(nil)
	_ driver.ExecerContext      = (*b2ObservedConn)(nil)
	_ driver.ConnBeginTx        = (*b2ObservedConn)(nil)
	_ driver.ConnPrepareContext = (*b2ObservedConn)(nil)
	_ driver.Tx                 = (*b2ObservedTx)(nil)
	_ driver.Rows               = (*b2ObservedRows)(nil)
)

type b2Fixture struct {
	t           *testing.T
	seed        *gorm.DB
	ordinaryDB  *gorm.DB
	ordinaryRec *b2Recorder
	helperDB    *gorm.DB
	helperRec   *b2Recorder
}

func b2OpenObserved(t *testing.T, path string) (*gorm.DB, *b2Recorder) {
	t.Helper()
	rec := &b2Recorder{}
	pool := sql.OpenDB(b2Connector{dsn: path + "?_busy_timeout=5000", rec: rec})
	pool.SetMaxOpenConns(1)
	pool.SetMaxIdleConns(1)
	t.Cleanup(func() { _ = pool.Close() })
	db, err := gorm.Open(sqlite.New(sqlite.Config{Conn: pool}), &gorm.Config{
		Logger: gormlogger.Discard,
	})
	require.NoError(t, err)
	rec.reset()
	return db, rec
}

func b2NewFixture(t *testing.T) *b2Fixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "scope-read-body.sqlite")
	seed, err := gorm.Open(sqlite.Open(path+"?_busy_timeout=5000"), &gorm.Config{
		Logger: gormlogger.Discard,
	})
	require.NoError(t, err)
	seedPool, err := seed.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = seedPool.Close() })
	require.NoError(t, seed.AutoMigrate(
		&types.User{},
		&types.Tenant{},
		&types.TenantMember{},
		&types.KnowledgeBase{},
		&types.TenantAPIKey{},
		&types.APIKeyTenantScope{},
		&types.APIKeyKnowledgeBaseScope{},
		&types.Organization{},
		&types.OrganizationTenantMember{},
		&types.KnowledgeBaseShare{},
	))
	ordinaryDB, ordinaryRec := b2OpenObserved(t, path)
	helperDB, helperRec := b2OpenObserved(t, path)
	return &b2Fixture{
		t:           t,
		seed:        seed,
		ordinaryDB:  ordinaryDB,
		ordinaryRec: ordinaryRec,
		helperDB:    helperDB,
		helperRec:   helperRec,
	}
}

func b2Exec(t *testing.T, db *gorm.DB, sqlText string, args ...interface{}) {
	t.Helper()
	require.NoError(t, db.Exec(sqlText, args...).Error)
}

func b2OptTime(value *time.Time) interface{} {
	if value == nil {
		return nil
	}
	return *value
}

func b2OptString(value *string) interface{} {
	if value == nil {
		return nil
	}
	return *value
}

func b2Flag(value bool) int {
	if value {
		return 1
	}
	return 0
}

func (f *b2Fixture) seedKey(
	id uint64, mode, scopeType string, fullAccess bool,
	tenantID *uint64, owner *string, expiresAt, revokedAt *time.Time,
) {
	f.t.Helper()
	b2Exec(f.t, f.seed,
		`INSERT INTO tenant_api_keys
		 (id, personal_scope_mode, tenant_id, owner_user_id, scope_type, name, client_type, key_hash, full_access, expires_at, revoked_at)
		 VALUES (?, ?, ?, ?, ?, ?, 'generic', ?, ?, ?, ?)`,
		id, mode, b2OptUint(tenantID), b2OptString(owner), scopeType,
		fmt.Sprintf("key-%d", id), fmt.Sprintf("hash-%d", id), b2Flag(fullAccess),
		b2OptTime(expiresAt), b2OptTime(revokedAt),
	)
}

func b2OptUint(value *uint64) interface{} {
	if value == nil {
		return nil
	}
	return *value
}

func (f *b2Fixture) seedUser(id string, tenantID uint64, active bool, deleted bool) {
	f.t.Helper()
	b2Exec(f.t, f.seed,
		`INSERT INTO users (id, username, email, password_hash, tenant_id, is_active, deleted_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		id, "user-"+id, id+"@example.invalid", "hash", tenantID, b2Flag(active),
		b2DeletedAt(deleted),
	)
}

func b2DeletedAt(deleted bool) interface{} {
	if !deleted {
		return nil
	}
	return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
}

func (f *b2Fixture) seedTenant(id uint64, status string, deleted bool) {
	f.t.Helper()
	b2Exec(f.t, f.seed,
		`INSERT INTO tenants (id, name, status, deleted_at) VALUES (?, ?, ?, ?)`,
		id, fmt.Sprintf("tenant-%d", id), status, b2DeletedAt(deleted),
	)
}

func (f *b2Fixture) seedMember(userID string, tenantID uint64, status string, deleted bool) {
	f.t.Helper()
	b2Exec(f.t, f.seed,
		`INSERT INTO tenant_members (user_id, tenant_id, status, deleted_at) VALUES (?, ?, ?, ?)`,
		userID, tenantID, status, b2DeletedAt(deleted),
	)
}

func (f *b2Fixture) seedKB(id string, tenantID uint64, deleted bool) {
	f.t.Helper()
	b2Exec(f.t, f.seed,
		`INSERT INTO knowledge_bases (id, name, tenant_id, deleted_at) VALUES (?, ?, ?, ?)`,
		id, "kb-"+id, tenantID, b2DeletedAt(deleted),
	)
}

func (f *b2Fixture) seedOrg(id string, ownerTenantID uint64, deleted bool) {
	f.t.Helper()
	b2Exec(f.t, f.seed,
		`INSERT INTO organizations (id, name, owner_id, owner_tenant_id, deleted_at) VALUES (?, ?, ?, ?, ?)`,
		id, "org-"+id, "u-owner", ownerTenantID, b2DeletedAt(deleted),
	)
}

func (f *b2Fixture) seedOrgTenantMember(orgID string, tenantID uint64) {
	f.t.Helper()
	b2Exec(f.t, f.seed,
		`INSERT INTO organization_tenant_members (id, organization_id, tenant_id) VALUES (?, ?, ?)`,
		fmt.Sprintf("otm-%s-%d", orgID, tenantID), orgID, tenantID,
	)
}

func (f *b2Fixture) seedShare(id, kbID, orgID string, sourceTenantID uint64, deleted bool) {
	f.t.Helper()
	b2Exec(f.t, f.seed,
		`INSERT INTO kb_shares (id, knowledge_base_id, organization_id, shared_by_user_id, source_tenant_id, deleted_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		id, kbID, orgID, "u-owner", sourceTenantID, b2DeletedAt(deleted),
	)
}

func (f *b2Fixture) seedScope(id, keyID, tenantID uint64, mode string) {
	f.t.Helper()
	b2Exec(f.t, f.seed,
		`INSERT INTO api_key_tenant_scopes (id, api_key_id, tenant_id, kb_scope_mode) VALUES (?, ?, ?, ?)`,
		id, keyID, tenantID, mode,
	)
}

func (f *b2Fixture) seedChild(
	id, scopeID, keyID, tenantID uint64, kbID, sourceType string, shareID *string,
) {
	f.t.Helper()
	b2Exec(f.t, f.seed,
		`INSERT INTO api_key_kb_scopes
		 (id, api_key_tenant_scope_id, api_key_id, tenant_id, knowledge_base_id, source_type, kb_share_id)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		id, scopeID, keyID, tenantID, kbID, sourceType, b2OptString(shareID),
	)
}

func b2StringPtr(value string) *string { return &value }
func b2UintPtr(value uint64) *uint64   { return &value }

type b2ReadResult struct {
	scope *types.APIKeyTenantScope
	err   error
	snap  b2Snapshot
}

func (f *b2Fixture) readBoth(ctx context.Context, keyID, tenantID uint64) (b2ReadResult, b2ReadResult) {
	f.t.Helper()
	f.ordinaryRec.reset()
	f.helperRec.reset()
	repo := &tenantAPIKeyRepository{db: f.ordinaryDB}
	ordinaryScope, ordinaryErr := repo.GetUserMCPTenantScope(ctx, keyID, tenantID)
	ordinarySnap := f.ordinaryRec.snapshot()
	helperScope, helperErr := readUserMCPTenantScope(ctx, f.helperDB, keyID, tenantID)
	helperSnap := f.helperRec.snapshot()
	return b2ReadResult{scope: ordinaryScope, err: ordinaryErr, snap: ordinarySnap},
		b2ReadResult{scope: helperScope, err: helperErr, snap: helperSnap}
}

func b2QuerySignatures(snap b2Snapshot) []string {
	out := make([]string, len(snap.Queries))
	for i, query := range snap.Queries {
		out[i] = query.SQL + "|" + fmt.Sprintf("%v", b2NormalizeArgs(query.Args))
	}
	return out
}

func b2RequireQueryParity(t *testing.T, ordinary, helper b2Snapshot, label string) {
	t.Helper()
	require.Equal(t, b2QuerySignatures(ordinary), b2QuerySignatures(helper), label+": driver query SQL/args/order")
	require.Len(t, ordinary.Queries, len(helper.Queries), label+": query count")
	for i := range ordinary.Queries {
		oq, hq := ordinary.Queries[i], helper.Queries[i]
		require.Equal(t, oq.Err == nil, hq.Err == nil, label+": query error presence %d", i)
		require.Equal(t, oq.NextErr == nil, hq.NextErr == nil, label+": row error presence %d", i)
		require.Equal(t, oq.RowCalls, hq.RowCalls, label+": rows.Next calls %d", i)
		require.Equal(t, oq.CloseCalls, hq.CloseCalls, label+": rows.Close calls %d", i)
		require.False(t, b2IsTransactionControl(oq.SQL), label+": query must not be transaction control: %s", oq.SQL)
		require.False(t, b2IsTransactionControl(hq.SQL), label+": helper query must not be transaction control: %s", hq.SQL)
	}
}

func b2RequireDriverParity(t *testing.T, ordinary, helper b2Snapshot, label string) {
	t.Helper()
	b2RequireQueryParity(t, ordinary, helper, label)
	require.Empty(t, ordinary.Execs, label+": ordinary unexpected execs")
	require.Empty(t, helper.Execs, label+": helper unexpected execs")
	require.Zero(t, ordinary.Begins, label+": ordinary unexpected begin")
	require.Zero(t, helper.Begins, label+": helper unexpected begin")
	require.Zero(t, ordinary.Commits, label+": ordinary unexpected commit")
	require.Zero(t, helper.Commits, label+": helper unexpected commit")
	require.Zero(t, ordinary.Rollbacks, label+": ordinary unexpected rollback")
	require.Zero(t, helper.Rollbacks, label+": helper unexpected rollback")
}

func b2RequireResultParity(t *testing.T, ordinary, helper b2ReadResult, label string) {
	t.Helper()
	require.Equal(t, ordinary.err == nil, helper.err == nil, label+": error presence")
	if ordinary.err == nil {
		require.Nil(t, helper.err, label)
		require.Equal(t, ordinary.scope, helper.scope, label+": scope contents and nil/empty association")
	} else {
		require.Nil(t, ordinary.scope, label+": ordinary refuses whole result")
		require.Nil(t, helper.scope, label+": helper refuses whole result")
	}
	b2RequireDriverParity(t, ordinary.snap, helper.snap, label)
}

func b2TraceSlugs(scope *types.APIKeyTenantScope) (ids []uint64, kbs []string) {
	if scope == nil {
		return nil, nil
	}
	for _, child := range scope.KnowledgeBases {
		ids = append(ids, child.ID)
		kbs = append(kbs, child.KnowledgeBaseID)
	}
	return ids, kbs
}

func TestUserMCPTenantScopeReadBodySelectedParity(t *testing.T) {
	f := b2NewFixture(t)
	ctx := context.Background()

	f.seedTenant(42, "active", false)
	f.seedUser("u1", 42, true, false)
	f.seedMember("u1", 42, "active", false)
	f.seedOrg("org1", 42, false)
	f.seedOrgTenantMember("org1", 42)
	f.seedOrg("org2", 99, false)
	f.seedOrg("org-del", 42, true)
	f.seedOrgTenantMember("org-del", 42)

	for _, kb := range []string{"kb-owned-a", "kb-owned-b", "kb-shared-live", "kb-shared-stale", "kb-shared-orgdel", "kb-shared-nomem", "kb-shared-nil", "kb-recreated"} {
		f.seedKB(kb, 99, false)
	}
	f.seedKB("kb-shared-kbdel", 99, true)
	f.seedShare("share-live", "kb-shared-live", "org1", 99, false)
	f.seedShare("share-stale", "kb-shared-stale", "org1", 99, true)
	f.seedShare("share-orgdel", "kb-shared-orgdel", "org-del", 99, false)
	f.seedShare("share-kbdel", "kb-shared-kbdel", "org1", 99, false)
	f.seedShare("share-nomem", "kb-shared-nomem", "org2", 99, false)
	f.seedShare("share-old", "kb-recreated", "org1", 99, true)
	f.seedShare("share-new", "kb-recreated", "org1", 99, false)

	f.seedKey(9, "fixed", "user_mcp", false, b2UintPtr(42), b2StringPtr("u1"), nil, nil)
	f.seedScope(7, 9, 42, "selected")
	f.seedChild(1, 7, 9, 42, "kb-owned-a", "owned", nil)
	f.seedChild(2, 7, 9, 42, "kb-owned-b", "owned", nil)
	f.seedChild(3, 7, 9, 42, "kb-shared-live", "shared", b2StringPtr("share-live"))
	f.seedChild(4, 7, 9, 42, "kb-shared-stale", "shared", b2StringPtr("share-stale"))
	f.seedChild(5, 7, 9, 42, "kb-shared-orgdel", "shared", b2StringPtr("share-orgdel"))
	f.seedChild(6, 7, 9, 42, "kb-shared-kbdel", "shared", b2StringPtr("share-kbdel"))
	f.seedChild(7, 7, 9, 42, "kb-shared-nomem", "shared", b2StringPtr("share-nomem"))
	f.seedChild(8, 7, 9, 42, "kb-shared-nil", "shared", nil)
	f.seedChild(9, 7, 9, 42, "kb-recreated", "shared", b2StringPtr("share-old"))

	// A child linked to another scope must not be loaded for scope 7.
	f.seedKey(10, "fixed", "user_mcp", false, b2UintPtr(42), b2StringPtr("u1"), nil, nil)
	f.seedScope(8, 10, 42, "selected")
	f.seedChild(10, 8, 10, 42, "kb-owned-a", "owned", nil)

	ordinary, helper := f.readBoth(ctx, 9, 42)
	b2RequireResultParity(t, ordinary, helper, "selected mixed shared grants")
	require.NoError(t, ordinary.err)
	require.NoError(t, helper.err)
	require.Equal(t, uint64(7), helper.scope.ID)
	require.Equal(t, uint64(9), helper.scope.APIKeyID)
	require.Equal(t, uint64(42), helper.scope.TenantID)
	require.Equal(t, types.APIKeyKBScopeSelected, helper.scope.KBScopeMode)
	require.NotNil(t, helper.scope.KnowledgeBases)
	require.NotNil(t, ordinary.scope.KnowledgeBases)

	_, kbs := b2TraceSlugs(helper.scope)
	require.ElementsMatch(t, []string{"kb-owned-a", "kb-owned-b", "kb-shared-live"}, kbs)
	require.NotContains(t, kbs, "kb-shared-stale")
	require.NotContains(t, kbs, "kb-shared-orgdel")
	require.NotContains(t, kbs, "kb-shared-kbdel")
	require.NotContains(t, kbs, "kb-shared-nomem")
	require.NotContains(t, kbs, "kb-shared-nil")
	require.NotContains(t, kbs, "kb-recreated")

	// Parent, full child association, then one live-share count per loaded shared
	// child with a non-nil share id (the nil share id is dropped without a query).
	require.Len(t, helper.snap.Queries, 9)
	require.Contains(t, helper.snap.Queries[0].SQL, "personal_scope_mode")
	require.Contains(t, helper.snap.Queries[1].SQL, "api_key_tenant_scopes")
	require.Contains(t, helper.snap.Queries[2].SQL, "api_key_kb_scopes")
	for _, query := range helper.snap.Queries[3:] {
		require.Contains(t, query.SQL, "kb_shares")
		require.Contains(t, query.SQL, "organization_tenant_members")
		require.Contains(t, query.SQL, "organizations")
		require.Contains(t, query.SQL, "knowledge_bases")
	}
	for _, query := range helper.snap.Queries {
		require.Nil(t, query.Err)
		require.Nil(t, query.NextErr)
	}
}

func TestUserMCPTenantScopeReadBodyRecreatedSharePinned(t *testing.T) {
	f := b2NewFixture(t)
	ctx := context.Background()
	f.seedTenant(42, "active", false)
	f.seedUser("u1", 42, true, false)
	f.seedMember("u1", 42, "active", false)
	f.seedOrg("org1", 42, false)
	f.seedOrgTenantMember("org1", 42)
	f.seedKB("kb-recreated", 99, false)
	f.seedShare("share-old", "kb-recreated", "org1", 99, true)
	f.seedShare("share-new", "kb-recreated", "org1", 99, false)

	f.seedKey(9, "fixed", "user_mcp", false, b2UintPtr(42), b2StringPtr("u1"), nil, nil)
	f.seedScope(7, 9, 42, "selected")
	f.seedChild(1, 7, 9, 42, "kb-recreated", "shared", b2StringPtr("share-old"))

	f.seedKey(10, "fixed", "user_mcp", false, b2UintPtr(42), b2StringPtr("u1"), nil, nil)
	f.seedScope(8, 10, 42, "selected")
	f.seedChild(2, 8, 10, 42, "kb-recreated", "shared", b2StringPtr("share-new"))

	ordinaryOld, helperOld := f.readBoth(ctx, 9, 42)
	b2RequireResultParity(t, ordinaryOld, helperOld, "pinned revoked share")
	require.NoError(t, helperOld.err)
	require.NotNil(t, helperOld.scope.KnowledgeBases)
	require.Empty(t, helperOld.scope.KnowledgeBases)
	require.Len(t, helperOld.snap.Queries, 4)
	require.NotNil(t, ordinaryOld.scope.KnowledgeBases)

	ordinaryNew, helperNew := f.readBoth(ctx, 10, 42)
	b2RequireResultParity(t, ordinaryNew, helperNew, "new active share")
	require.NoError(t, helperNew.err)
	require.Len(t, helperNew.scope.KnowledgeBases, 1)
	require.Equal(t, "share-new", *helperNew.scope.KnowledgeBases[0].KBShareID)
	require.Len(t, helperNew.snap.Queries, 4)
}

func TestUserMCPTenantScopeReadBodyAllModeCompleteAssociation(t *testing.T) {
	f := b2NewFixture(t)
	ctx := context.Background()
	f.seedTenant(42, "active", false)
	f.seedUser("u1", 42, true, false)
	f.seedMember("u1", 42, "active", false)
	f.seedOrg("org1", 42, false)
	f.seedKB("kb-owned", 42, false)
	f.seedKB("kb-shared-stale", 99, false)
	f.seedShare("share-stale", "kb-shared-stale", "org1", 99, true)
	f.seedKey(9, "fixed", "user_mcp", false, b2UintPtr(42), b2StringPtr("u1"), nil, nil)
	f.seedScope(7, 9, 42, "all")
	f.seedChild(1, 7, 9, 42, "kb-owned", "owned", nil)
	f.seedChild(2, 7, 9, 42, "kb-shared-stale", "shared", b2StringPtr("share-stale"))
	f.seedChild(3, 7, 9, 42, "kb-shared-nil", "shared", nil)
	f.seedKey(10, "fixed", "user_mcp", false, b2UintPtr(42), b2StringPtr("u1"), nil, nil)
	f.seedScope(8, 10, 42, "selected")
	f.seedChild(4, 8, 10, 42, "kb-other-scope", "owned", nil)

	ordinary, helper := f.readBoth(ctx, 9, 42)
	b2RequireResultParity(t, ordinary, helper, "all mode complete association")
	require.NoError(t, helper.err)
	require.Equal(t, types.APIKeyKBScopeAll, helper.scope.KBScopeMode)
	require.NotNil(t, helper.scope.KnowledgeBases)
	require.Len(t, helper.scope.KnowledgeBases, 3)
	ids, kbs := b2TraceSlugs(helper.scope)
	require.ElementsMatch(t, []uint64{1, 2, 3}, ids)
	require.ElementsMatch(t, []string{"kb-owned", "kb-shared-stale", "kb-shared-nil"}, kbs)
	for _, child := range helper.scope.KnowledgeBases {
		switch child.ID {
		case 2:
			require.NotNil(t, child.KBShareID)
			require.Equal(t, "share-stale", *child.KBShareID)
		case 3:
			require.Nil(t, child.KBShareID)
		}
	}
	require.Len(t, helper.snap.Queries, 3)
	for _, query := range helper.snap.Queries {
		require.NotContains(t, query.SQL, "kb_shares")
		require.NotContains(t, query.SQL, "organization_tenant_members")
		require.NotContains(t, query.SQL, "organizations")
	}
}

func TestUserMCPTenantScopeReadBodyEmptyChildrenShape(t *testing.T) {
	ctx := context.Background()
	t.Run("positive_parent_all_empty", func(t *testing.T) {
		f := b2NewFixture(t)
		f.seedKey(9, "fixed", "user_mcp", false, b2UintPtr(42), b2StringPtr("u1"), nil, nil)
		f.seedScope(7, 9, 42, "all")
		ordinary, helper := f.readBoth(ctx, 9, 42)
		b2RequireResultParity(t, ordinary, helper, "positive all empty")
		require.NoError(t, helper.err)
		require.NotNil(t, ordinary.scope.KnowledgeBases)
		require.NotNil(t, helper.scope.KnowledgeBases)
		require.Empty(t, helper.scope.KnowledgeBases)
		require.Len(t, helper.snap.Queries, 3)
	})
	t.Run("positive_parent_selected_empty", func(t *testing.T) {
		f := b2NewFixture(t)
		f.seedKey(9, "fixed", "user_mcp", false, b2UintPtr(42), b2StringPtr("u1"), nil, nil)
		f.seedScope(7, 9, 42, "selected")
		ordinary, helper := f.readBoth(ctx, 9, 42)
		b2RequireResultParity(t, ordinary, helper, "positive selected empty")
		require.NoError(t, helper.err)
		require.NotNil(t, ordinary.scope.KnowledgeBases)
		require.NotNil(t, helper.scope.KnowledgeBases)
		require.Empty(t, helper.scope.KnowledgeBases)
		require.Len(t, helper.snap.Queries, 3)
	})
	for _, mode := range []string{"all", "selected"} {
		t.Run("zero_parent_with_children_"+mode, func(t *testing.T) {
			f := b2NewFixture(t)
			f.seedTenant(42, "active", false)
			f.seedUser("u1", 42, true, false)
			f.seedMember("u1", 42, "active", false)
			f.seedOrg("org1", 42, false)
			f.seedOrgTenantMember("org1", 42)
			f.seedKB("kb-owned", 42, false)
			f.seedKB("kb-shared", 99, false)
			f.seedShare("share-live", "kb-shared", "org1", 99, false)
			f.seedKey(9, "fixed", "user_mcp", false, b2UintPtr(42), b2StringPtr("u1"), nil, nil)
			f.seedScope(0, 9, 42, mode)
			f.seedChild(1, 0, 9, 42, "kb-owned", "owned", nil)
			f.seedChild(2, 0, 9, 42, "kb-shared", "shared", b2StringPtr("share-live"))
			var childCount int64
			require.NoError(t, f.seed.Model(&types.APIKeyKnowledgeBaseScope{}).
				Where("api_key_tenant_scope_id = ?", 0).Count(&childCount).Error)
			require.Equal(t, int64(2), childCount)

			ordinary, helper := f.readBoth(ctx, 9, 42)
			b2RequireResultParity(t, ordinary, helper, "zero parent "+mode)
			require.NoError(t, helper.err)
			require.Equal(t, uint64(0), helper.scope.ID)
			require.Equal(t, types.APIKeyKBScopeMode(mode), helper.scope.KBScopeMode)
			require.Len(t, helper.snap.Queries, 2)
			require.Contains(t, helper.snap.Queries[0].SQL, "personal_scope_mode")
			require.Contains(t, helper.snap.Queries[1].SQL, "api_key_tenant_scopes")
			if mode == "all" {
				require.Nil(t, ordinary.scope.KnowledgeBases)
				require.Nil(t, helper.scope.KnowledgeBases)
			} else {
				require.NotNil(t, ordinary.scope.KnowledgeBases)
				require.NotNil(t, helper.scope.KnowledgeBases)
				require.Empty(t, helper.scope.KnowledgeBases)
			}
		})
		t.Run("zero_parent_no_children_"+mode, func(t *testing.T) {
			f := b2NewFixture(t)
			f.seedKey(9, "fixed", "user_mcp", false, b2UintPtr(42), b2StringPtr("u1"), nil, nil)
			f.seedScope(0, 9, 42, mode)
			ordinary, helper := f.readBoth(ctx, 9, 42)
			b2RequireResultParity(t, ordinary, helper, "zero parent empty "+mode)
			require.NoError(t, helper.err)
			require.Equal(t, uint64(0), helper.scope.ID)
			require.Len(t, helper.snap.Queries, 2)
			if mode == "all" {
				require.Nil(t, helper.scope.KnowledgeBases)
			} else {
				require.NotNil(t, helper.scope.KnowledgeBases)
				require.Empty(t, helper.scope.KnowledgeBases)
			}
		})
	}
}

func TestUserMCPTenantScopeReadBodyModeAndParentNotFound(t *testing.T) {
	ctx := context.Background()
	t.Run("missing_key_raw_gorm_not_found", func(t *testing.T) {
		f := b2NewFixture(t)
		ordinary, helper := f.readBoth(ctx, 999, 42)
		b2RequireResultParity(t, ordinary, helper, "missing key")
		require.ErrorIs(t, ordinary.err, gorm.ErrRecordNotFound)
		require.ErrorIs(t, helper.err, gorm.ErrRecordNotFound)
		require.NotErrorIs(t, helper.err, ErrTenantAPIKeyNotFound)
		require.Len(t, helper.snap.Queries, 1)
		require.Contains(t, helper.snap.Queries[0].SQL, "personal_scope_mode")
	})
	t.Run("unknown_mode_refused_before_parent", func(t *testing.T) {
		f := b2NewFixture(t)
		f.seedKey(9, "future_mode", "user_mcp", false, b2UintPtr(42), b2StringPtr("u1"), nil, nil)
		f.seedScope(7, 9, 42, "selected")
		ordinary, helper := f.readBoth(ctx, 9, 42)
		b2RequireResultParity(t, ordinary, helper, "unknown mode")
		require.ErrorIs(t, helper.err, ErrTenantAPIKeyNotFound)
		require.NotErrorIs(t, helper.err, gorm.ErrRecordNotFound)
		require.Len(t, helper.snap.Queries, 1)
		require.Contains(t, helper.snap.Queries[0].SQL, "personal_scope_mode")
		require.NotContains(t, helper.snap.Queries[0].SQL, "api_key_tenant_scopes")
	})
	t.Run("missing_parent_mapped", func(t *testing.T) {
		f := b2NewFixture(t)
		f.seedKey(9, "fixed", "user_mcp", false, b2UintPtr(42), b2StringPtr("u1"), nil, nil)
		ordinary, helper := f.readBoth(ctx, 9, 42)
		b2RequireResultParity(t, ordinary, helper, "missing parent")
		require.ErrorIs(t, helper.err, ErrTenantAPIKeyNotFound)
		require.NotErrorIs(t, helper.err, gorm.ErrRecordNotFound)
		require.Len(t, helper.snap.Queries, 2)
		require.Contains(t, helper.snap.Queries[1].SQL, "api_key_tenant_scopes")
	})
	t.Run("wrong_tenant_mapped", func(t *testing.T) {
		f := b2NewFixture(t)
		f.seedKey(9, "fixed", "user_mcp", false, b2UintPtr(42), b2StringPtr("u1"), nil, nil)
		f.seedScope(7, 9, 42, "selected")
		ordinary, helper := f.readBoth(ctx, 9, 43)
		b2RequireResultParity(t, ordinary, helper, "wrong tenant")
		require.ErrorIs(t, helper.err, ErrTenantAPIKeyNotFound)
		require.Len(t, helper.snap.Queries, 2)
	})
	t.Run("empty_persisted_mode_uses_fixed_path", func(t *testing.T) {
		f := b2NewFixture(t)
		f.seedKey(9, "", "user_mcp", false, b2UintPtr(42), b2StringPtr("u1"), nil, nil)
		f.seedScope(7, 9, 42, "selected")
		ordinary, helper := f.readBoth(ctx, 9, 42)
		b2RequireResultParity(t, ordinary, helper, "empty mode")
		require.NoError(t, helper.err)
		require.Equal(t, uint64(7), helper.scope.ID)
		require.NotNil(t, helper.scope.KnowledgeBases)
		require.Len(t, helper.snap.Queries, 3)
	})
}

func (f *b2Fixture) seedDynamicBaseline(tenantID uint64) {
	f.t.Helper()
	owner := "u1"
	f.seedTenant(tenantID, "active", false)
	f.seedUser(owner, tenantID, true, false)
	f.seedMember(owner, tenantID, "active", false)
	serviceTenant := tenantID
	f.seedKey(9, "dynamic_all", "user_mcp", false, &serviceTenant, &owner, nil, nil)
}

func TestUserMCPTenantScopeReadBodyDynamicAllSuccessParity(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{"no_expiry", "future_expiry", "has_scope_row"} {
		t.Run(mode, func(t *testing.T) {
			f := b2NewFixture(t)
			f.seedDynamicBaseline(42)
			switch mode {
			case "future_expiry":
				future := time.Now().UTC().Add(time.Hour)
				b2Exec(t, f.seed, `UPDATE tenant_api_keys SET expires_at = ? WHERE id = 9`, future)
			case "has_scope_row":
				// Dynamic mode returns the synthetic all-mode scope; any persisted
				// fixed parent/child rows are not read on this branch.
				f.seedScope(7, 9, 42, "selected")
				f.seedChild(1, 7, 9, 42, "kb-owned", "owned", nil)
			}
			ordinary, helper := f.readBoth(ctx, 9, 42)
			b2RequireResultParity(t, ordinary, helper, "dynamic "+mode)
			require.NoError(t, helper.err)
			require.Equal(t, uint64(0), helper.scope.ID)
			require.Equal(t, uint64(9), helper.scope.APIKeyID)
			require.Equal(t, uint64(42), helper.scope.TenantID)
			require.Equal(t, types.APIKeyKBScopeAll, helper.scope.KBScopeMode)
			require.Nil(t, helper.scope.KnowledgeBases)
			require.Len(t, helper.snap.Queries, 2)
			require.Contains(t, helper.snap.Queries[0].SQL, "personal_scope_mode")
			require.Contains(t, helper.snap.Queries[1].SQL, "tenant_api_keys k")
			require.Contains(t, helper.snap.Queries[1].SQL, "JOIN users u")
			require.Contains(t, helper.snap.Queries[1].SQL, "JOIN tenant_members m")
			require.Contains(t, helper.snap.Queries[1].SQL, "JOIN tenants t")
			for _, query := range helper.snap.Queries {
				require.NotContains(t, query.SQL, "api_key_tenant_scopes")
				require.NotContains(t, query.SQL, "api_key_kb_scopes")
			}
		})
	}
}

func TestUserMCPTenantScopeReadBodyDynamicAllRefusalsParity(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name  string
		apply func(f *b2Fixture)
		keyID uint64
		query uint64
	}{
		{
			name: "revoked",
			apply: func(f *b2Fixture) {
				b2Exec(f.t, f.seed, `UPDATE tenant_api_keys SET revoked_at = ? WHERE id = 9`, time.Now().UTC())
			},
		},
		{
			name: "expired",
			apply: func(f *b2Fixture) {
				b2Exec(f.t, f.seed, `UPDATE tenant_api_keys SET expires_at = ? WHERE id = 9`, time.Now().UTC().Add(-time.Hour))
			},
		},
		{
			name: "full_access",
			apply: func(f *b2Fixture) {
				b2Exec(f.t, f.seed, `UPDATE tenant_api_keys SET full_access = 1 WHERE id = 9`)
			},
		},
		{
			name: "scope_type_tenant",
			apply: func(f *b2Fixture) {
				b2Exec(f.t, f.seed, `UPDATE tenant_api_keys SET scope_type = 'tenant' WHERE id = 9`)
			},
		},
		{
			name: "user_deleted",
			apply: func(f *b2Fixture) {
				b2Exec(f.t, f.seed, `UPDATE users SET deleted_at = ? WHERE id = 'u1'`, time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC))
			},
		},
		{
			name: "user_inactive",
			apply: func(f *b2Fixture) {
				b2Exec(f.t, f.seed, `UPDATE users SET is_active = 0 WHERE id = 'u1'`)
			},
		},
		{
			name: "user_missing",
			apply: func(f *b2Fixture) {
				b2Exec(f.t, f.seed, `DELETE FROM users WHERE id = 'u1'`)
			},
		},
		{
			name: "member_inactive",
			apply: func(f *b2Fixture) {
				b2Exec(f.t, f.seed, `UPDATE tenant_members SET status = 'invited' WHERE user_id = 'u1' AND tenant_id = 42`)
			},
		},
		{
			name: "member_deleted",
			apply: func(f *b2Fixture) {
				b2Exec(f.t, f.seed, `UPDATE tenant_members SET deleted_at = ? WHERE user_id = 'u1' AND tenant_id = 42`, time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC))
			},
		},
		{
			name: "member_missing",
			apply: func(f *b2Fixture) {
				b2Exec(f.t, f.seed, `DELETE FROM tenant_members WHERE user_id = 'u1' AND tenant_id = 42`)
			},
		},
		{
			name: "tenant_inactive",
			apply: func(f *b2Fixture) {
				b2Exec(f.t, f.seed, `UPDATE tenants SET status = 'suspended' WHERE id = 42`)
			},
		},
		{
			name: "tenant_deleted",
			apply: func(f *b2Fixture) {
				b2Exec(f.t, f.seed, `UPDATE tenants SET deleted_at = ? WHERE id = 42`, time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC))
			},
		},
		{
			name: "tenant_missing",
			apply: func(f *b2Fixture) {
				b2Exec(f.t, f.seed, `DELETE FROM tenants WHERE id = 42`)
			},
		},
		{
			name:  "wrong_tenant",
			apply: func(f *b2Fixture) {},
			query: 43,
		},
		{
			name: "duplicate_membership_count_two",
			apply: func(f *b2Fixture) {
				f.seedMember("u1", 42, "active", false)
			},
		},
		{
			name: "owner_null",
			apply: func(f *b2Fixture) {
				b2Exec(f.t, f.seed, `UPDATE tenant_api_keys SET owner_user_id = NULL WHERE id = 9`)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := b2NewFixture(t)
			f.seedDynamicBaseline(42)
			tc.apply(f)
			queryTenant := uint64(42)
			if tc.query != 0 {
				queryTenant = tc.query
			}
			ordinary, helper := f.readBoth(ctx, 9, queryTenant)
			b2RequireResultParity(t, ordinary, helper, tc.name)
			require.ErrorIs(t, ordinary.err, ErrTenantAPIKeyNotFound)
			require.ErrorIs(t, helper.err, ErrTenantAPIKeyNotFound)
			require.Len(t, helper.snap.Queries, 2)
			require.Contains(t, helper.snap.Queries[0].SQL, "personal_scope_mode")
			require.Contains(t, helper.snap.Queries[1].SQL, "tenant_api_keys k")
		})
	}
}

func TestUserMCPTenantScopeReadBodyCallerOwnedTransactionLifecycle(t *testing.T) {
	ctx := context.WithValue(context.Background(), struct{ name string }{"b2"}, "caller-context")
	t.Run("helper_reads_inside_caller_owned_tx_without_nesting", func(t *testing.T) {
		f := b2NewFixture(t)
		f.seedTenant(42, "active", false)
		f.seedUser("u1", 42, true, false)
		f.seedMember("u1", 42, "active", false)
		f.seedOrg("org1", 42, false)
		f.seedOrgTenantMember("org1", 42)
		f.seedKB("kb-owned", 42, false)
		f.seedKB("kb-shared", 99, false)
		f.seedShare("share-live", "kb-shared", "org1", 99, false)
		f.seedKey(9, "fixed", "user_mcp", false, b2UintPtr(42), b2StringPtr("u1"), nil, nil)
		f.seedScope(7, 9, 42, "selected")
		f.seedChild(1, 7, 9, 42, "kb-owned", "owned", nil)
		f.seedChild(2, 7, 9, 42, "kb-shared", "shared", b2StringPtr("share-live"))

		owned := f.helperDB.WithContext(ctx).Begin(&sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
		require.NoError(t, owned.Error)
		held := owned.Statement.ConnPool
		require.NotNil(t, held)
		require.NotSame(t, f.helperDB.Statement.ConnPool, held, "helper must read on the supplied tx pool")
		require.Equal(t, 1, len(f.helperRec.snapshot().Begins), "caller begin reached the driver")
		require.Zero(t, f.helperRec.snapshot().Commits)
		require.Zero(t, f.helperRec.snapshot().Rollbacks)

		var probeMu sync.Mutex
		var probedPools []interface{}
		var probedContexts []context.Context
		require.NoError(t, f.helperDB.Callback().Query().Before("gorm:query").Register("b2_owned_tx_query_probe", func(tx *gorm.DB) {
			probeMu.Lock()
			defer probeMu.Unlock()
			probedPools = append(probedPools, tx.Statement.ConnPool)
			probedContexts = append(probedContexts, tx.Statement.Context)
		}))

		f.helperRec.reset()
		scope, err := readUserMCPTenantScope(ctx, owned, 9, 42)
		require.NoError(t, err)
		require.NotNil(t, scope)
		require.Len(t, scope.KnowledgeBases, 2)
		require.Len(t, f.helperRec.snapshot().Queries, 4)
		require.Empty(t, f.helperRec.snapshot().Execs)
		require.Zero(t, f.helperRec.snapshot().Begins)
		require.Zero(t, f.helperRec.snapshot().Commits)
		require.Zero(t, f.helperRec.snapshot().Rollbacks)
		for _, query := range f.helperRec.snapshot().Queries {
			require.False(t, b2IsTransactionControl(query.SQL))
		}
		probeMu.Lock()
		require.NotEmpty(t, probedPools)
		for i, pool := range probedPools {
			require.Same(t, held, pool, "query %d must keep supplied tx pool", i)
			require.True(t, probedContexts[i] == ctx, "query %d must carry original caller context", i)
		}
		require.Len(t, probedPools, len(f.helperRec.snapshot().Queries))
		probeMu.Unlock()
		helperSnap := f.helperRec.snapshot()

		// The caller retains lifecycle: a second helper read on the same held tx
		// still works, and only the caller's own rollback completes it.
		second, err := readUserMCPTenantScope(ctx, owned, 9, 42)
		require.NoError(t, err)
		require.Equal(t, scope, second)
		require.Zero(t, f.helperRec.snapshot().Commits)
		require.Zero(t, f.helperRec.snapshot().Rollbacks)

		require.NoError(t, owned.Rollback().Error)
		require.Equal(t, 1, f.helperRec.snapshot().Rollbacks)
		require.Zero(t, f.helperRec.snapshot().Commits)

		// Ordinary comparator reads the same persisted state on its own clean
		// handle independent of the caller-owned tx.
		f.ordinaryRec.reset()
		ordinary, ordinaryErr := (&tenantAPIKeyRepository{db: f.ordinaryDB}).GetUserMCPTenantScope(ctx, 9, 42)
		ordinarySnap := f.ordinaryRec.snapshot()
		require.NoError(t, ordinaryErr)
		require.Equal(t, ordinary, scope)
		require.Equal(t, b2QuerySignatures(helperSnap), b2QuerySignatures(ordinarySnap))
		require.Zero(t, ordinarySnap.Begins)
	})

	t.Run("helper_error_does_not_finish_caller_tx", func(t *testing.T) {
		f := b2NewFixture(t)
		f.seedKey(9, "fixed", "user_mcp", false, b2UintPtr(42), b2StringPtr("u1"), nil, nil)

		owned := f.helperDB.WithContext(ctx).Begin(&sql.TxOptions{Isolation: sql.LevelSerializable, ReadOnly: true})
		require.NoError(t, owned.Error)
		f.helperRec.reset()
		scope, err := readUserMCPTenantScope(ctx, owned, 9, 42)
		require.Nil(t, scope)
		require.ErrorIs(t, err, ErrTenantAPIKeyNotFound)
		require.Zero(t, f.helperRec.snapshot().Begins)
		require.Zero(t, f.helperRec.snapshot().Commits)
		require.Zero(t, f.helperRec.snapshot().Rollbacks)

		require.NoError(t, owned.Commit().Error)
		snap := f.helperRec.snapshot()
		require.Equal(t, 1, snap.Commits)
		require.Zero(t, snap.Rollbacks)
		require.Zero(t, snap.Begins)
	})

	t.Run("observer_control_sees_begin_commit_and_nested_savepoint", func(t *testing.T) {
		f := b2NewFixture(t)
		control := f.helperDB.WithContext(ctx).Begin(&sql.TxOptions{Isolation: sql.LevelReadCommitted, ReadOnly: false})
		require.NoError(t, control.Error)
		require.Equal(t, 1, len(f.helperRec.snapshot().Begins))
		require.NoError(t, control.SavePoint("b2_control").Error)
		controlSnap := f.helperRec.snapshot()
		require.NotEmpty(t, controlSnap.Execs)
		require.True(t, b2IsTransactionControl(controlSnap.Execs[0].SQL), "nested savepoint control must be observable: %q", controlSnap.Execs[0].SQL)
		require.NoError(t, control.RollbackTo("b2_control").Error)
		require.NoError(t, control.Commit().Error)
		controlSnap = f.helperRec.snapshot()
		require.Equal(t, 1, controlSnap.Commits)
		require.Zero(t, controlSnap.Rollbacks)
		require.Len(t, controlSnap.Execs, 2)
		for _, exec := range controlSnap.Execs {
			require.True(t, b2IsTransactionControl(exec.SQL), "unexpected exec in control: %q", exec.SQL)
		}
	})
}

func (f *b2Fixture) seedSelectedBaseline() {
	f.t.Helper()
	f.seedTenant(42, "active", false)
	f.seedUser("u1", 42, true, false)
	f.seedMember("u1", 42, "active", false)
	f.seedOrg("org1", 42, false)
	f.seedOrgTenantMember("org1", 42)
	f.seedKB("kb-owned", 42, false)
	f.seedKB("kb-shared", 99, false)
	f.seedShare("share-live", "kb-shared", "org1", 99, false)
	f.seedKey(9, "fixed", "user_mcp", false, b2UintPtr(42), b2StringPtr("u1"), nil, nil)
	f.seedScope(7, 9, 42, "selected")
	f.seedChild(1, 7, 9, 42, "kb-owned", "owned", nil)
	f.seedChild(2, 7, 9, 42, "kb-shared", "shared", b2StringPtr("share-live"))
}

func TestUserMCPTenantScopeReadBodyContextCancellationParity(t *testing.T) {
	t.Run("already_canceled", func(t *testing.T) {
		f := b2NewFixture(t)
		f.seedSelectedBaseline()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		ordinary, helper := f.readBoth(ctx, 9, 42)
		require.Nil(t, ordinary.scope)
		require.Nil(t, helper.scope)
		require.ErrorIs(t, ordinary.err, context.Canceled)
		require.ErrorIs(t, helper.err, context.Canceled)
		require.Equal(t, ordinary.err, helper.err)
		b2RequireDriverParity(t, ordinary.snap, helper.snap, "already canceled")
		require.Empty(t, helper.snap.Queries, "canceled before any driver query")
	})

	t.Run("already_expired_deadline", func(t *testing.T) {
		f := b2NewFixture(t)
		f.seedSelectedBaseline()
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		ordinary, helper := f.readBoth(ctx, 9, 42)
		require.Nil(t, ordinary.scope)
		require.Nil(t, helper.scope)
		require.ErrorIs(t, ordinary.err, context.DeadlineExceeded)
		require.ErrorIs(t, helper.err, context.DeadlineExceeded)
		require.Equal(t, ordinary.err, helper.err)
		b2RequireDriverParity(t, ordinary.snap, helper.snap, "already expired")
		require.Empty(t, helper.snap.Queries, "expired before any driver query")
	})

	t.Run("canceled_inside_held_tx", func(t *testing.T) {
		f := b2NewFixture(t)
		f.seedSelectedBaseline()
		owned := f.helperDB.WithContext(context.Background()).Begin(&sql.TxOptions{ReadOnly: true})
		require.NoError(t, owned.Error)
		f.helperRec.reset()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		scope, err := readUserMCPTenantScope(ctx, owned, 9, 42)
		require.Nil(t, scope)
		require.ErrorIs(t, err, context.Canceled)
		require.Empty(t, f.helperRec.snapshot().Queries)
		require.Zero(t, f.helperRec.snapshot().Commits)
		require.Zero(t, f.helperRec.snapshot().Rollbacks)
		require.NoError(t, owned.Rollback().Error)
		require.Equal(t, 1, f.helperRec.snapshot().Rollbacks)
	})
}

// Driver fault controls below are explicitly labeled fault injection: they
// prove whole-result refusal and error identity preservation on the actual
// native SQLite driver path; they do not attest real storage corruption.
func TestUserMCPTenantScopeReadBodyDriverFaultInjectionControls(t *testing.T) {
	errQuery := errors.New("b2 injected driver query failure")
	errRow := errors.New("b2 injected driver row read failure")

	t.Run("mode_query_failure", func(t *testing.T) {
		f := b2NewFixture(t)
		f.seedSelectedBaseline()
		f.ordinaryRec.setFailQuery(func(sql string, _ []interface{}) error {
			if strings.Contains(sql, "tenant_api_keys") && strings.Contains(sql, "personal_scope_mode") {
				return errQuery
			}
			return nil
		})
		f.helperRec.setFailQuery(func(sql string, _ []interface{}) error {
			if strings.Contains(sql, "tenant_api_keys") && strings.Contains(sql, "personal_scope_mode") {
				return errQuery
			}
			return nil
		})
		ordinary, helper := f.readBoth(context.Background(), 9, 42)
		require.Nil(t, ordinary.scope)
		require.Nil(t, helper.scope)
		require.ErrorIs(t, ordinary.err, errQuery)
		require.ErrorIs(t, helper.err, errQuery)
		b2RequireDriverParity(t, ordinary.snap, helper.snap, "mode query failure")
		require.Len(t, helper.snap.Queries, 1)
		require.ErrorIs(t, helper.snap.Queries[0].Err, errQuery)
		require.GreaterOrEqual(t, ordinary.snap.FailQueryChecks, 1)
		require.GreaterOrEqual(t, ordinary.snap.FailQueryFires, 1)
		require.Zero(t, ordinary.snap.FailNextFires)
		require.GreaterOrEqual(t, helper.snap.FailQueryChecks, 1)
		require.GreaterOrEqual(t, helper.snap.FailQueryFires, 1)
		require.Zero(t, helper.snap.FailNextFires)
	})

	t.Run("parent_query_failure", func(t *testing.T) {
		f := b2NewFixture(t)
		f.seedSelectedBaseline()
		inject := func(sql string, _ []interface{}) error {
			if strings.Contains(sql, "api_key_tenant_scopes") {
				return errQuery
			}
			return nil
		}
		f.ordinaryRec.setFailQuery(inject)
		f.helperRec.setFailQuery(inject)
		ordinary, helper := f.readBoth(context.Background(), 9, 42)
		require.Nil(t, ordinary.scope)
		require.Nil(t, helper.scope)
		require.ErrorIs(t, ordinary.err, errQuery)
		require.ErrorIs(t, helper.err, errQuery)
		b2RequireDriverParity(t, ordinary.snap, helper.snap, "parent query failure")
		require.Len(t, helper.snap.Queries, 2)
		require.ErrorIs(t, helper.snap.Queries[1].Err, errQuery)
		require.GreaterOrEqual(t, ordinary.snap.FailQueryChecks, 1)
		require.GreaterOrEqual(t, ordinary.snap.FailQueryFires, 1)
		require.Zero(t, ordinary.snap.FailNextFires)
		require.GreaterOrEqual(t, helper.snap.FailQueryChecks, 1)
		require.GreaterOrEqual(t, helper.snap.FailQueryFires, 1)
		require.Zero(t, helper.snap.FailNextFires)
	})

	t.Run("child_query_failure", func(t *testing.T) {
		f := b2NewFixture(t)
		f.seedSelectedBaseline()
		inject := func(sql string, _ []interface{}) error {
			if strings.Contains(sql, "api_key_kb_scopes") {
				return errQuery
			}
			return nil
		}
		f.ordinaryRec.setFailQuery(inject)
		f.helperRec.setFailQuery(inject)
		ordinary, helper := f.readBoth(context.Background(), 9, 42)
		require.Nil(t, ordinary.scope)
		require.Nil(t, helper.scope)
		require.ErrorIs(t, ordinary.err, errQuery)
		require.ErrorIs(t, helper.err, errQuery)
		require.NotErrorIs(t, ordinary.err, ErrTenantAPIKeyNotFound)
		require.NotErrorIs(t, helper.err, ErrTenantAPIKeyNotFound)
		b2RequireDriverParity(t, ordinary.snap, helper.snap, "child query failure")
		require.Len(t, helper.snap.Queries, 3)
		require.ErrorIs(t, helper.snap.Queries[2].Err, errQuery)
		require.GreaterOrEqual(t, ordinary.snap.FailQueryChecks, 1)
		require.GreaterOrEqual(t, ordinary.snap.FailQueryFires, 1)
		require.Zero(t, ordinary.snap.FailNextFires)
		require.GreaterOrEqual(t, helper.snap.FailQueryChecks, 1)
		require.GreaterOrEqual(t, helper.snap.FailQueryFires, 1)
		require.Zero(t, helper.snap.FailNextFires)
	})

	t.Run("child_row_read_failure", func(t *testing.T) {
		f := b2NewFixture(t)
		f.seedSelectedBaseline()
		inject := func(sql string, _ []interface{}, call int) error {
			if strings.Contains(sql, "api_key_kb_scopes") && call == 1 {
				return errRow
			}
			return nil
		}
		f.ordinaryRec.setFailNext(inject)
		f.helperRec.setFailNext(inject)
		ordinary, helper := f.readBoth(context.Background(), 9, 42)
		require.Nil(t, ordinary.scope)
		require.Nil(t, helper.scope)
		require.ErrorIs(t, ordinary.err, errRow)
		require.ErrorIs(t, helper.err, errRow)
		b2RequireDriverParity(t, ordinary.snap, helper.snap, "child row failure")
		require.Len(t, helper.snap.Queries, 3)
		require.ErrorIs(t, helper.snap.Queries[2].NextErr, errRow)
		require.GreaterOrEqual(t, helper.snap.Queries[2].CloseCalls, 1)
		require.NotContains(t, helper.snap.Queries[2].SQL, "kb_shares")
		require.GreaterOrEqual(t, ordinary.snap.FailNextChecks, 1)
		require.GreaterOrEqual(t, ordinary.snap.FailNextFires, 1)
		require.Zero(t, ordinary.snap.FailQueryFires)
		require.GreaterOrEqual(t, helper.snap.FailNextChecks, 1)
		require.GreaterOrEqual(t, helper.snap.FailNextFires, 1)
		require.Zero(t, helper.snap.FailQueryFires)
	})

	t.Run("share_query_failure", func(t *testing.T) {
		f := b2NewFixture(t)
		f.seedSelectedBaseline()
		inject := func(sql string, _ []interface{}) error {
			if strings.Contains(sql, "kb_shares") {
				return errQuery
			}
			return nil
		}
		f.ordinaryRec.setFailQuery(inject)
		f.helperRec.setFailQuery(inject)
		ordinary, helper := f.readBoth(context.Background(), 9, 42)
		require.Nil(t, ordinary.scope)
		require.Nil(t, helper.scope)
		require.ErrorIs(t, ordinary.err, errQuery)
		require.ErrorIs(t, helper.err, errQuery)
		b2RequireDriverParity(t, ordinary.snap, helper.snap, "share query failure")
		require.Len(t, helper.snap.Queries, 4)
		require.ErrorIs(t, helper.snap.Queries[3].Err, errQuery)
		require.GreaterOrEqual(t, ordinary.snap.FailQueryChecks, 1)
		require.GreaterOrEqual(t, ordinary.snap.FailQueryFires, 1)
		require.Zero(t, ordinary.snap.FailNextFires)
		require.GreaterOrEqual(t, helper.snap.FailQueryChecks, 1)
		require.GreaterOrEqual(t, helper.snap.FailQueryFires, 1)
		require.Zero(t, helper.snap.FailNextFires)
	})

	t.Run("share_row_read_failure", func(t *testing.T) {
		f := b2NewFixture(t)
		f.seedSelectedBaseline()
		inject := func(sql string, _ []interface{}, call int) error {
			if strings.Contains(sql, "kb_shares") && call == 1 {
				return errRow
			}
			return nil
		}
		f.ordinaryRec.setFailNext(inject)
		f.helperRec.setFailNext(inject)
		ordinary, helper := f.readBoth(context.Background(), 9, 42)
		require.Nil(t, ordinary.scope)
		require.Nil(t, helper.scope)
		require.ErrorIs(t, ordinary.err, errRow)
		require.ErrorIs(t, helper.err, errRow)
		b2RequireDriverParity(t, ordinary.snap, helper.snap, "share row failure")
		require.Len(t, helper.snap.Queries, 4)
		require.ErrorIs(t, helper.snap.Queries[3].NextErr, errRow)
		require.GreaterOrEqual(t, helper.snap.Queries[3].CloseCalls, 1)
		require.GreaterOrEqual(t, ordinary.snap.FailNextChecks, 1)
		require.GreaterOrEqual(t, ordinary.snap.FailNextFires, 1)
		require.Zero(t, ordinary.snap.FailQueryFires)
		require.GreaterOrEqual(t, helper.snap.FailNextChecks, 1)
		require.GreaterOrEqual(t, helper.snap.FailNextFires, 1)
		require.Zero(t, helper.snap.FailQueryFires)
	})

	t.Run("no_fault_hook_negative_control", func(t *testing.T) {
		f := b2NewFixture(t)
		f.seedSelectedBaseline()
		ordinary, helper := f.readBoth(context.Background(), 9, 42)
		require.NotNil(t, ordinary.scope)
		require.NotNil(t, helper.scope)
		require.NoError(t, ordinary.err)
		require.NoError(t, helper.err)
		b2RequireResultParity(t, ordinary, helper, "no fault hook")
		require.Zero(t, ordinary.snap.FailQueryChecks)
		require.Zero(t, ordinary.snap.FailQueryFires)
		require.Zero(t, ordinary.snap.FailNextChecks)
		require.Zero(t, ordinary.snap.FailNextFires)
		require.Zero(t, helper.snap.FailQueryChecks)
		require.Zero(t, helper.snap.FailQueryFires)
		require.Zero(t, helper.snap.FailNextChecks)
		require.Zero(t, helper.snap.FailNextFires)
	})

	t.Run("fault_hook_survives_observation_reset_until_cleared", func(t *testing.T) {
		f := b2NewFixture(t)
		f.seedSelectedBaseline()
		var checked int
		f.helperRec.setFailQuery(func(sql string, _ []interface{}) error {
			if strings.Contains(sql, "personal_scope_mode") {
				checked++
			}
			return nil
		})
		f.helperRec.reset()
		scope, err := readUserMCPTenantScope(context.Background(), f.helperDB, 9, 42)
		require.NoError(t, err)
		require.NotNil(t, scope)
		require.Equal(t, 1, checked)
		snap := f.helperRec.snapshot()
		require.GreaterOrEqual(t, snap.FailQueryChecks, 1)
		require.Zero(t, snap.FailQueryFires)

		f.helperRec.clearFaults()
		f.helperRec.reset()
		_, err = readUserMCPTenantScope(context.Background(), f.helperDB, 9, 42)
		require.NoError(t, err)
		require.Equal(t, 1, checked)
		snap = f.helperRec.snapshot()
		require.Zero(t, snap.FailQueryChecks)
		require.Zero(t, snap.FailQueryFires)
	})
}

// The following controls are explicitly labeled driver fault injections at the
// GORM parent-query plus child-load mapping boundary. They verify that the
// explicit helper maps raw and wrapped gorm.ErrRecordNotFound to
// ErrTenantAPIKeyNotFound exactly where the original First-with-Preload
// errors.Is check does, while unrelated operational errors retain errors.Is
// identity and are never mapped.
func TestUserMCPTenantScopeReadBodyNotFoundSentinelMappingControls(t *testing.T) {
	rawSentinel := gorm.ErrRecordNotFound
	wrappedSentinel := fmt.Errorf("b2 injected wrapped child not-found: %w", gorm.ErrRecordNotFound)
	unrelated := errors.New("b2 injected unrelated operational failure")

	assertMappedNotFound := func(t *testing.T, ordinary, helper b2ReadResult, label string) {
		t.Helper()
		require.Nil(t, ordinary.scope, label+": ordinary refuses whole result")
		require.Nil(t, helper.scope, label+": helper refuses whole result")
		require.ErrorIs(t, ordinary.err, ErrTenantAPIKeyNotFound, label+": ordinary mapped")
		require.ErrorIs(t, helper.err, ErrTenantAPIKeyNotFound, label+": helper mapped")
		require.Equal(t, ordinary.err, helper.err, label+": mapped error value")
		b2RequireDriverParity(t, ordinary.snap, helper.snap, label)
		require.GreaterOrEqual(t, ordinary.snap.FailQueryFires+ordinary.snap.FailNextFires, 1, label+": ordinary injected path fired")
		require.GreaterOrEqual(t, helper.snap.FailQueryFires+helper.snap.FailNextFires, 1, label+": helper injected path fired")
	}

	t.Run("mode_take_not_found_stays_raw", func(t *testing.T) {
		f := b2NewFixture(t)
		f.seedSelectedBaseline()
		inject := func(sql string, _ []interface{}) error {
			if strings.Contains(sql, "tenant_api_keys") && strings.Contains(sql, "personal_scope_mode") {
				return rawSentinel
			}
			return nil
		}
		f.ordinaryRec.setFailQuery(inject)
		f.helperRec.setFailQuery(inject)
		ordinary, helper := f.readBoth(context.Background(), 9, 42)
		require.Nil(t, ordinary.scope)
		require.Nil(t, helper.scope)
		require.ErrorIs(t, ordinary.err, rawSentinel)
		require.ErrorIs(t, helper.err, rawSentinel)
		require.NotErrorIs(t, ordinary.err, ErrTenantAPIKeyNotFound)
		require.NotErrorIs(t, helper.err, ErrTenantAPIKeyNotFound)
		b2RequireDriverParity(t, ordinary.snap, helper.snap, "mode not-found sentinel")
		require.GreaterOrEqual(t, ordinary.snap.FailQueryFires, 1)
		require.GreaterOrEqual(t, helper.snap.FailQueryFires, 1)
	})

	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "parent_query_raw_not_found", err: rawSentinel},
		{name: "parent_query_wrapped_not_found", err: wrappedSentinel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := b2NewFixture(t)
			f.seedSelectedBaseline()
			inject := func(sql string, _ []interface{}) error {
				if strings.Contains(sql, "api_key_tenant_scopes") {
					return tc.err
				}
				return nil
			}
			f.ordinaryRec.setFailQuery(inject)
			f.helperRec.setFailQuery(inject)
			ordinary, helper := f.readBoth(context.Background(), 9, 42)
			assertMappedNotFound(t, ordinary, helper, tc.name)
			require.Len(t, helper.snap.Queries, 2)
			require.GreaterOrEqual(t, ordinary.snap.FailQueryFires, 1)
			require.Zero(t, ordinary.snap.FailNextFires)
		})
	}

	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "child_query_raw_not_found", err: rawSentinel},
		{name: "child_query_wrapped_not_found", err: wrappedSentinel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := b2NewFixture(t)
			f.seedSelectedBaseline()
			inject := func(sql string, _ []interface{}) error {
				if strings.Contains(sql, "api_key_kb_scopes") {
					return tc.err
				}
				return nil
			}
			f.ordinaryRec.setFailQuery(inject)
			f.helperRec.setFailQuery(inject)
			ordinary, helper := f.readBoth(context.Background(), 9, 42)
			assertMappedNotFound(t, ordinary, helper, tc.name)
			require.Len(t, helper.snap.Queries, 3)
			require.ErrorIs(t, helper.snap.Queries[2].Err, gorm.ErrRecordNotFound)
			require.Zero(t, ordinary.snap.FailNextFires)
		})
	}

	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "child_rows_raw_not_found", err: rawSentinel},
		{name: "child_rows_wrapped_not_found", err: wrappedSentinel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := b2NewFixture(t)
			f.seedSelectedBaseline()
			inject := func(sql string, _ []interface{}, call int) error {
				if strings.Contains(sql, "api_key_kb_scopes") && call == 1 {
					return tc.err
				}
				return nil
			}
			f.ordinaryRec.setFailNext(inject)
			f.helperRec.setFailNext(inject)
			ordinary, helper := f.readBoth(context.Background(), 9, 42)
			assertMappedNotFound(t, ordinary, helper, tc.name)
			require.Len(t, helper.snap.Queries, 3)
			require.ErrorIs(t, helper.snap.Queries[2].NextErr, gorm.ErrRecordNotFound)
			require.GreaterOrEqual(t, helper.snap.Queries[2].CloseCalls, 1)
			require.Zero(t, ordinary.snap.FailQueryFires)
		})
	}

	t.Run("child_query_unrelated_operational_error_not_mapped", func(t *testing.T) {
		f := b2NewFixture(t)
		f.seedSelectedBaseline()
		inject := func(sql string, _ []interface{}) error {
			if strings.Contains(sql, "api_key_kb_scopes") {
				return fmt.Errorf("b2 injected unrelated wrapper: %w", unrelated)
			}
			return nil
		}
		f.ordinaryRec.setFailQuery(inject)
		f.helperRec.setFailQuery(inject)
		ordinary, helper := f.readBoth(context.Background(), 9, 42)
		require.Nil(t, ordinary.scope)
		require.Nil(t, helper.scope)
		require.ErrorIs(t, ordinary.err, unrelated)
		require.ErrorIs(t, helper.err, unrelated)
		require.NotErrorIs(t, ordinary.err, ErrTenantAPIKeyNotFound)
		require.NotErrorIs(t, helper.err, ErrTenantAPIKeyNotFound)
		require.NotErrorIs(t, ordinary.err, gorm.ErrRecordNotFound)
		require.NotErrorIs(t, helper.err, gorm.ErrRecordNotFound)
		b2RequireDriverParity(t, ordinary.snap, helper.snap, "child unrelated operational error")
		require.GreaterOrEqual(t, ordinary.snap.FailQueryFires, 1)
		require.GreaterOrEqual(t, helper.snap.FailQueryFires, 1)
	})
}
