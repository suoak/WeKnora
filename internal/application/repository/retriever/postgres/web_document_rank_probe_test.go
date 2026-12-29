package postgres

import (
	"context"
	"database/sql/driver"
	"errors"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Tencent/WeKnora/internal/testutil/feishulegacy"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestWebTextRankProbeSameSQLCommitRollbackAndCancellation(t *testing.T) {
	for _, outcome := range []string{"true", "false", "setting_error", "query_error", "query_cancel", "cancelled"} {
		t.Run(outcome, func(t *testing.T) {
			conn, mock, err := sqlmock.New()
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			db, err := gorm.Open(postgres.New(postgres.Config{Conn: conn}),
				&gorm.Config{DisableAutomaticPing: true})
			require.NoError(t, err)
			ctx := context.Background()
			probe := db.Table("embeddings").Select("1").
				Where("knowledge_base_id=? AND proof_allowed=?", "kb", true).Limit(1)
			// The mock expects the precise SQL/parameters emitted by the old
			// direct path, not a permissive regexp or a rewritten predicate.
			direct := db.Session(&gorm.Session{DryRun: true}).Raw("SELECT EXISTS (?)", probe).Statement
			args := make([]driver.Value, len(direct.Vars))
			for n, value := range direct.Vars {
				args[n] = value
			}
			sentinel := errors.New("synthetic probe failure")
			if outcome == "cancelled" {
				cancelled, cancel := context.WithCancel(ctx)
				cancel()
				ctx = cancelled
			} else {
				mock.ExpectBegin()
				setting := mock.ExpectExec(regexp.QuoteMeta("SET LOCAL jit = off"))
				if outcome == "setting_error" {
					setting.WillReturnError(sentinel)
					mock.ExpectRollback()
				} else {
					setting.WillReturnResult(sqlmock.NewResult(0, 0))
					query := mock.ExpectQuery(regexp.QuoteMeta(direct.SQL.String())).WithArgs(args...)
					switch outcome {
					case "query_error":
						query.WillReturnError(sentinel)
						mock.ExpectRollback()
					case "query_cancel":
						query.WillReturnError(context.Canceled)
						mock.ExpectRollback()
					default:
						query.WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(outcome == "true"))
						mock.ExpectCommit()
					}
				}
			}
			exists, err := webRankProbeExists(db.WithContext(ctx), probe)
			switch outcome {
			case "true", "false":
				require.NoError(t, err)
				require.Equal(t, outcome == "true", exists)
			case "query_cancel", "cancelled":
				require.ErrorIs(t, err, context.Canceled)
			default:
				require.ErrorIs(t, err, sentinel)
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

// This owned disposable connection verifies transaction mode and pooled
// configuration after success, SQL rollback and a cancelled request. It is
// correctness evidence only; it does not demonstrate JIT cost on the full rank.
func TestWebTextRankProbeReadOnlyAndPooledSettingsPostgres(t *testing.T) {
	db, err := gorm.Open(postgres.Open(feishulegacy.PrivateDSN(t)), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = pool.Close() })
	setting := func() string {
		var mode string
		require.NoError(t, db.Raw("SHOW jit").Row().Scan(&mode))
		return mode
	}
	original := setting()
	require.Contains(t, []string{"on", "off"}, original)
	t.Cleanup(func() { require.NoError(t, db.Exec("SET jit = "+original).Error) })
	require.NoError(t, db.Exec("CREATE TABLE rank_probe_rows(id int PRIMARY KEY,allowed boolean)").Error)
	require.NoError(t, db.Exec("INSERT INTO rank_probe_rows VALUES(1,true),(2,false)").Error)
	for _, mode := range []string{"on", "off"} {
		t.Run(mode, func(t *testing.T) {
			require.NoError(t, db.Exec("SET jit = "+mode).Error)
			proof := db.Table("rank_probe_rows").Select("1").Where("allowed=true").Limit(1)
			var control bool
			require.NoError(t, db.Raw("SELECT EXISTS (?)", proof).Scan(&control).Error)
			actual, err := webRankProbeExists(db, proof)
			require.NoError(t, err)
			require.Equal(t, control, actual)
			require.True(t, actual)
			require.Equal(t, mode, setting())
			modeProof := db.Table("rank_probe_rows").Select("1").Where("allowed=true").
				Where("current_setting('jit')='off' AND current_setting('transaction_read_only')='on'").Limit(1)
			actual, err = webRankProbeExists(db, modeProof)
			require.NoError(t, err)
			require.True(t, actual, "the actual probe executes with JIT off and a read-only transaction")
			require.Equal(t, mode, setting())
			invalid := db.Table("rank_probe_rows").Select("1").Where("id=CAST(? AS integer)", "invalid-synthetic-int")
			_, err = webRankProbeExists(db, invalid)
			require.Error(t, err)
			require.Equal(t, mode, setting(), "rollback restores the same pooled connection")
			cancelled, cancel := context.WithCancel(context.Background())
			cancel()
			_, err = webRankProbeExists(db.WithContext(cancelled), proof)
			require.ErrorIs(t, err, context.Canceled)
			require.Equal(t, mode, setting())
		})
	}
}
