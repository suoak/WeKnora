package repository

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	sqlite3 "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Transport-only minimal dedicated DDL: these fixtures exercise the SQLite
// channel-header transport engine property and metadata profile checks. They
// are NOT publication, source-authority, lease, or approval evidence.
const wikiHeaderTestDDL = `CREATE TABLE data_sources (
	id TEXT, tenant_id INTEGER, knowledge_base_id TEXT,
	type TEXT, status TEXT, legacy_access_state TEXT,
	config BLOB, owner_user_id TEXT, deleted_at TEXT
)`

// Same closed datasource recipe with no affinity on legacy_access_state (one
// selected field) so genuine REAL values retain their storage class instead of
// being converted to TEXT by column affinity. Transport test fixture only.
const wikiHeaderRealTestDDL = `CREATE TABLE data_sources (
	id TEXT, tenant_id INTEGER, knowledge_base_id TEXT,
	type TEXT, status TEXT, legacy_access_state,
	config BLOB, owner_user_id TEXT, deleted_at TEXT
)`

func wikiHeaderTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "channel-header.sqlite")
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{
		DisableAutomaticPing: true, Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = pool.Close() })
	require.NoError(t, db.Exec(wikiHeaderTestDDL).Error)
	require.NoError(t, db.Exec(
		`INSERT INTO data_sources(id,tenant_id,knowledge_base_id,type,status,legacy_access_state,config,owner_user_id,deleted_at)
		 VALUES(?,?,?,?,?,?,?,?,?)`,
		"row", int64(1), "kb", "browser", "active", "managed", []byte("seed"), "owner", nil,
	).Error)
	return db
}

func wikiHeaderTestRawQuery(t *testing.T, db *gorm.DB, query string, args ...any) (rows [][]any) {
	t.Helper()
	rs, err := db.Raw(query, args...).Rows()
	require.NoError(t, err)
	defer func() { require.NoError(t, rs.Close()) }()
	cols, err := rs.Columns()
	require.NoError(t, err)
	for rs.Next() {
		values := make([]any, len(cols))
		dest := make([]any, len(cols))
		for i := range values {
			dest[i] = &values[i]
		}
		require.NoError(t, rs.Scan(dest...))
		rows = append(rows, values)
	}
	require.NoError(t, rs.Err())
	return rows
}

func wikiHeaderTestScalarString(t *testing.T, db *gorm.DB, query string, args ...any) string {
	t.Helper()
	rows := wikiHeaderTestRawQuery(t, db, query, args...)
	require.Len(t, rows, 1)
	value, ok := rows[0][0].(string)
	require.True(t, ok, "expected text scalar, got %T", rows[0][0])
	return value
}

func wikiHeaderTestScalarInt(t *testing.T, db *gorm.DB, query string, args ...any) int64 {
	t.Helper()
	rows := wikiHeaderTestRawQuery(t, db, query, args...)
	require.Len(t, rows, 1)
	value, ok := rows[0][0].(int64)
	require.True(t, ok, "expected integer scalar, got %T", rows[0][0])
	return value
}

// Genuine SQLite driver/DML tests (minimal dedicated DDL) for valid UTF8 with
// Unicode/NUL, raw BLOB bytes, SQL NULL/type distinction and unshadowed engine
// metadata. No source or publication authority is claimed.
func TestWikiNativeChannelHeaderSQLiteValidUTF8AndTypes(t *testing.T) {
	db := wikiHeaderTestDB(t)
	transport := &wikiNativeChannelTransport{}
	allColumns := []string{"id", "tenant_id", "knowledge_base_id", "type", "status", "legacy_access_state", "config", "owner_user_id", "deleted_at"}

	unicodeText := "héllo\x00世界\U0001F600"
	unicodeBytes := []byte(unicodeText)
	blobBytes := []byte{0x00, 0xff, 'A', 0x00, 0x80}
	row := func() *wikiNativeChannelTuple {
		tuple, err := transport.tuple(db, "datasource", "row", 1, "kb")
		require.NoError(t, err)
		require.NotNil(t, tuple)
		require.True(t, tuple.present)
		return tuple
	}
	update := func(column string, value any) {
		t.Helper()
		require.NoError(t, db.Exec(`UPDATE data_sources SET `+`"`+column+`"`+`=? WHERE id=?`, value, "row").Error)
	}

	// Valid UTF8 TEXT including embedded NUL and multi-byte runes; byte length,
	// not rune count, drives the header sum and the same-fetch predicate.
	update("config", string(unicodeBytes))
	textTuple := row()
	require.Equal(t, unicodeBytes, textTuple.values["config"])
	require.Len(t, textTuple.values, len(allColumns))
	require.Equal(t, int64(len(unicodeBytes)), wikiHeaderTestScalarInt(t, db, `SELECT octet_length("config") FROM data_sources WHERE id=?`, "row"))
	require.Equal(t, int64(len(unicodeBytes)), wikiHeaderTestScalarInt(t, db, `SELECT length(CAST("config" AS BLOB)) FROM data_sources WHERE id=?`, "row"))
	require.Equal(t, "text", wikiHeaderTestScalarString(t, db, `SELECT typeof("config") FROM data_sources WHERE id=?`, "row"))

	// Raw BLOB bytes including NUL/0xff are preserved verbatim.
	update("config", blobBytes)
	blobTuple := row()
	require.Equal(t, blobBytes, blobTuple.values["config"])
	require.Equal(t, "blob", wikiHeaderTestScalarString(t, db, `SELECT typeof("config") FROM data_sources WHERE id=?`, "row"))
	require.Equal(t, int64(len(blobBytes)), wikiHeaderTestScalarInt(t, db, `SELECT octet_length("config") FROM data_sources WHERE id=?`, "row"))

	// A TEXT and BLOB with identical valid UTF8 bytes remain distinct in the
	// tuple digest.
	sameBytes := []byte("A\x00B")
	update("config", sameBytes)
	sameBytesBlobTuple := row()
	require.Equal(t, sameBytes, sameBytesBlobTuple.values["config"])
	require.Equal(t, "blob", wikiHeaderTestScalarString(t, db, `SELECT typeof("config") FROM data_sources WHERE id=?`, "row"))
	update("config", string(sameBytes))
	sameBytesTextTuple := row()
	require.Equal(t, sameBytes, sameBytesTextTuple.values["config"])
	require.NotEqual(t, sameBytesBlobTuple.stamp, sameBytesTextTuple.stamp)
	require.Equal(t, "text", wikiHeaderTestScalarString(t, db, `SELECT typeof("config") FROM data_sources WHERE id=?`, "row"))

	// SQL NULL, empty TEXT and empty BLOB remain distinct and count as 0 bytes.
	update("config", nil)
	nullTuple := row()
	require.Nil(t, nullTuple.values["config"])
	require.Equal(t, "null", wikiHeaderTestScalarString(t, db, `SELECT typeof("config") FROM data_sources WHERE id=?`, "row"))
	require.Equal(t, int64(0), wikiHeaderTestScalarInt(t, db, `SELECT COALESCE(octet_length("config"),0) FROM data_sources WHERE id=?`, "row"))

	update("config", "")
	emptyTextTuple := row()
	require.Len(t, emptyTextTuple.values["config"], 0)
	require.Equal(t, "text", wikiHeaderTestScalarString(t, db, `SELECT typeof("config") FROM data_sources WHERE id=?`, "row"))
	require.Equal(t, int64(0), wikiHeaderTestScalarInt(t, db, `SELECT octet_length("config") FROM data_sources WHERE id=?`, "row"))

	update("config", []byte{})
	emptyBlobTuple := row()
	require.Len(t, emptyBlobTuple.values["config"], 0)
	require.Equal(t, "blob", wikiHeaderTestScalarString(t, db, `SELECT typeof("config") FROM data_sources WHERE id=?`, "row"))
	require.Equal(t, int64(0), wikiHeaderTestScalarInt(t, db, `SELECT octet_length("config") FROM data_sources WHERE id=?`, "row"))

	require.NotEqual(t, nullTuple.stamp, emptyTextTuple.stamp)
	require.NotEqual(t, emptyTextTuple.stamp, emptyBlobTuple.stamp)
	require.NotEqual(t, nullTuple.stamp, emptyBlobTuple.stamp)

	// Scalar storage classes keep driver bytes via CAST AS BLOB and agree with
	// octet_length in this UTF8-only profile for INTEGER and REAL columns.
	for _, tc := range []struct {
		value any
		want  string
	}{
		{int64(42), "42"},
		{float64(1.5), "1.5"},
	} {
		update("status", tc.value)
		scalarTuple := row()
		require.Equal(t, []byte(tc.want), scalarTuple.values["status"])
		got := wikiHeaderTestScalarInt(t, db, `SELECT octet_length("status") FROM data_sources WHERE id=?`, "row")
		cast := wikiHeaderTestScalarInt(t, db, `SELECT length(CAST("status" AS BLOB)) FROM data_sources WHERE id=?`, "row")
		require.Equal(t, int64(len(tc.want)), got)
		require.Equal(t, cast, got)
	}
	update("status", "active")

	// Remaining recipe columns tolerate NULL while the row identity matches.
	for _, column := range allColumns {
		if column == "id" || column == "tenant_id" || column == "knowledge_base_id" {
			continue
		}
		update(column, nil)
	}
	missing, err := transport.tuple(db, "datasource", "row", 1, "kb")
	require.NoError(t, err)
	require.NotNil(t, missing)
	// Row still exists with NULL content, so present is true and NULL values are kept.
	require.True(t, missing.present)
	require.Nil(t, missing.values["config"])

	// Duplicate rows are refused as a row-policy refusal, not a budget/profile
	// fallback.
	require.NoError(t, db.Exec(
		`INSERT INTO data_sources(id,tenant_id,knowledge_base_id,type,status,legacy_access_state,config,owner_user_id,deleted_at)
		 SELECT id,tenant_id,knowledge_base_id,type,status,legacy_access_state,config,owner_user_id,deleted_at FROM data_sources`,
	).Error)
	dup, err := transport.tuple(db, "datasource", "row", 1, "kb")
	require.Nil(t, dup)
	require.ErrorIs(t, err, types.ErrAssetNotVisible)
	require.True(t, WikiLinkReadDenied(err), "duplicate row denial stays the ordinary AssetNotVisible denial")
}

// Genuine stored REAL values (not TEXT-affinity conversion) in one
// closed-recipe selected field: octet_length header counts, CAST AS BLOB
// hydration bytes and the tuple stamp must agree for representative finite
// positive/negative, fractional and exponent values. Transport-only evidence
// using minimal dedicated DDL; no source or publication authority is claimed.
func TestWikiNativeChannelHeaderSQLiteRealStorageBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "channel-header-real.sqlite")
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{
		DisableAutomaticPing: true, Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = pool.Close() })
	require.NoError(t, db.Exec(wikiHeaderRealTestDDL).Error)
	require.NoError(t, db.Exec(
		`INSERT INTO data_sources(id,tenant_id,knowledge_base_id,type,status,legacy_access_state,config,owner_user_id,deleted_at)
		 VALUES(?,?,?,?,?,?,?,?,?)`,
		"row", int64(1), "kb", "browser", "active", float64(1.5), []byte("seed"), "owner", nil,
	).Error)

	transport := &wikiNativeChannelTransport{}
	update := func(value any) {
		t.Helper()
		require.NoError(t, db.Exec(`UPDATE data_sources SET "legacy_access_state"=? WHERE id=?`, value, "row").Error)
	}
	row := func() *wikiNativeChannelTuple {
		t.Helper()
		tuple, err := transport.tuple(db, "datasource", "row", 1, "kb")
		require.NoError(t, err)
		require.NotNil(t, tuple)
		require.True(t, tuple.present)
		return tuple
	}

	seen := map[[32]byte]string{}
	for _, tc := range []struct {
		name       string
		value      float64
		negative   bool
		fraction   bool
		exponentAt string
	}{
		{name: "positive_fraction", value: 12.5, fraction: true},
		{name: "negative_fraction", value: -0.25, negative: true, fraction: true},
		{name: "positive_exponent", value: 1e20, exponentAt: "e+"},
		{name: "negative_exponent", value: -1.25e-7, negative: true, exponentAt: "e-"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			update(tc.value)
			require.Equal(t, "real", wikiHeaderTestScalarString(t, db,
				`SELECT typeof("legacy_access_state") FROM data_sources WHERE id=?`, "row"),
				"fixture must retain the REAL storage class, not TEXT affinity conversion")
			rows := wikiHeaderTestRawQuery(t, db,
				`SELECT CAST("legacy_access_state" AS BLOB) FROM data_sources WHERE id=?`, "row")
			require.Len(t, rows, 1)
			castBytes, ok := rows[0][0].([]byte)
			require.True(t, ok, "expected CAST AS BLOB bytes, got %T", rows[0][0])
			require.NotEmpty(t, castBytes)
			castLen := wikiHeaderTestScalarInt(t, db,
				`SELECT length(CAST("legacy_access_state" AS BLOB)) FROM data_sources WHERE id=?`, "row")
			octetLen := wikiHeaderTestScalarInt(t, db,
				`SELECT octet_length("legacy_access_state") FROM data_sources WHERE id=?`, "row")
			require.Equal(t, int64(len(castBytes)), castLen)
			require.Equal(t, castLen, octetLen, "direct octet_length must match CAST AS BLOB byte count")

			tuple := row()
			require.Equal(t, castBytes, tuple.values["legacy_access_state"],
				"hydrated tuple bytes must match CAST AS BLOB bytes")
			require.Equal(t, tuple, row(), "repeat tuple for unchanged REAL value must be stable")
			if prior, dup := seen[tuple.stamp]; dup {
				t.Fatalf("distinct REAL values %q and %q produced the same stamp", prior, tc.name)
			}
			seen[tuple.stamp] = tc.name

			text := string(castBytes)
			if tc.negative {
				require.True(t, strings.HasPrefix(text, "-"), "negative REAL rendering %q", text)
			} else {
				require.False(t, strings.HasPrefix(text, "-"), "positive REAL rendering %q", text)
			}
			if tc.fraction {
				require.Contains(t, text, ".", "fractional REAL rendering %q", text)
			}
			if tc.exponentAt != "" {
				require.Contains(t, text, tc.exponentAt, "exponent REAL rendering %q", text)
			}
		})
	}
}

// A SQLite database created with UTF-16 encoding must refuse before header
// counting; UTF8 driver bytes would otherwise not be comparable. The fixture
// sets encoding only on a fresh test-only database before schema creation;
// production code never mutates PRAGMA encoding.
func TestWikiNativeChannelHeaderSQLiteRefusesUTF16Encoding(t *testing.T) {
	for _, encoding := range []string{"UTF-16le", "UTF-16be"} {
		t.Run(encoding, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "utf16.sqlite")
			raw, err := sql.Open("sqlite3", path)
			require.NoError(t, err)
			require.NoError(t, raw.Ping())
			_, err = raw.Exec("PRAGMA encoding='" + encoding + "'")
			require.NoError(t, err)
			_, err = raw.Exec(wikiHeaderTestDDL)
			require.NoError(t, err)
			_, err = raw.Exec(
				`INSERT INTO data_sources(id,tenant_id,knowledge_base_id,type,status,legacy_access_state,config,owner_user_id,deleted_at)
				 VALUES(?,?,?,?,?,?,?,?,?)`,
				"row", int64(1), "kb", "browser", "active", "managed", "世界", "owner", nil,
			)
			require.NoError(t, err)
			require.NoError(t, raw.Close())

			db, err := gorm.Open(sqlite.Open(path), &gorm.Config{
				DisableAutomaticPing: true, Logger: logger.Default.LogMode(logger.Silent),
			})
			require.NoError(t, err)
			pool, err := db.DB()
			require.NoError(t, err)
			t.Cleanup(func() { _ = pool.Close() })
			require.Equal(t, encoding, wikiHeaderTestScalarString(t, db, "PRAGMA encoding"))

			var queries []string
			callbackName := "test:wiki-header-utf16-" + strings.ReplaceAll(encoding, "-", "")
			require.NoError(t, db.Callback().Row().Before("gorm:row").Register(callbackName, func(work *gorm.DB) {
				queries = append(queries, work.Statement.SQL.String())
			}))
			t.Cleanup(func() { _ = db.Callback().Row().Remove(callbackName) })

			tuple, err := (&wikiNativeChannelTransport{}).tuple(db, "datasource", "row", 1, "kb")
			require.Nil(t, tuple)
			require.ErrorIs(t, err, errWikiNativeChannelSQLiteProfile)
			require.False(t, WikiLinkReadDenied(err))
			require.NotEmpty(t, queries)
			for _, query := range queries {
				require.NotContains(t, query, "SELECT count(*) AS count")
				require.NotContains(t, query, "typeof(")
			}
		})
	}
}

// shadowSQLiteConnector wraps genuine go-sqlite3 connections and installs an
// application-defined octet_length that shadows the SQLite builtin. This is a
// test-only capability fixture, not a fake Rows implementation.
type shadowSQLiteConnector struct {
	dsn  string
	impl func(string) int
}

func (c *shadowSQLiteConnector) Driver() driver.Driver { return &sqlite3.SQLiteDriver{} }

func (c *shadowSQLiteConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := (&sqlite3.SQLiteDriver{}).Open(c.dsn)
	if err != nil {
		return nil, err
	}
	sqliteConn, ok := conn.(*sqlite3.SQLiteConn)
	if !ok {
		_ = conn.Close()
		return nil, fmt.Errorf("unexpected SQLite conn type %T", conn)
	}
	if err := sqliteConn.RegisterFunc("octet_length", c.impl, true); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func TestWikiNativeChannelHeaderSQLiteRefusesShadowedBuiltin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shadow.sqlite")
	pool := sql.OpenDB(&shadowSQLiteConnector{
		dsn:  path,
		impl: func(string) int { return 0 },
	})
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = pool.Close() })
	db, err := gorm.Open(sqlite.New(sqlite.Config{Conn: pool}), &gorm.Config{
		DisableAutomaticPing: true, Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	require.NoError(t, db.Exec(wikiHeaderTestDDL).Error)
	require.NoError(t, db.Exec(
		`INSERT INTO data_sources(id,tenant_id,knowledge_base_id,type,status,legacy_access_state,config,owner_user_id,deleted_at)
		 VALUES(?,?,?,?,?,?,?,?,?)`,
		"row", int64(1), "kb", "browser", "active", "managed", []byte("payload"), "owner", nil,
	).Error)

	// Prove the application function actually shadows the builtin on this
	// genuine connection and is visible as non-builtin metadata.
	require.Equal(t, int64(0), wikiHeaderTestScalarInt(t, db, "SELECT octet_length('abc')"))
	rows := wikiHeaderTestRawQuery(t, db, "SELECT name,builtin,type,enc,narg,flags FROM pragma_function_list WHERE name='octet_length' ORDER BY builtin")
	require.Len(t, rows, 2, "expected both the builtin row and the shadowing app function row")

	tuple, err := (&wikiNativeChannelTransport{}).tuple(db, "datasource", "row", 1, "kb")
	require.Nil(t, tuple)
	require.ErrorIs(t, err, errWikiNativeChannelSQLiteProfile)
	require.False(t, WikiLinkReadDenied(err))
}

// Metadata query errors and cancellation are propagated before any header or
// hydration query; the profile refusal never falls back to CAST.
func TestWikiNativeChannelHeaderSQLiteProfileErrorsAndCancel(t *testing.T) {
	for _, tc := range []struct {
		name  string
		match string
	}{
		{name: "encoding_error", match: "PRAGMA encoding"},
		{name: "function_list_error", match: "pragma_function_list"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, cancel := range []bool{false, true} {
				name := "error"
				if cancel {
					name = "cancel"
				}
				t.Run(name, func(t *testing.T) {
					db := wikiHeaderTestDB(t)
					ctx, cancelFn := context.WithCancel(context.Background())
					defer cancelFn()
					db = db.WithContext(ctx)
					queryFailure := errors.New("metadata query failure")
					var queries []string
					callbackName := "test:wiki-header-profile-" + tc.name + "-" + name
					require.NoError(t, db.Callback().Row().Before("gorm:row").Register(callbackName, func(work *gorm.DB) {
						queries = append(queries, work.Statement.SQL.String())
						if strings.Contains(work.Statement.SQL.String(), tc.match) {
							if cancel {
								cancelFn()
								work.AddError(work.Statement.Context.Err())
								return
							}
							work.AddError(queryFailure)
						}
					}))
					t.Cleanup(func() { _ = db.Callback().Row().Remove(callbackName) })

					tuple, err := (&wikiNativeChannelTransport{}).tuple(db, "datasource", "row", 1, "kb")
					require.Nil(t, tuple)
					if cancel {
						require.ErrorIs(t, err, context.Canceled)
					} else {
						require.ErrorIs(t, err, queryFailure)
					}
					require.False(t, WikiLinkReadDenied(err))
					for _, query := range queries {
						require.NotContains(t, query, "SELECT count(*) AS count")
						require.NotContains(t, query, "typeof(")
					}
				})
			}
		})
	}
}

// A non-owner budget DB is rejected before any SQLite metadata query or
// header read. The zero-byte owner check preserves the shared operation budget.
func TestWikiNativeChannelHeaderSQLiteBudgetOwnershipBeforeMetadata(t *testing.T) {
	db := wikiHeaderTestDB(t)
	var queries []string
	callbackName := "test:wiki-header-budget-owner"
	require.NoError(t, db.Callback().Row().Before("gorm:row").Register(callbackName, func(work *gorm.DB) {
		queries = append(queries, work.Statement.SQL.String())
	}))
	t.Cleanup(func() { _ = db.Callback().Row().Remove(callbackName) })

	tuple, err := (&wikiNativeChannelTransport{budgetDB: db}).tuple(db, "datasource", "row", 1, "kb")
	require.Nil(t, tuple)
	require.ErrorIs(t, err, types.ErrAssetNotVisible)
	require.Empty(t, queries, "non-owner budget must fail before metadata SQL")
}

// Growth between header and hydration is still rejected by the same-fetch
// length predicate; this is not treated as a row-policy denial.
func TestWikiNativeChannelHeaderSQLiteSameFetchGrowthRefusal(t *testing.T) {
	db := wikiHeaderTestDB(t)
	callbackName := "test:wiki-header-growth"
	hit := false
	require.NoError(t, db.Callback().Row().Before("gorm:row").Register(callbackName, func(work *gorm.DB) {
		query := work.Statement.SQL.String()
		if hit || !strings.Contains(query, "FROM data_sources WHERE id=? AND tenant_id=? AND knowledge_base_id=? AND (") {
			return
		}
		hit = true
		clean := db.Session(&gorm.Session{NewDB: true, Initialized: true}).Session(&gorm.Session{})
		_ = work.AddError(clean.Exec(`UPDATE data_sources SET config=? WHERE id=?`,
			bytes.Repeat([]byte("g"), wikiNativeChannelRowLimit+1), "row").Error)
	}))
	t.Cleanup(func() { _ = db.Callback().Row().Remove(callbackName) })

	tuple, err := (&wikiNativeChannelTransport{}).tuple(db, "datasource", "row", 1, "kb")
	require.Nil(t, tuple)
	require.ErrorIs(t, err, ErrWikiMCPInputsChanged)
	require.True(t, hit)
	require.False(t, WikiLinkReadDenied(err))
}

// Size refusal occurs before hydration for a genuine SQLite row over the row
// limit, while SQL NULL/empty rows remain ordinary present tuples.
func TestWikiNativeChannelHeaderSQLiteOversizeRefusal(t *testing.T) {
	db := wikiHeaderTestDB(t)
	require.NoError(t, db.Exec(`UPDATE data_sources SET config=? WHERE id=?`, bytes.Repeat([]byte("x"), wikiNativeChannelRowLimit+1), "row").Error)
	var queries []string
	callbackName := "test:wiki-header-oversize"
	require.NoError(t, db.Callback().Row().Before("gorm:row").Register(callbackName, func(work *gorm.DB) {
		queries = append(queries, work.Statement.SQL.String())
	}))
	t.Cleanup(func() { _ = db.Callback().Row().Remove(callbackName) })

	tuple, err := (&wikiNativeChannelTransport{}).tuple(db, "datasource", "row", 1, "kb")
	require.Nil(t, tuple)
	var budgetErr *types.WikiMetadataReadBudgetError
	require.ErrorAs(t, err, &budgetErr)
	require.True(t, types.WikiMetadataReadBudgetOnly(err))
	var sawHeader bool
	for _, query := range queries {
		if strings.Contains(query, "SELECT count(*) AS count") {
			sawHeader = true
			require.Contains(t, query, `octet_length("config")`)
			require.NotContains(t, query, `length(CAST("config"`)
		}
		require.NotContains(t, query, "typeof(")
	}
	require.True(t, sawHeader)
}

// Isolated child process for the engine-property test: create a sizable
// synthetic TEXT/BLOB row before applying the process-local SQLite
// hard_heap_limit, then show the new octet_length header refusal needs no
// payload allocation while the old CAST header query yields SQLITE_NOMEM.
const (
	wikiHeaderHeapChildEnv = "WEKNORA_D0_CHANNEL_HEADER_HEAP_CHILD"
	wikiHeaderHeapCaseEnv  = "WEKNORA_D0_CHANNEL_HEADER_HEAP_CASE"
	wikiHeaderHeapMarker   = "D0_CHANNEL_HEADER_HEAP_CHILD_OK"
	wikiHeaderHeapPayload  = 4 << 20
	wikiHeaderHeapLimit    = 2 << 20
	wikiHeaderHeapMaxFile  = 12 << 20
)

func TestWikiNativeChannelHeaderHardHeapChild(t *testing.T) {
	if os.Getenv(wikiHeaderHeapChildEnv) != "1" {
		t.Skip("isolated child only; parent test spawns this test binary")
	}
	caseName := os.Getenv(wikiHeaderHeapCaseEnv)
	require.Contains(t, []string{"text", "blob"}, caseName)

	path := filepath.Join(t.TempDir(), "heap.sqlite")
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{
		DisableAutomaticPing: true, Logger: logger.Default.LogMode(logger.Silent),
	})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	defer pool.Close()
	require.NoError(t, db.Exec(wikiHeaderTestDDL).Error)

	// Sizable synthetic payload is inserted BEFORE the process-local hard limit.
	payload := bytes.Repeat([]byte("x"), wikiHeaderHeapPayload)
	var stored any = payload
	if caseName == "text" {
		text := strings.Repeat("世", wikiHeaderHeapPayload/len("世"))
		stored = text
	}
	require.NoError(t, db.Exec(
		`INSERT INTO data_sources(id,tenant_id,knowledge_base_id,type,status,legacy_access_state,config,owner_user_id,deleted_at)
		 VALUES(?,?,?,?,?,?,?,?,?)`,
		"row", int64(1), "kb", "browser", "active", "managed", stored, "owner", nil,
	).Error)
	require.NoError(t, db.Exec("PRAGMA shrink_memory").Error)
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.LessOrEqual(t, info.Size(), int64(wikiHeaderHeapMaxFile), "bounded child fixture file size")

	// Apply the process-local SQLite hard limit only in this child process.
	require.NoError(t, db.Exec("PRAGMA hard_heap_limit="+strconv.FormatInt(wikiHeaderHeapLimit, 10)).Error)
	require.Equal(t, int64(wikiHeaderHeapLimit), wikiHeaderTestScalarInt(t, db, "PRAGMA hard_heap_limit"))
	require.Equal(t, "UTF-8", wikiHeaderTestScalarString(t, db, "PRAGMA encoding"))

	var queries []string
	callbackName := "test:wiki-header-heap-child"
	require.NoError(t, db.Callback().Row().Before("gorm:row").Register(callbackName, func(work *gorm.DB) {
		queries = append(queries, work.Statement.SQL.String())
	}))
	defer func() { _ = db.Callback().Row().Remove(callbackName) }()

	tuple, err := (&wikiNativeChannelTransport{}).tuple(db, "datasource", "row", 1, "kb")
	require.Nil(t, tuple)
	var budgetErr *types.WikiMetadataReadBudgetError
	require.ErrorAs(t, err, &budgetErr, "new octet_length refusal must be the ordinary row-size refusal, not NoMem")
	require.False(t, WikiLinkReadDenied(err))
	var headerSeen bool
	for _, query := range queries {
		require.NotContains(t, query, "typeof(", "hydration must not run after header refusal")
		if strings.Contains(query, "SELECT count(*) AS count") {
			headerSeen = true
			require.Contains(t, query, `octet_length("config")`)
		}
	}
	require.True(t, headerSeen)

	// Old CAST header expression materializes the oversized payload inside
	// SQLite and must hit the process-local hard_heap_limit as SQLITE_NOMEM.
	_, columns, _, err := wikiNativeChannelColumns("datasource")
	require.NoError(t, err)
	var sizes []string
	for _, column := range columns {
		quoted := `"` + column + `"`
		sizes = append(sizes, "COALESCE(length(CAST("+quoted+" AS BLOB)),0)")
	}
	oldSQL := "SELECT count(*) AS count,COALESCE(sum(raw),0) AS raw FROM (SELECT " +
		strings.Join(sizes, "+") + " AS raw FROM data_sources WHERE id=? AND tenant_id=? AND knowledge_base_id=? LIMIT 2) channel_header"
	var oldHeader struct{ Count, Raw int64 }
	oldErr := db.Raw(oldSQL, "row", int64(1), "kb").Scan(&oldHeader).Error
	require.Error(t, oldErr, "old CAST header must fail under hard_heap_limit")
	var sqliteErr sqlite3.Error
	require.True(t, errors.As(oldErr, &sqliteErr), "expected sqlite3.Error, got %T: %v", oldErr, oldErr)
	require.Equal(t, sqlite3.ErrNomem, sqliteErr.Code, "old CAST header must yield SQLITE_NOMEM under hard_heap_limit")
	fmt.Println(wikiHeaderHeapMarker + ":" + caseName)
}

func TestWikiNativeChannelHeaderHardHeapLimitIsolation(t *testing.T) {
	for _, caseName := range []string{"text", "blob"} {
		t.Run(caseName, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0],
				"-test.run=^TestWikiNativeChannelHeaderHardHeapChild$", "-test.v", "-test.count=1")
			cmd.Env = append(os.Environ(), wikiHeaderHeapChildEnv+"=1", wikiHeaderHeapCaseEnv+"="+caseName)
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "child output:\n%s", string(out))
			require.Contains(t, string(out), wikiHeaderHeapMarker+":"+caseName)
			require.Contains(t, string(out), "--- PASS: TestWikiNativeChannelHeaderHardHeapChild")
		})
	}
}
