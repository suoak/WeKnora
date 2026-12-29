package postgres

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/testutil/feishulegacy"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func TestWebTextRankKeywordProofPrecedesDocumentLimit(t *testing.T) {
	conn, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: conn}), &gorm.Config{DisableAutomaticPing: true})
	require.NoError(t, err)
	repo := db.Table("embeddings").
		Where("embeddings.knowledge_base_id=? AND proof_allowed=?", "kb", true).
		Where("embeddings.knowledge_id NOT IN ?", []string{"excluded"})
	query := "needle' OR forbidden"
	sql, vars := webRankKeywordSQL(repo, access.PortalKBDescriptor{ID: "kb", TenantID: 2},
		access.WebDocumentRankParams{Query: query, Limit: 64})
	require.Contains(t, sql, "FROM web_lexical JOIN LATERAL (")
	require.Contains(t, sql, "embeddings.id=web_lexical.id")
	require.Contains(t, sql, "proof_allowed=")
	require.Contains(t, sql, "embeddings.knowledge_id NOT IN")
	require.Contains(t, sql, " OFFSET 0) embeddings ON true GROUP BY")
	require.Equal(t, 1, strings.Count(sql, " LIMIT "), "no lexical or per-chunk limit may precede proof/aggregation")
	require.NotContains(t, sql, query, "the search text remains a bound value")
	require.Equal(t, []any{"kb", true, "excluded", "kb", query, int64(2), 65}, vars)
	marks := regexp.MustCompile("\\$([0-9]+)").FindAllString(sql, -1)
	for index := range vars {
		require.Contains(t, marks, fmt.Sprintf("$%d", index+1))
	}
	require.NoError(t, mock.ExpectationsWereMet())
}

// Actual ParadeDB, with a generic prepared plan and repeated calls on one
// connection. Dense/denied lexical rows must not starve distinct allowed docs.
// The helper only produces hints; the full service's live source/revocation
// regressions remain separate mandatory roots.
func TestWebTextRankKeywordGenericPlanAndDenseDocumentEquivalencePostgres(t *testing.T) {
	db, err := gorm.Open(postgres.Open(feishulegacy.PrivateDSN(t)), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = pool.Close() })
	require.NoError(t, db.Exec("CREATE EXTENSION IF NOT EXISTS pg_search").Error)
	require.NoError(t, db.Exec(`CREATE TABLE embeddings(
id bigint PRIMARY KEY,knowledge_base_id text,knowledge_id text,content text,allowed boolean)`).Error)
	require.NoError(t, db.Exec(`INSERT INTO embeddings VALUES
(1,'kb','doc-a','needle',true),(2,'kb','doc-b','needle',true),
(3,'foreign','foreign-doc','needle',true);
INSERT INTO embeddings SELECT n,'kb','doc-a','needle',true FROM generate_series(10,210)n;
INSERT INTO embeddings SELECT n,'kb','denied-'||n,repeat('needle ',20),false FROM generate_series(1000,1200)n;
CREATE INDEX web_rank_keyword_bm25 ON embeddings USING bm25(id,content,knowledge_base_id,knowledge_id)
WITH(key_field='id')`).Error)
	for _, cache := range []string{"force_custom_plan", "force_generic_plan"} {
		t.Run(cache, func(t *testing.T) {
			for repetition := 0; repetition < 7; repetition++ {
				for _, query := range []string{"needle", "orthogonalcanaryword"} {
					ctx := context.Background()
					proof := db.WithContext(ctx).Table("embeddings").
						Where("embeddings.knowledge_base_id=? AND allowed=?", "kb", true)
					sql, vars := webRankKeywordSQL(proof, access.PortalKBDescriptor{ID: "kb", TenantID: 2},
						access.WebDocumentRankParams{Query: query, Limit: 1})
					var actual []access.WebDocumentRankCandidate
					var expected []access.WebDocumentRankCandidate
					err := portalKeywordQuerySession(db.WithContext(ctx), func(tx *gorm.DB) error {
						if err := tx.Exec("SET LOCAL plan_cache_mode = " + cache).Error; err != nil {
							return err
						}
						if err := tx.Raw("?", clause.Expr{SQL: sql, Vars: vars}).Scan(&actual).Error; err != nil {
							return err
						}
						// Independent reference: every matching current authorized row
						// contributes before MAX and the document limit.
						return tx.Raw(`WITH lexical AS MATERIALIZED (
SELECT id,paradedb.score(id) AS rank_score FROM embeddings WHERE knowledge_base_id=? AND content ||| ?)
SELECT 2::bigint AS tenant_id,e.knowledge_base_id AS kb_id,e.knowledge_id AS document_id,
MAX(lexical.rank_score) AS score FROM lexical JOIN embeddings e ON e.id=lexical.id
WHERE e.knowledge_base_id=? AND e.allowed=true
GROUP BY e.knowledge_base_id,e.knowledge_id ORDER BY score DESC,e.knowledge_id ASC LIMIT 2`,
							"kb", query, "kb").Scan(&expected).Error
					})
					require.NoError(t, err)
					require.Equal(t, expected, actual)
					if query == "needle" {
						require.Len(t, actual, 2, "limit+1 is applied after complete document aggregation")
						for _, candidate := range actual {
							require.Equal(t, "kb", candidate.KBID)
							require.NotContains(t, candidate.DocumentID, "denied")
						}
					} else {
						require.Empty(t, actual)
					}
				}
			}
		})
	}
}
