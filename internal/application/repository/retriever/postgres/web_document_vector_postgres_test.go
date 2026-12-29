package postgres_test

import (
	"context"
	"database/sql"
	"errors"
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

type webVectorModels struct {
	interfaces.ModelService
	calls *webVectorCalls
}

type webVectorCalls struct {
	expected   string
	positive   atomic.Int64
	orthogonal atomic.Int64
	unexpected atomic.Int64
}

func (webVectorModels) GetModelByID(context.Context, string) (*types.Model, error) {
	m := &types.Model{
		ID: "synthetic", TenantID: 1, IsBuiltin: true,
		Type: types.ModelTypeEmbedding, Status: types.ModelStatusActive,
	}
	m.Parameters.EmbeddingParameters.Dimension = 3
	return m, nil
}

func (m webVectorModels) GetEmbeddingModelForTenant(context.Context, string, uint64) (embedding.Embedder, error) {
	return webVectorQuery{calls: m.calls}, nil
}

type webVectorQuery struct {
	embedding.Embedder
	calls *webVectorCalls
}

func (q webVectorQuery) Embed(_ context.Context, query string) ([]float32, error) {
	if q.calls != nil && query != q.calls.expected {
		q.calls.unexpected.Add(1)
	}
	if query == "semantic-positive" {
		if q.calls != nil {
			q.calls.positive.Add(1)
		}
		return []float32{1, 0, 0}, nil
	}
	if q.calls != nil {
		q.calls.orthogonal.Add(1)
	}
	return []float32{0, 0, 1}, nil
}

func exerciseLargeWebVectorRank(ctx context.Context, t *testing.T, db *gorm.DB,
	resolver *access.WebWorkspaceAccessResolver, shares interfaces.KBShareService,
) {
	t.Helper()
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
	for _, profile := range []struct {
		name, strategy  string
		keyword, vector bool
	}{
		{"keyword", `{"keyword_enabled":true,"vector_enabled":false}`, true, false},
		{"vector", `{"keyword_enabled":false,"vector_enabled":true}`, false, true},
		{"hybrid", `{"keyword_enabled":true,"vector_enabled":true}`, true, true},
	} {
		t.Run(profile.name, func(t *testing.T) {
			var oldStrategy, oldRetrieval sql.NullString
			require.NoError(
				t,
				db.Raw("SELECT indexing_strategy FROM knowledge_bases WHERE id='member'").Row().Scan(&oldStrategy),
			)
			require.NoError(t, db.Raw("SELECT retrieval_config FROM tenants WHERE id=1").Row().Scan(&oldRetrieval))
			t.Cleanup(func() {
				require.NoError(
					t,
					db.Exec("UPDATE knowledge_bases SET indexing_strategy=? WHERE id='member'", oldStrategy).Error,
				)
				require.NoError(t, db.Exec("UPDATE tenants SET retrieval_config=? WHERE id=1", oldRetrieval).Error)
			})
			require.NoError(
				t,
				db.Exec("UPDATE knowledge_bases SET indexing_strategy=? WHERE id='member'", profile.strategy).Error,
			)
			require.NoError(
				t,
				db.Exec("UPDATE tenants SET retrieval_config=? WHERE id=1", `{"vector_threshold":0.6}`).Error,
			)
			for _, queryCase := range []struct{ name, query string }{
				{"negative_hyphen", "irrelevant-vector-query"},
				{"positive_semantic", "semantic-positive"},
				{"positive_keyword", "rarecobaltneedle"},
				{"negative_token", "orthogonalcanaryword"},
			} {
				t.Run(queryCase.name, func(t *testing.T) {
					query := queryCase.query
					if profile.name == "keyword" {
						var literal, scoped int64
						require.NoError(t, db.Raw(
							"SELECT count(*) FROM embeddings WHERE content ||| ?", query,
						).Scan(&literal).Error)
						require.NoError(t, db.Raw(
							"SELECT count(*) FROM embeddings WHERE knowledge_base_id=? AND content ||| ?",
							"member", query,
						).Scan(&scoped).Error)
						t.Logf("synthetic lexical case=%s literal_count=%d scoped_count=%d",
							queryCase.name, literal, scoped)
					}
					calls := &webVectorCalls{expected: query}
					search := service.NewWebDocumentSearchService(
						db,
						resolver,
						webRankUsers{db: db},
						webRankKBs{repo: repository.NewKnowledgeBaseRepository(db)},
						webRankKnowledge{rows: rows},
						rows,
						repository.NewChunkRepository(
							db,
						),
						shares,
						repository.NewTenantRepository(db),
						webVectorModels{calls: calls},
						registry,
						nil,
					)
					var queries atomic.Int64
					var vectorRanks atomic.Int64
					callback := "web_vector_budget"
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
					var failures []string
					request := service.WebDocumentSearchRequest{
						Query: query, Scope: "current_kb", KBID: "member", Limit: 50,
					}
					started := time.Now()
					result, err := search.Search(
						service.WithWebDocumentSearchDiagnostics(
							withWebStageEvidence(ctx, t, db),
							func(stage, class string) {
								failures = append(failures, stage+"/"+class)
								t.Logf("synthetic vector failure stage=%s class=%s", stage, class)
							},
						),
						request,
					)
					require.NoError(t, err)
					t.Logf(
						"synthetic profile=%s case=%s duration=%s queries=%d vector_ranks=%d documents=%d partial=%t",
						profile.name,
						queryCase.name,
						time.Since(started),
						queries.Load(),
						vectorRanks.Load(),
						len(result.Documents),
						result.Meta.Partial,
					)
					t.Logf("synthetic embedding positive=%d orthogonal=%d unexpected=%d",
						calls.positive.Load(), calls.orthogonal.Load(), calls.unexpected.Load())
					require.Zero(t, calls.unexpected.Load(), "the unchanged query must reach the synthetic embedder")
					t.Logf("synthetic scope kb=%s searched=%d failed=%d partial=%t reasons=%v warnings=%v",
						request.KBID, result.Meta.Searched, result.Meta.Failed, result.Meta.Partial,
						result.Meta.Reasons, result.Meta.Warnings)
					require.Equal(t, 1, result.Meta.Searched, "an empty answer still needs completed target coverage")
					require.Zero(t, result.Meta.Failed)
					require.NotContains(t, result.Meta.Reasons, "timeout")
					require.NotContains(t, result.Meta.Warnings, "timeout")
					require.Empty(t, result.Meta.Warnings)
					for _, hit := range result.Documents {
						require.Equal(t, request.KBID, hit.KBID, "only the requested authorized KB may return hits")
					}
					// This fixture intentionally also publishes the same KB with
					// held/stale public candidates. Keep that independent exclusion
					// explicit instead of treating its global partial flag as a
					// timeout, or silently clearing it in the service.
					expectedReasons := []string{"public_target_unavailable"}
					var expectedFailures []string
					if query == "rarecobaltneedle" {
						expectedReasons = append(expectedReasons, "candidate_revalidation_failed")
						expectedFailures = []string{"rank_filter_empty/policy_denied"}
					}
					require.ElementsMatch(t, expectedReasons, result.Meta.Reasons,
						"only the exact fixture exclusions for requested KB member are expected")
					require.ElementsMatch(t, expectedFailures, failures, "unknown or live-proof failures must fail")
					require.True(t, result.Meta.Partial, "the independently asserted public exclusion stays visible")
					if !profile.vector {
						require.Zero(t, vectorRanks.Load())
					} else if query == "rarecobaltneedle" {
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
					if profile.vector {
						if query == "semantic-positive" {
							require.Positive(t, calls.positive.Load())
							require.Zero(t, calls.orthogonal.Load())
						} else {
							require.Positive(t, calls.orthogonal.Load())
							require.Zero(t, calls.positive.Load())
						}
					} else {
						require.Zero(t, calls.positive.Load())
						require.Zero(t, calls.orthogonal.Load())
					}
					if profile.name == "hybrid" {
						// Preserve every original hybrid correctness assertion.
						if query == "irrelevant-vector-query" || query == "orthogonalcanaryword" {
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
					} else if profile.name == "vector" {
						if query == "semantic-positive" {
							require.NotEmpty(t, result.Documents)
						} else {
							require.Empty(t, result.Documents)
						}
					} else if query == "rarecobaltneedle" {
						require.Len(t, result.Documents, 2,
							"keyword-only production retrieval must retain both documents")
					} else if query == "orthogonalcanaryword" {
						require.Empty(t, result.Documents)
					}
					// The hyphenated keyword-only cases intentionally record their native parser
					// outcome; the original hybrid negative assertion above remains unchanged.
					positive := profile.vector && query == "semantic-positive" ||
						profile.keyword && query == "rarecobaltneedle"
					if positive {
						for _, reason := range []string{
							"body_unavailable", "embedding_unavailable", "index_not_ready", "timeout",
						} {
							require.NotContains(t, result.Meta.Reasons, reason)
							require.NotContains(t, result.Meta.Warnings, reason)
						}
					}
				})
			}
			if profile.name == "hybrid" {
				t.Run("fresh_authorized_vector_plan", func(t *testing.T) {
					exerciseWebAuthorizedVectorPlan(ctx, t, db, resolver)
				})
			}
		})
	}
}

// This separate experiment is not a service acceptance result. Its fresh real
// member grant admits the original driver statement before pool interception.
func exerciseWebAuthorizedVectorPlan(ctx context.Context, t *testing.T, db *gorm.DB,
	resolver *access.WebWorkspaceAccessResolver,
) {
	t.Helper()
	bounded, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	store := repository.NewEnterpriseAccessRepository(db)
	ws, err := resolver.Resolve(bounded, &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces})
	require.NoError(t, err)
	lookup := store.WebMemberPolicyLookup(ws, 2)
	kb, err := lookup.GetKnowledgeBaseByIDOnly(bounded, "member")
	require.NoError(t, err)
	rows := repository.NewKnowledgeRepository(db)
	scope, err := access.NewWebKnowledgeReadScope(bounded, ws, []*types.KnowledgeBase{kb},
		lookup, resolver.KnowledgePolicy(), rows)
	require.NoError(t, err)
	target, err := access.NewWebMemberTextTarget(bounded, scope, kb, store)
	require.NoError(t, err)
	const document = "member-tail-after-2048"
	read, err := target.ParsedDocumentContext(bounded, document)
	require.NoError(t, err)
	require.True(t, types.WorkspaceWebReadTenant(read) != 0, "the genuine member context must select the non-bulk path")
	plan := &webWirePlan{}
	read = context.WithValue(withWebStageEvidence(read, t, db), webWirePlanKey{}, plan)
	driver := retriever.NewKVHybridRetrieveEngine(pgdriver.NewPostgresRetrieveEngineRepository(db),
		types.PostgresRetrieverEngineType)
	_, err = driver.Retrieve(read, types.RetrieveParams{
		Query: "irrelevant-vector-query", Embedding: []float32{0, 0, 1}, Threshold: 0.6,
		KnowledgeBaseIDs: []string{"member"}, KnowledgeIDs: []string{document}, TopK: 4,
		RetrieverType: types.VectorRetrieverType, ExcludeGeneratedQuestionKBIDs: []string{"member"},
	})
	require.True(t, errors.Is(err, errWebWirePlanDone), "diagnostic must terminate with the plan-only sentinel")
	require.True(t, plan.captured.Load(), "the admitted main vector query must produce a sanitized plan")
	var statistics []struct {
		Relation                                   string
		Live, Dead, AnalyzeCount, AutoAnalyzeCount int64
		Analyzed, AutoAnalyzed                     bool
		Age, AutoAge                               sql.NullFloat64
	}
	err = db.WithContext(bounded).Raw(`SELECT relname AS relation,n_live_tup AS live,n_dead_tup AS dead,
 analyze_count,autoanalyze_count AS auto_analyze_count,last_analyze IS NOT NULL AS analyzed,
 last_autoanalyze IS NOT NULL AS auto_analyzed,EXTRACT(EPOCH FROM now()-last_analyze) AS age,
 EXTRACT(EPOCH FROM now()-last_autoanalyze) AS auto_age FROM pg_stat_all_tables
 WHERE schemaname=current_schema() AND relname IN ('chunks','embeddings') ORDER BY relname`).Scan(&statistics).Error
	require.True(t, target.CheckDocumentID(bounded, document) == nil,
		"live authority must remain valid before plan emission")
	require.True(t, types.CheckLegacySourceRead(db.WithContext(read), document, "member") == nil,
		"source/private/lifecycle authority must remain valid before plan emission")
	for _, node := range plan.nodes {
		t.Logf("synthetic authorized vector plan node=%+v", node)
	}
	t.Logf("synthetic authorized vector plan summary=%+v truncated=%t", plan.summary, plan.truncated)
	if err != nil {
		t.Log("synthetic authorized vector table statistics unavailable")
		return
	}
	for _, row := range statistics {
		category := webWireRelationName(row.Relation)
		if category == "chunk" || category == "embedding" {
			t.Logf("synthetic table statistics category=%s live=%d dead=%d analyzed=%t age_valid=%t age=%g",
				category, row.Live, row.Dead, row.Analyzed, row.Age.Valid, row.Age.Float64)
			t.Logf("synthetic table analyze category=%s count=%d auto_count=%d auto_present=%t",
				category, row.AnalyzeCount, row.AutoAnalyzeCount, row.AutoAnalyzed)
			t.Logf("synthetic table analyze category=%s auto_age_valid=%t auto_age=%g",
				category, row.AutoAge.Valid, row.AutoAge.Float64)
		}
	}
}
