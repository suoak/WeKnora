package postgres_test

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	pgdriver "github.com/Tencent/WeKnora/internal/application/repository/retriever/postgres"
	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/application/service/retriever"
	"github.com/Tencent/WeKnora/internal/models/embedding"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type webVectorModels struct{ interfaces.ModelService }

func (webVectorModels) GetModelByID(context.Context, string) (*types.Model, error) {
	m := &types.Model{
		ID: "synthetic", TenantID: 1, IsBuiltin: true,
		Type: types.ModelTypeEmbedding, Status: types.ModelStatusActive,
	}
	m.Parameters.EmbeddingParameters.Dimension = 3
	return m, nil
}

func (webVectorModels) GetEmbeddingModelForTenant(context.Context, string, uint64) (embedding.Embedder, error) {
	return webVectorQuery{}, nil
}

type webVectorQuery struct{ embedding.Embedder }

func (webVectorQuery) Embed(_ context.Context, query string) ([]float32, error) {
	if query == "semantic-positive" {
		return []float32{1, 0, 0}, nil
	}
	return []float32{0, 0, 1}, nil
}

func exerciseLargeWebVectorRank(ctx context.Context, t *testing.T, db *gorm.DB,
	resolver *access.WebWorkspaceAccessResolver, shares interfaces.KBShareService,
) {
	t.Helper()
	require.NoError(t, db.Exec(`UPDATE knowledge_bases SET indexing_strategy=? WHERE id='member'`,
		`{"keyword_enabled":true,"vector_enabled":true}`).Error)
	require.NoError(t, db.Exec(`UPDATE tenants SET retrieval_config=? WHERE id=1`, `{"vector_threshold":0.6}`).Error)
	require.NoError(t, db.Exec(`INSERT INTO knowledges(id,tenant_id,knowledge_base_id,type,title,source,file_name,
parse_status,enable_status,channel)
SELECT 'vector-irrelevant-'||n,2,'member','url','Unrelated','synthetic','other.txt','completed','enabled','web'
FROM generate_series(1,2050) n`).Error)
	require.NoError(t, db.Exec(`INSERT INTO chunks(id,tenant_id,knowledge_base_id,knowledge_id,content,
chunk_type,is_enabled,chunk_index,start_at,end_at)
SELECT id||'-chunk',2,'member',id,'orthogonal persisted content','text',true,0,0,length('orthogonal persisted content')
FROM knowledges WHERE id LIKE 'vector-irrelevant-%'`).Error)
	require.NoError(t, db.Exec(`INSERT INTO embeddings(source_id,source_type,chunk_id,knowledge_id,
knowledge_base_id,content,dimension,embedding,is_enabled)
SELECT id,?,id,knowledge_id,'member',content,3,'[0,1,0]',true FROM chunks
WHERE knowledge_id LIKE 'vector-irrelevant-%'`, types.ChunkSourceType).Error)
	registry := retriever.NewRetrieveEngineRegistry(nil, nil)
	require.NoError(t, registry.Register(retriever.NewKVHybridRetrieveEngine(
		pgdriver.NewPostgresRetrieveEngineRepository(db), types.PostgresRetrieverEngineType)))
	rows := repository.NewKnowledgeRepository(db)
	search := service.NewWebDocumentSearchService(db, resolver, webRankUsers{db: db},
		webRankKBs{repo: repository.NewKnowledgeBaseRepository(db)}, webRankKnowledge{rows: rows}, rows,
		repository.NewChunkRepository(db), shares, repository.NewTenantRepository(db), webVectorModels{}, registry, nil)
	for _, query := range []string{"irrelevant-vector-query", "semantic-positive", "rarecobaltneedle"} {
		t.Run("vector_large_"+query, func(t *testing.T) {
			var queries atomic.Int64
			var vectorRanks atomic.Int64
			callback := "web_vector_budget_" + query
			count := func(tx *gorm.DB) {
				queries.Add(1)
				if sql := tx.Statement.SQL.String(); strings.Contains(sql, "MAX(rank_score)") &&
					strings.Contains(sql, "halfvec") {
					vectorRanks.Add(1)
				}
			}
			require.NoError(t, db.Callback().Query().After("gorm:query").Register(callback, count))
			require.NoError(t, db.Callback().Row().After("gorm:row").Register(callback, count))
			t.Cleanup(func() {
				_ = db.Callback().Query().Remove(callback)
				_ = db.Callback().Row().Remove(callback)
			})
			started := time.Now()
			result, err := search.Search(service.WithWebDocumentSearchDiagnostics(ctx, func(stage, class string) {
				t.Logf("synthetic vector failure stage=%s class=%s", stage, class)
			}), service.WebDocumentSearchRequest{Query: query, Scope: "current_kb", KBID: "member", Limit: 50})
			require.NoError(t, err)
			t.Logf("real PG vector-enabled >2050 duration=%s queries=%d vector_ranks=%d meta=%+v",
				time.Since(started), queries.Load(), vectorRanks.Load(), result.Meta)
			if query == "rarecobaltneedle" {
				require.LessOrEqual(t, vectorRanks.Load(), int64(4),
					"stale leading names retain the bounded page budget")
			} else {
				require.Equal(t, int64(1), vectorRanks.Load(),
					"irrelevant vectors cannot trigger iterative rank fanout")
			}
			require.NotContains(
				t,
				result.Meta.Reasons,
				"candidate_cap",
				"orthogonal vectors cannot fill the result budget",
			)
			if query == "irrelevant-vector-query" {
				require.Empty(t, result.Documents)
			} else {
				require.NotEmpty(t, result.Documents)
				for _, hit := range result.Documents {
					require.NotContains(t, hit.DocumentID, "vector-irrelevant-")
				}
				if query == "rarecobaltneedle" {
					require.Len(t, result.Documents, 2, "keyword hits survive an irrelevant semantic query")
				}
			}
		})
	}
}
