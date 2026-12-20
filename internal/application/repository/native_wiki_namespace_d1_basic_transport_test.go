package repository

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// TRANSPORT ONLY: these fixtures exercise the literal SQLite header and
// whole-result gate SQL owned by this file. They do not create an owner,
// install a fake terminal, grant source/namespace authority, or assert the
// integrated D1 lifecycle positives/negatives owned by primary.
const (
	d1BasicTransportTestUserDDL = `CREATE TABLE users (
		id TEXT, username TEXT, email TEXT, password_hash TEXT, avatar TEXT,
		tenant_id INTEGER, is_active INTEGER, can_access_all_tenants INTEGER,
		is_system_admin INTEGER, preferences TEXT, created_at TEXT,
		updated_at TEXT, deleted_at TEXT
	)`
	d1BasicTransportTestMemberDDL = `CREATE TABLE tenant_members (
		id INTEGER PRIMARY KEY AUTOINCREMENT, user_id TEXT, tenant_id INTEGER,
		role TEXT, status TEXT, invited_by TEXT, joined_at TEXT,
		created_at TEXT, updated_at TEXT, deleted_at TEXT
	)`
	d1BasicTransportTestTenantDDL = `CREATE TABLE tenants (
		id INTEGER, name TEXT, description TEXT, status TEXT,
		retriever_engines TEXT, business TEXT, storage_quota INTEGER,
		storage_used INTEGER, context_config TEXT, web_search_config TEXT,
		parser_engine_config TEXT, credentials TEXT, storage_engine_config TEXT,
		default_storage_backend_id TEXT, chat_history_config TEXT,
		retrieval_config TEXT, memory_config TEXT, default_settings TEXT,
		api_principal_config TEXT, created_at TEXT, updated_at TEXT,
		deleted_at TEXT
	)`
)

func d1BasicTransportTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "d1-basic-transport.sqlite")
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{
		DisableAutomaticPing: true,
		Logger:               logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatalf("sqlite pool: %v", err)
	}
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = pool.Close() })
	for _, ddl := range []string{
		d1BasicTransportTestUserDDL,
		d1BasicTransportTestMemberDDL,
		d1BasicTransportTestTenantDDL,
	} {
		if err := db.Exec(ddl).Error; err != nil {
			t.Fatalf("create fixture: %v", err)
		}
	}
	return db
}

func d1BasicTransportTestGate(t *testing.T, db *gorm.DB, gateSQL string, args ...any) bool {
	t.Helper()
	rows, err := db.Raw("SELECT "+gateSQL, args...).Rows()
	if err != nil {
		t.Fatalf("gate query: %v", err)
	}
	if rows == nil {
		t.Fatal("gate query returned nil rows")
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			t.Fatalf("gate next: %v", err)
		}
		t.Fatal("gate query returned no row")
	}
	var matched int64
	if err := rows.Scan(&matched); err != nil {
		t.Fatalf("gate scan: %v", err)
	}
	if rows.Next() {
		t.Fatal("gate query returned extra rows")
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("gate rows: %v", err)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("gate close: %v", err)
	}
	return matched != 0
}

func d1BasicTransportTestInsertUser(
	t *testing.T, db *gorm.DB, id, username, email, passwordHash, avatar, preferences string,
	tenantID int64, active, allTenants, systemAdmin int64, deletedAt any,
) {
	t.Helper()
	const query = `INSERT INTO users(
		id, username, email, password_hash, avatar, tenant_id, is_active,
		can_access_all_tenants, is_system_admin, preferences, created_at,
		updated_at, deleted_at
	) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`
	if err := db.Exec(query, id, username, email, passwordHash, avatar, tenantID,
		active, allTenants, systemAdmin, preferences,
		"2026-01-01T00:00:00Z", "2026-01-01T00:00:00Z", deletedAt).Error; err != nil {
		t.Fatalf("insert user fixture: %v", err)
	}
}

func TestD1BasicTransportHeadersAndWholeGate(t *testing.T) {
	db := d1BasicTransportTestDB(t)
	ctx := context.Background()

	// User header: UTF-8 text with embedded NUL, empty text, SQL NULL
	// deleted_at, integer scalars, and preferences JSON are all measured by
	// direct octet_length without hydrating or parsing the row.
	userID := "u1"
	username := "héllo\x00世界"
	email := "u1@example.test"
	passwordHash := "hash"
	avatar := ""
	preferences := `{"theme":"dark"}`
	createdAt := "2026-01-01T00:00:00Z"
	updatedAt := "2026-01-01T00:00:00Z"
	d1BasicTransportTestInsertUser(t, db, userID, username, email, passwordHash,
		avatar, preferences, 1, 1, 0, 0, nil)

	userHeader, err := d1BasicMeasureHeader(
		db, ctx, types.NativeWikiNamespaceD1User, d1BasicUserHeaderSQL, []any{userID},
	)
	if err != nil {
		t.Fatalf("measure user header: %v", err)
	}
	if userHeader.Kind != types.NativeWikiNamespaceD1User {
		t.Fatalf("user header kind = %v", userHeader.Kind)
	}
	if userHeader.Count != 1 || userHeader.BadTypes != 0 {
		t.Fatalf("user header count/bad = %d/%d", userHeader.Count, userHeader.BadTypes)
	}
	// tenant_id=1, is_active=1, can_access_all_tenants=0 and
	// is_system_admin=0 are each one ASCII byte; deleted_at is SQL NULL.
	wantUserBytes := uint64(len(userID) + len([]byte(username)) + len(email) +
		len(passwordHash) + len(avatar) + len(preferences) + len(createdAt) +
		len(updatedAt) + 4)
	if userHeader.TotalBytes != wantUserBytes {
		t.Fatalf("user total = %d, want %d", userHeader.TotalBytes, wantUserBytes)
	}
	if userHeader.MaxRowBytes != userHeader.TotalBytes {
		t.Fatalf("user max = %d total = %d", userHeader.MaxRowBytes, userHeader.TotalBytes)
	}
	rowLimit := userHeader.MaxRowBytes
	userGateArgs := func(count, max, total, limit uint64) []any {
		return []any{userID, count, max, total, limit}
	}
	if !d1BasicTransportTestGate(t, db, d1BasicUserGateSQL,
		userGateArgs(userHeader.Count, userHeader.MaxRowBytes, userHeader.TotalBytes, rowLimit)...) {
		t.Fatal("exact user whole gate did not match")
	}
	for name, args := range map[string][]any{
		"count": userGateArgs(userHeader.Count+1, userHeader.MaxRowBytes, userHeader.TotalBytes, rowLimit),
		"max":   userGateArgs(userHeader.Count, userHeader.MaxRowBytes+1, userHeader.TotalBytes, rowLimit),
		"total": userGateArgs(userHeader.Count, userHeader.MaxRowBytes, userHeader.TotalBytes+1, rowLimit),
		"limit": userGateArgs(userHeader.Count, userHeader.MaxRowBytes, userHeader.TotalBytes, rowLimit-1),
	} {
		if d1BasicTransportTestGate(t, db, d1BasicUserGateSQL, args...) {
			t.Fatalf("stale user gate (%s) matched", name)
		}
	}

	// Soft-deleted users are excluded by the literal predicate; missing users
	// measure zero in both header and scalar zero-fence forms.
	d1BasicTransportTestInsertUser(t, db, "u-deleted", "deleted", "deleted@example.test",
		"h", "", "{}", 1, 0, 0, 0, "2026-01-02T00:00:00Z")
	deletedHeader, err := d1BasicMeasureHeader(
		db, ctx, types.NativeWikiNamespaceD1User, d1BasicUserHeaderSQL, []any{"u-deleted"},
	)
	if err != nil {
		t.Fatalf("measure deleted user header: %v", err)
	}
	if deletedHeader.Count != 0 || deletedHeader.MaxRowBytes != 0 ||
		deletedHeader.TotalBytes != 0 || deletedHeader.BadTypes != 0 {
		t.Fatalf("deleted user header = %+v", deletedHeader)
	}
	missingFence, err := d1BasicMeasureZeroFence(
		db, ctx, types.NativeWikiNamespaceD1User, d1BasicUserZeroFenceSQL, []any{"u-missing"},
	)
	if err != nil {
		t.Fatalf("measure missing zero-fence: %v", err)
	}
	if missingFence.Kind != types.NativeWikiNamespaceD1User || missingFence.Count != 0 ||
		missingFence.MaxRowBytes != 0 || missingFence.TotalBytes != 0 || missingFence.BadTypes != 0 {
		t.Fatalf("missing zero-fence = %+v", missingFence)
	}
	driftedFence, err := d1BasicMeasureZeroFence(
		db, ctx, types.NativeWikiNamespaceD1User, d1BasicUserZeroFenceSQL, []any{userID},
	)
	if err != nil {
		t.Fatalf("measure drift zero-fence: %v", err)
	}
	if driftedFence.Count != 1 {
		t.Fatalf("drift zero-fence count = %d, want 1", driftedFence.Count)
	}

	// Malformed JSON is still a normal TEXT storage class for transport; the
	// original scanner is expected to observe it after the bounded fetch.
	d1BasicTransportTestInsertUser(t, db, "u-bad-json", "badjson", "badjson@example.test",
		"h", "", "{not-json", 1, 1, 0, 0, nil)
	badJSONHeader, err := d1BasicMeasureHeader(
		db, ctx, types.NativeWikiNamespaceD1User, d1BasicUserHeaderSQL, []any{"u-bad-json"},
	)
	if err != nil {
		t.Fatalf("measure invalid-json user header: %v", err)
	}
	if badJSONHeader.Count != 1 || badJSONHeader.BadTypes != 0 || badJSONHeader.TotalBytes == 0 {
		t.Fatalf("invalid-json user header = %+v", badJSONHeader)
	}

	// Complete membership list includes inactive rows, excludes soft-deleted
	// rows, and gate drift refuses the whole relation rather than filtering.
	memberInsert := `INSERT INTO tenant_members(
		user_id, tenant_id, role, status, invited_by, joined_at, created_at,
		updated_at, deleted_at
	) VALUES(?,?,?,?,?,?,?,?,?)`
	joined := "2026-01-01T00:00:00Z"
	if err := db.Exec(memberInsert, "u-mem", 1, "owner", "active", nil,
		joined, joined, joined, nil).Error; err != nil {
		t.Fatalf("insert member 1: %v", err)
	}
	if err := db.Exec(memberInsert, "u-mem", 2, "contributor", "inactive", "inviter",
		"2026-01-02T00:00:00Z", joined, joined, nil).Error; err != nil {
		t.Fatalf("insert member 2: %v", err)
	}
	if err := db.Exec(memberInsert, "u-mem", 3, "owner", "active", nil,
		joined, joined, joined, "2026-01-03T00:00:00Z").Error; err != nil {
		t.Fatalf("insert deleted member: %v", err)
	}
	listHeader, err := d1BasicMeasureHeader(
		db, ctx, types.NativeWikiNamespaceD1MemberList, d1BasicMemberListHeaderSQL, []any{"u-mem"},
	)
	if err != nil {
		t.Fatalf("measure member list header: %v", err)
	}
	if listHeader.Kind != types.NativeWikiNamespaceD1MemberList ||
		listHeader.Count != 2 || listHeader.BadTypes != 0 {
		t.Fatalf("member list header = %+v", listHeader)
	}
	// Row 1: id 1(1) + user 5 + tenant 1(1) + owner 5 + active 6 + joined 20
	// + created 20 + updated 20 = 78. Row 2: id 2(1) + user 5 + tenant 2(1)
	// + contributor 11 + inactive 8 + inviter 7 + 20 + 20 + 20 = 93.
	if listHeader.MaxRowBytes != 93 || listHeader.TotalBytes != 78+93 {
		t.Fatalf("member list max/total = %d/%d", listHeader.MaxRowBytes, listHeader.TotalBytes)
	}
	listLimit := listHeader.MaxRowBytes
	if !d1BasicTransportTestGate(t, db, d1BasicMemberListGateSQL,
		"u-mem", listHeader.Count, listHeader.MaxRowBytes, listHeader.TotalBytes, listLimit) {
		t.Fatal("exact member list whole gate did not match")
	}
	if d1BasicTransportTestGate(t, db, d1BasicMemberListGateSQL,
		"u-mem", listHeader.Count-1, listHeader.MaxRowBytes, listHeader.TotalBytes, listLimit) {
		t.Fatal("member list count drift gate matched")
	}
	if d1BasicTransportTestGate(t, db, d1BasicMemberListGateSQL,
		"u-mem", listHeader.Count, listHeader.MaxRowBytes, listHeader.TotalBytes+1, listLimit) {
		t.Fatal("member list total drift gate matched")
	}

	// Tenant batch header preserves IN-list duplicate/missing/soft-delete
	// semantics: duplicate input still counts each row once, deleted rows are
	// absent, and the same whole gate applies.
	tenantInsert := `INSERT INTO tenants(
		id, name, description, status, retriever_engines, business,
		storage_quota, storage_used, context_config, web_search_config,
		parser_engine_config, credentials, storage_engine_config,
		default_storage_backend_id, chat_history_config, retrieval_config,
		memory_config, default_settings, api_principal_config, created_at,
		updated_at, deleted_at
	) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`
	tenantInsertArgs := func(id int64, name string, credentials, apiConfig string, deletedAt any) []any {
		return []any{id, name, "desc", "active", "{}", "business", int64(100),
			int64(20), "{}", "{}", "{}", credentials, "{}", nil, "{}", "{}",
			"{}", "{}", apiConfig, joined, joined, deletedAt}
	}
	if err := db.Exec(tenantInsert,
		tenantInsertArgs(1, "tenant-one", "{}", "{}", nil)...).Error; err != nil {
		t.Fatalf("insert tenant 1: %v", err)
	}
	if err := db.Exec(tenantInsert,
		tenantInsertArgs(2, "tenant-two", "{}", "{}", joined)...).Error; err != nil {
		t.Fatalf("insert deleted tenant: %v", err)
	}
	tenantPredicate := d1BasicTenantPredicate(3)
	tenantHeaderSQL := d1BasicTenantHeaderSQL(tenantPredicate)
	tenantArgs := d1BasicTenantArgs([]uint64{1, 1, 2})
	tenantHeader, err := d1BasicMeasureHeader(
		db, ctx, types.NativeWikiNamespaceD1Tenants, tenantHeaderSQL, tenantArgs,
	)
	if err != nil {
		t.Fatalf("measure tenant header: %v", err)
	}
	if tenantHeader.Kind != types.NativeWikiNamespaceD1Tenants ||
		tenantHeader.Count != 1 || tenantHeader.BadTypes != 0 || tenantHeader.TotalBytes == 0 {
		t.Fatalf("tenant header = %+v", tenantHeader)
	}
	tenantGateSQL := d1BasicTenantGateSQL(tenantPredicate)
	tenantLimit := tenantHeader.MaxRowBytes
	if !d1BasicTransportTestGate(t, db, tenantGateSQL,
		append(append([]any{}, tenantArgs...),
			tenantHeader.Count, tenantHeader.MaxRowBytes,
			tenantHeader.TotalBytes, tenantLimit)...) {
		t.Fatal("exact tenant whole gate did not match")
	}
	if d1BasicTransportTestGate(t, db, tenantGateSQL,
		append(append([]any{}, tenantArgs...),
			tenantHeader.Count, tenantHeader.MaxRowBytes+1,
			tenantHeader.TotalBytes, tenantLimit)...) {
		t.Fatal("tenant max drift gate matched")
	}
}

func TestD1BasicTransportOversizedColumnsWholeListAndFrontier(t *testing.T) {
	db := d1BasicTransportTestDB(t)
	ctx := context.Background()

	// Oversized selected-but-json-ignored/config columns are part of the
	// literal byte header. The owner decides resource refusal; this fixture
	// only proves that the transport header measured the true bytes.
	huge := strings.Repeat("x", 300<<10)
	d1BasicTransportTestInsertUser(t, db, "u-huge", "huge", "huge@example.test",
		huge, "", `{"k":"`+huge+`"}`, 1, 1, 0, 0, nil)
	hugeUserHeader, err := d1BasicMeasureHeader(
		db, ctx, types.NativeWikiNamespaceD1User, d1BasicUserHeaderSQL, []any{"u-huge"},
	)
	if err != nil {
		t.Fatalf("measure huge user header: %v", err)
	}
	if hugeUserHeader.Count != 1 || hugeUserHeader.BadTypes != 0 ||
		hugeUserHeader.MaxRowBytes <= 256<<10 || hugeUserHeader.TotalBytes != hugeUserHeader.MaxRowBytes {
		t.Fatalf("huge user header = %+v", hugeUserHeader)
	}
	if !d1BasicTransportTestGate(t, db, d1BasicUserGateSQL,
		"u-huge", hugeUserHeader.Count, hugeUserHeader.MaxRowBytes,
		hugeUserHeader.TotalBytes, hugeUserHeader.MaxRowBytes) {
		t.Fatal("exact huge user whole gate did not match")
	}

	// Tenant credentials and json:- api_principal_config are both included in
	// the fixed projection size manifest.
	tenantInsert := `INSERT INTO tenants(
		id, name, description, status, retriever_engines, business,
		storage_quota, storage_used, context_config, web_search_config,
		parser_engine_config, credentials, storage_engine_config,
		default_storage_backend_id, chat_history_config, retrieval_config,
		memory_config, default_settings, api_principal_config, created_at,
		updated_at, deleted_at
	) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`
	joined := "2026-01-01T00:00:00Z"
	tenantInsertArgs := func(id int64, name, credentials, apiConfig string) []any {
		return []any{id, name, "desc", "active", "{}", "business", int64(100),
			int64(20), "{}", "{}", "{}", credentials, "{}", nil, "{}", "{}",
			"{}", "{}", apiConfig, joined, joined, nil}
	}
	if err := db.Exec(tenantInsert,
		tenantInsertArgs(1, "small", "{}", "{}")...).Error; err != nil {
		t.Fatalf("insert small tenant: %v", err)
	}
	// Same length id/name as tenant 1 keeps the non-credential bytes equal.
	if err := db.Exec(tenantInsert,
		tenantInsertArgs(2, "biigg", huge, huge)...).Error; err != nil {
		t.Fatalf("insert big tenant: %v", err)
	}
	measureTenant := func(id uint64) types.NativeWikiNamespaceD1Header {
		t.Helper()
		predicate := d1BasicTenantPredicate(1)
		header, err := d1BasicMeasureHeader(
			db, ctx, types.NativeWikiNamespaceD1Tenants,
			d1BasicTenantHeaderSQL(predicate), d1BasicTenantArgs([]uint64{id}),
		)
		if err != nil {
			t.Fatalf("measure tenant %d: %v", id, err)
		}
		return header
	}
	smallTenant := measureTenant(1)
	bigTenant := measureTenant(2)
	if smallTenant.Count != 1 || bigTenant.Count != 1 || smallTenant.BadTypes != 0 || bigTenant.BadTypes != 0 {
		t.Fatalf("tenant headers small=%+v big=%+v", smallTenant, bigTenant)
	}
	wantDelta := uint64(2 * (len(huge) - len("{}")))
	if bigTenant.MaxRowBytes != smallTenant.MaxRowBytes+wantDelta {
		t.Fatalf("tenant credential delta = %d, want %d",
			bigTenant.MaxRowBytes-smallTenant.MaxRowBytes, wantDelta)
	}
	if bigTenant.MaxRowBytes <= 256<<10 {
		t.Fatalf("big tenant max = %d, want > 256KiB", bigTenant.MaxRowBytes)
	}

	// A tiny first membership row plus a giant last row must be measured as a
	// whole relation. A gate using only the tiny row's max refuses instead of
	// returning a prefix success.
	memberInsert := `INSERT INTO tenant_members(
		user_id, tenant_id, role, status, invited_by, joined_at, created_at,
		updated_at, deleted_at
	) VALUES(?,?,?,?,?,?,?,?,?)`
	if err := db.Exec(memberInsert, "u-last", 1, "owner", "active", nil,
		joined, joined, joined, nil).Error; err != nil {
		t.Fatalf("insert first member: %v", err)
	}
	if err := db.Exec(memberInsert, "u-last", 2, "contributor", "inactive", huge,
		"2026-01-02T00:00:00Z", joined, joined, nil).Error; err != nil {
		t.Fatalf("insert giant last member: %v", err)
	}
	lastHeader, err := d1BasicMeasureHeader(
		db, ctx, types.NativeWikiNamespaceD1MemberList, d1BasicMemberListHeaderSQL, []any{"u-last"},
	)
	if err != nil {
		t.Fatalf("measure last-row list header: %v", err)
	}
	if lastHeader.Count != 2 || lastHeader.BadTypes != 0 ||
		lastHeader.MaxRowBytes < uint64(len(huge)) || lastHeader.TotalBytes <= lastHeader.MaxRowBytes {
		t.Fatalf("last-row list header = %+v", lastHeader)
	}
	firstRowMax := lastHeader.TotalBytes - lastHeader.MaxRowBytes
	if firstRowMax >= lastHeader.MaxRowBytes {
		t.Fatalf("fixture row sizes first=%d max=%d", firstRowMax, lastHeader.MaxRowBytes)
	}
	if !d1BasicTransportTestGate(t, db, d1BasicMemberListGateSQL,
		"u-last", lastHeader.Count, lastHeader.MaxRowBytes,
		lastHeader.TotalBytes, lastHeader.MaxRowBytes) {
		t.Fatal("exact whole-list gate did not match")
	}
	if d1BasicTransportTestGate(t, db, d1BasicMemberListGateSQL,
		"u-last", lastHeader.Count, firstRowMax,
		lastHeader.TotalBytes, firstRowMax) {
		t.Fatal("prefix-only max gate matched instead of refusing the whole relation")
	}

	// The 4097-row sentinel is reported honestly by the literal bounded
	// relation; owner frontier refusal remains primary's integrated test.
	const frontierInsert = `WITH RECURSIVE seq(x) AS (
		SELECT 1 UNION ALL SELECT x+1 FROM seq WHERE x < 4097
	)
	INSERT INTO tenant_members(
		user_id, tenant_id, role, status, invited_by, joined_at, created_at,
		updated_at, deleted_at
	)
	SELECT 'u-frontier', 1, 'contributor', 'active', NULL, ?, ?, ?, NULL FROM seq`
	if err := db.Exec(frontierInsert, joined, joined, joined).Error; err != nil {
		t.Fatalf("insert 4097 frontier members: %v", err)
	}
	frontierHeader, err := d1BasicMeasureHeader(
		db, ctx, types.NativeWikiNamespaceD1MemberList, d1BasicMemberListHeaderSQL, []any{"u-frontier"},
	)
	if err != nil {
		t.Fatalf("measure frontier list header: %v", err)
	}
	if frontierHeader.Count != d1BasicListLimit || frontierHeader.BadTypes != 0 {
		t.Fatalf("frontier header count = %d bad = %d", frontierHeader.Count, frontierHeader.BadTypes)
	}
}
