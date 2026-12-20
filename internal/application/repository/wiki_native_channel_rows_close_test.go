package repository

import (
	"context"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Actual *sql.Rows over a sqlmock DRIVER: transport/error tests only, not real
// PostgreSQL SQL execution, source authority or publication fixture evidence.
func TestWikiNativeChannelTupleRowsCloseErrorsPreserveWholeRead(t *testing.T) {
	for _, mode := range []string{"current", "empty", "size", "size_after_scan", "type", "multiplicity", "scan", "row_error", "later_row_error", "cancel", "normal_close"} {
		t.Run(mode, func(t *testing.T) {
			pool, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer pool.Close()
			db, err := gorm.Open(postgres.New(postgres.Config{Conn: pool}), &gorm.Config{
				DisableAutomaticPing: true, Logger: logger.Default.LogMode(logger.Silent),
			})
			require.NoError(t, err)
			closeFailure := errors.New("actual sql.Rows driver close failure")
			rowFailure := errors.New("actual sql.Rows driver iteration failure")
			_, columns, _, err := wikiNativeChannelColumns("knowledge")
			require.NoError(t, err)
			var names []string
			var values []driver.Value
			for _, column := range columns {
				names = append(names, column+"_type", column+"_bytes")
				values = append(values, "text", []byte("v"))
			}
			raw := int64(len(columns))
			switch mode {
			case "size":
				raw--
			case "size_after_scan":
				raw++
			case "type":
				values[0] = strings.Repeat("x", 65)
			case "scan":
				names, values = names[:len(names)-1], values[:len(values)-1]
			}
			rows := sqlmock.NewRows(names)
			if mode != "empty" {
				rows.AddRow(values...)
			}
			if mode == "multiplicity" || mode == "later_row_error" {
				rows.AddRow(values...)
			}
			if mode == "row_error" {
				rows.RowError(0, rowFailure)
			}
			if mode == "later_row_error" {
				rows.RowError(1, rowFailure)
			}
			if mode == "cancel" {
				rows.RowError(0, context.Canceled)
			}
			if mode != "current" {
				rows.CloseError(closeFailure)
			}
			mock.ExpectQuery(`^SELECT count\(\*\) AS count,`).
				WithArgs("row", int64(1), "kb").
				WillReturnRows(sqlmock.NewRows([]string{"count", "raw"}).AddRow(1, raw)).RowsWillBeClosed()
			mock.ExpectQuery(`^SELECT CASE WHEN "id" IS NULL`).
				WithArgs("row", int64(1), "kb", raw).
				WillReturnRows(rows).RowsWillBeClosed()
			transport := &wikiNativeChannelTransport{}
			tuple, err := transport.tuple(db, "knowledge", "row", 1, "kb")
			if mode == "current" {
				require.NoError(t, err)
				require.NotNil(t, tuple)
				require.True(t, tuple.present)
			} else {
				require.Nil(t, tuple, "operational cleanup failure must discard even a complete tuple")
				switch mode {
				case "row_error", "later_row_error", "cancel":
					// Pinned database/sql Next auto-closes on row error and
					// prioritizes it over the driver close error. The latter
					// is hidden from BOTH Rows.Close and Rows.Err; do not
					// manufacture an errors.Is claim for an unavailable cause.
					if mode == "cancel" {
						require.ErrorIs(t, err, context.Canceled)
					} else {
						require.ErrorIs(t, err, rowFailure)
					}
					require.NotErrorIs(t, err, closeFailure)
				default:
					require.ErrorIs(t, err, closeFailure)
				}
				switch mode {
				case "size", "size_after_scan", "type", "multiplicity":
					require.ErrorIs(t, err, ErrWikiMCPInputsChanged, "original refusal and operational close cause must both survive")
				case "scan":
					require.Contains(t, err.Error(), "destination arguments", "original sql.Rows Scan error must survive joining")
				}
				require.False(t, WikiLinkReadDenied(err), "observable operational causes must never be omitted as a row denial")
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}
