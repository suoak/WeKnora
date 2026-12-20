package repository

import (
	"context"
	"database/sql/driver"
	"errors"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Actual *sql.Rows over a sqlmock DRIVER with the SQLite dialector: transport
// query-shape/error expectations only. This is NOT genuine SQLite engine
// evidence, source authority or publication fixture evidence. It explicitly
// justifies the added readonly metadata queries and the direct octet_length
// header/fetch predicate; it does not relax any PostgreSQL expectations.
func TestWikiNativeChannelHeaderSQLiteQueryExpectations(t *testing.T) {
	const encodingQuery = "PRAGMA encoding"
	const functionQuery = "SELECT name,builtin,type,enc,narg,flags FROM pragma_function_list WHERE name='octet_length'"

	// Construct the expected SQLite transport SQL independently while checking
	// the direct column length expression and unchanged hash selection.
	table, columns, key, err := wikiNativeChannelColumns("datasource")
	require.NoError(t, err)
	require.Equal(t, "data_sources", table)
	require.Equal(t, "id", key)
	var sizes, selects []string
	for _, column := range columns {
		quoted := `"` + column + `"`
		sizes = append(sizes, "COALESCE(octet_length("+quoted+"),0)")
		selects = append(selects, "typeof("+quoted+")", "CAST("+quoted+" AS BLOB)")
	}
	size := joinPlus(sizes)
	where := "id=? AND tenant_id=? AND knowledge_base_id=?"
	headerSQL := "SELECT count(*) AS count,COALESCE(sum(raw),0) AS raw FROM (SELECT " + size + " AS raw FROM data_sources WHERE " + where + " LIMIT 2) channel_header"
	fetchSQL := "SELECT " + joinComma(selects) + " FROM data_sources WHERE " + where + " AND (" + size + ")=? LIMIT 2"
	require.Contains(t, headerSQL, `octet_length("config")`)
	require.NotContains(t, headerSQL, "length(CAST")
	require.Contains(t, fetchSQL, "typeof(")
	require.Contains(t, fetchSQL, `CAST("config" AS BLOB)`)
	require.Contains(t, fetchSQL, "AND ("+size+")=?")

	names := make([]string, 0, len(columns)*2)
	values := make([]driver.Value, 0, len(columns)*2)
	for _, column := range columns {
		names = append(names, column+"_type", column+"_bytes")
		values = append(values, "text", []byte("v"))
	}
	raw := int64(len(columns))

	// openSQLiteMock consumes the sqlite dialector's Initialize version query.
	openSQLiteMock := func(t *testing.T) (*gorm.DB, sqlmock.Sqlmock, func()) {
		t.Helper()
		pool, mock, err := sqlmock.New()
		require.NoError(t, err)
		mock.ExpectQuery(`^select sqlite_version\(\)$`).
			WillReturnRows(sqlmock.NewRows([]string{"sqlite_version()"}).AddRow("3.46.1"))
		db, err := gorm.Open(sqlite.New(sqlite.Config{Conn: pool}), &gorm.Config{
			DisableAutomaticPing: true, Logger: logger.Default.LogMode(logger.Silent),
		})
		require.NoError(t, err)
		return db, mock, func() { _ = pool.Close() }
	}
	expectEncoding := func(mock sqlmock.Sqlmock, value string) {
		mock.ExpectQuery("^" + regexp.QuoteMeta(encodingQuery) + "$").
			WillReturnRows(sqlmock.NewRows([]string{"encoding"}).AddRow(value)).RowsWillBeClosed()
	}
	expectFunctions := func(mock sqlmock.Sqlmock, rows *sqlmock.Rows) {
		mock.ExpectQuery("^" + regexp.QuoteMeta(functionQuery) + "$").
			WillReturnRows(rows).RowsWillBeClosed()
	}
	validFunctions := func() *sqlmock.Rows {
		return sqlmock.NewRows([]string{"name", "builtin", "type", "enc", "narg", "flags"}).
			AddRow("octet_length", int64(1), "s", "utf8", int64(1), int64(0x200800))
	}
	expectHeaderAndFetch := func(mock sqlmock.Sqlmock) {
		mock.ExpectQuery("^"+regexp.QuoteMeta(headerSQL)+"$").
			WithArgs("row", int64(1), "kb").
			WillReturnRows(sqlmock.NewRows([]string{"count", "raw"}).AddRow(int64(1), raw))
		mock.ExpectQuery("^"+regexp.QuoteMeta(fetchSQL)+"$").
			WithArgs("row", int64(1), "kb", raw).
			WillReturnRows(sqlmock.NewRows(names).AddRow(values...)).RowsWillBeClosed()
	}

	t.Run("success_direct_octet_length_and_same_fetch_binding", func(t *testing.T) {
		db, mock, closePool := openSQLiteMock(t)
		defer closePool()
		expectEncoding(mock, "UTF-8")
		expectFunctions(mock, validFunctions())
		expectHeaderAndFetch(mock)

		tuple, err := (&wikiNativeChannelTransport{}).tuple(db, "datasource", "row", 1, "kb")
		require.NoError(t, err)
		require.NotNil(t, tuple)
		require.True(t, tuple.present)
		require.Equal(t, []byte("v"), tuple.values["config"])
		require.NoError(t, mock.ExpectationsWereMet())
	})

	queryFailure := errors.New("metadata query error")
	closeFailure := errors.New("metadata rows close failure")
	for _, tc := range []struct {
		name   string
		mutate func(*testing.T, *gorm.DB, sqlmock.Sqlmock)
		check  func(*testing.T, error)
	}{
		{
			name: "unsupported_encoding_refused_before_header",
			mutate: func(t *testing.T, db *gorm.DB, mock sqlmock.Sqlmock) {
				expectEncoding(mock, "UTF-16le")
			},
			check: func(t *testing.T, err error) {
				require.ErrorIs(t, err, errWikiNativeChannelSQLiteProfile)
				require.False(t, WikiLinkReadDenied(err))
			},
		},
		{
			name: "unsupported_utf8_name_variant_refused",
			mutate: func(t *testing.T, db *gorm.DB, mock sqlmock.Sqlmock) {
				expectEncoding(mock, "UTF8")
			},
			check: func(t *testing.T, err error) {
				require.ErrorIs(t, err, errWikiNativeChannelSQLiteProfile)
			},
		},
		{
			name: "missing_octet_length_builtin_refused",
			mutate: func(t *testing.T, db *gorm.DB, mock sqlmock.Sqlmock) {
				expectEncoding(mock, "UTF-8")
				expectFunctions(mock, sqlmock.NewRows([]string{"name", "builtin", "type", "enc", "narg", "flags"}))
			},
			check: func(t *testing.T, err error) {
				require.ErrorIs(t, err, errWikiNativeChannelSQLiteProfile)
				require.False(t, WikiLinkReadDenied(err))
			},
		},
		{
			name: "shadowing_application_function_refused",
			mutate: func(t *testing.T, db *gorm.DB, mock sqlmock.Sqlmock) {
				expectEncoding(mock, "UTF-8")
				rows := sqlmock.NewRows([]string{"name", "builtin", "type", "enc", "narg", "flags"}).
					AddRow("octet_length", int64(1), "s", "utf8", int64(1), int64(0x200800)).
					AddRow("octet_length", int64(0), "s", "utf8", int64(1), int64(0x200800))
				expectFunctions(mock, rows)
			},
			check: func(t *testing.T, err error) {
				require.ErrorIs(t, err, errWikiNativeChannelSQLiteProfile)
			},
		},
		{
			name: "wrong_builtin_profile_refused",
			mutate: func(t *testing.T, db *gorm.DB, mock sqlmock.Sqlmock) {
				expectEncoding(mock, "UTF-8")
				rows := sqlmock.NewRows([]string{"name", "builtin", "type", "enc", "narg", "flags"}).
					AddRow("octet_length", int64(1), "s", "utf8", int64(1), int64(0x200801))
				expectFunctions(mock, rows)
			},
			check: func(t *testing.T, err error) {
				require.ErrorIs(t, err, errWikiNativeChannelSQLiteProfile)
			},
		},
		{
			name: "metadata_query_error_propagates",
			mutate: func(t *testing.T, db *gorm.DB, mock sqlmock.Sqlmock) {
				mock.ExpectQuery("^" + regexp.QuoteMeta(encodingQuery) + "$").WillReturnError(queryFailure)
			},
			check: func(t *testing.T, err error) {
				require.ErrorIs(t, err, queryFailure)
				require.False(t, WikiLinkReadDenied(err))
			},
		},
		{
			name: "metadata_cancel_propagates",
			mutate: func(t *testing.T, db *gorm.DB, mock sqlmock.Sqlmock) {
				mock.ExpectQuery("^" + regexp.QuoteMeta(encodingQuery) + "$").WillReturnError(context.Canceled)
			},
			check: func(t *testing.T, err error) {
				require.ErrorIs(t, err, context.Canceled)
			},
		},
		{
			name: "metadata_close_error_propagates",
			mutate: func(t *testing.T, db *gorm.DB, mock sqlmock.Sqlmock) {
				rows := sqlmock.NewRows([]string{"encoding"}).AddRow("UTF-8").CloseError(closeFailure)
				mock.ExpectQuery("^" + regexp.QuoteMeta(encodingQuery) + "$").
					WillReturnRows(rows).RowsWillBeClosed()
			},
			check: func(t *testing.T, err error) {
				require.ErrorIs(t, err, closeFailure)
				require.False(t, WikiLinkReadDenied(err))
			},
		},
		{
			name: "function_list_close_error_propagates",
			mutate: func(t *testing.T, db *gorm.DB, mock sqlmock.Sqlmock) {
				expectEncoding(mock, "UTF-8")
				rows := validFunctions().CloseError(closeFailure)
				expectFunctions(mock, rows)
			},
			check: func(t *testing.T, err error) {
				require.ErrorIs(t, err, closeFailure)
				require.False(t, WikiLinkReadDenied(err))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, closePool := openSQLiteMock(t)
			defer closePool()
			tc.mutate(t, db, mock)
			tuple, err := (&wikiNativeChannelTransport{}).tuple(db, "datasource", "row", 1, "kb")
			require.Nil(t, tuple)
			require.Error(t, err)
			tc.check(t, err)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func joinPlus(values []string) string {
	out := ""
	for i, value := range values {
		if i > 0 {
			out += "+"
		}
		out += value
	}
	return out
}

func joinComma(values []string) string {
	out := ""
	for i, value := range values {
		if i > 0 {
			out += ","
		}
		out += value
	}
	return out
}
