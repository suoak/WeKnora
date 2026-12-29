package postgres

import (
	"context"
	"database/sql/driver"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/testutil/feishulegacy"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func webTestRankVectorQuery(db *gorm.DB, vector string) *gorm.DB {
	current := db.Table("embeddings").Where("knowledge_base_id=? AND allowed=? AND dimension=?", "kb", true, 3).
		Where("is_enabled=true AND embedding IS NOT NULL").
		Where("embedding::halfvec(3) <=> ?::halfvec(3) <= ?", vector, 0.4).
		Where("knowledge_id NOT IN ?", []string{"excluded"}).
		Select("embeddings.*,1-(embedding::halfvec(3) <=> ?::halfvec(3)) AS rank_score", vector)
	return db.Table("(?) AS embeddings", current).
		Select("CAST(? AS bigint) AS tenant_id,knowledge_base_id AS kb_id,"+
			"knowledge_id AS document_id,MAX(rank_score) AS score", int64(2)).
		Group("knowledge_base_id,knowledge_id").Order("score DESC,knowledge_id ASC").Limit(65)
}

func TestWebTextRankVectorSameSQLParametersAndTransactionalFailures(t *testing.T) {
	for _, outcome := range []string{"commit", "query_error", "query_cancel", "setting_error", "commit_error"} {
		t.Run(outcome, func(t *testing.T) {
			conn, mock, err := sqlmock.New()
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			db, err := gorm.Open(postgres.New(postgres.Config{Conn: conn}),
				&gorm.Config{DisableAutomaticPing: true})
			require.NoError(t, err)
			build := func(current *gorm.DB) *gorm.DB { return webTestRankVectorQuery(current, "[1,0,0]") }
			var control []access.WebDocumentRankCandidate
			statement := build(db.Session(&gorm.Session{DryRun: true})).Find(&control).Statement
			args := make([]driver.Value, len(statement.Vars))
			for n, value := range statement.Vars {
				args[n] = value
			}
			aggregates := 0
			observe := func(tx *gorm.DB) {
				if strings.Contains(tx.Statement.SQL.String(), "MAX(rank_score)") &&
					strings.Contains(tx.Statement.SQL.String(), "halfvec") {
					aggregates++
				}
			}
			require.NoError(t, db.Callback().Query().After("gorm:query").Register("rank_vector_exact_call", observe))
			sentinel := errors.New("synthetic vector read failure")
			mock.ExpectBegin()
			setting := mock.ExpectExec(regexp.QuoteMeta("SET LOCAL jit = off"))
			if outcome == "setting_error" {
				setting.WillReturnError(sentinel)
				mock.ExpectRollback()
			} else {
				setting.WillReturnResult(sqlmock.NewResult(0, 0))
				query := mock.ExpectQuery(regexp.QuoteMeta(statement.SQL.String())).WithArgs(args...)
				switch outcome {
				case "query_error":
					query.WillReturnError(sentinel)
					mock.ExpectRollback()
				case "query_cancel":
					query.WillReturnError(context.Canceled)
					mock.ExpectRollback()
				default:
					query.WillReturnRows(sqlmock.NewRows([]string{"tenant_id", "kb_id", "document_id", "score"}).
						AddRow(2, "kb", "doc-a", 0.9).AddRow(2, "kb", "doc-b", 0.8))
					if outcome == "commit_error" {
						mock.ExpectCommit().WillReturnError(sentinel)
					} else {
						mock.ExpectCommit()
					}
				}
			}
			actual := []access.WebDocumentRankCandidate{{DocumentID: "stale-output-canary"}}
			err = webRankVectorRows(db, build, &actual)
			if outcome == "commit" {
				require.NoError(t, err)
				require.Equal(t, []access.WebDocumentRankCandidate{
					{TenantID: 2, KBID: "kb", DocumentID: "doc-a", Score: 0.9},
					{TenantID: 2, KBID: "kb", DocumentID: "doc-b", Score: 0.8},
				}, actual)
			} else {
				require.Empty(t, actual, "failed read/commit must never publish pending rank hints")
				if outcome == "query_cancel" {
					require.ErrorIs(t, err, context.Canceled)
				} else {
					require.ErrorIs(t, err, sentinel)
				}
			}
			if outcome != "setting_error" {
				require.Equal(t, 1, aggregates, "one physical rank aggregate, without dry-run duplicate fanout")
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestWebTextRankVectorReadOnlyRecallAndPooledSettingsPostgres(t *testing.T) {
	db, err := gorm.Open(postgres.Open(feishulegacy.PrivateDSN(t)), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = pool.Close() })
	setting := func() string {
		var value string
		require.NoError(t, db.Raw("SHOW jit").Row().Scan(&value))
		return value
	}
	original := setting()
	require.Contains(t, []string{"on", "off"}, original)
	t.Cleanup(func() { require.NoError(t, db.Exec("SET jit = "+original).Error) })
	require.NoError(t, db.Exec("CREATE EXTENSION IF NOT EXISTS vector").Error)
	require.NoError(t, db.Exec(`CREATE TABLE embeddings(id int PRIMARY KEY,knowledge_base_id text,
knowledge_id text,allowed boolean,is_enabled boolean,dimension int,embedding vector);
INSERT INTO embeddings VALUES
(1,'kb','doc-a',true,true,3,'[1,0,0]'),
(2,'kb','doc-a',true,true,3,'[0.8,0.2,0]'),
(3,'kb','doc-b',true,true,3,'[0.8,0.6,0]'),
(4,'kb','denied',false,true,3,'[1,0,0]'),
(5,'foreign','foreign',true,true,3,'[1,0,0]'),
(6,'kb','orthogonal',true,true,3,'[0,1,0]'),
(7,'kb','disabled',true,false,3,'[1,0,0]'),
(8,'kb','excluded',true,true,3,'[1,0,0]')`).Error)
	for _, mode := range []string{"on", "off"} {
		t.Run(mode, func(t *testing.T) {
			require.NoError(t, db.Exec("SET jit = "+mode).Error)
			for _, vector := range []string{"[1,0,0]", "[0,0,1]"} {
				var control, actual []access.WebDocumentRankCandidate
				require.NoError(t, webTestRankVectorQuery(db, vector).Find(&control).Error)
				err := webRankVectorRows(db, func(tx *gorm.DB) *gorm.DB {
					var jit, readOnly string
					require.NoError(t, tx.Raw("SHOW jit").Row().Scan(&jit))
					require.NoError(t, tx.Raw("SHOW transaction_read_only").Row().Scan(&readOnly))
					require.Equal(t, "off", jit)
					require.Equal(t, "on", readOnly)
					return webTestRankVectorQuery(tx, vector)
				}, &actual)
				require.NoError(t, err)
				require.Equal(t, control, actual)
				if vector == "[1,0,0]" {
					require.Len(t, actual, 2)
					require.Equal(t, "doc-a", actual[0].DocumentID)
					require.Equal(t, "doc-b", actual[1].DocumentID)
				} else {
					require.Empty(t, actual)
				}
				require.Equal(t, mode, setting())
			}
			actual := []access.WebDocumentRankCandidate{{DocumentID: "stale-output-canary"}}
			err := webRankVectorRows(db, func(tx *gorm.DB) *gorm.DB {
				return tx.Table("missing_synthetic_relation")
			}, &actual)
			require.Error(t, err)
			require.Empty(t, actual)
			require.Equal(t, mode, setting(), "rollback restores caller-owned pooled settings")
			cancelled, cancel := context.WithCancel(context.Background())
			cancel()
			err = webRankVectorRows(db.WithContext(cancelled), func(tx *gorm.DB) *gorm.DB {
				return webTestRankVectorQuery(tx, "[1,0,0]")
			}, &actual)
			require.ErrorIs(t, err, context.Canceled)
			require.Empty(t, actual)
			require.Equal(t, mode, setting())
		})
	}
}
