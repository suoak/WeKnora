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
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type webRankUsers struct {
	interfaces.UserService
	db *gorm.DB
}

func (u webRankUsers) GetUserByID(ctx context.Context, id string) (*types.User, error) {
	return (webPGUsers{u.db}).GetUserByID(ctx, id)
}

type webRankKBs struct {
	interfaces.KnowledgeBaseService
	repo interfaces.KnowledgeBaseRepository
}

func (s webRankKBs) GetRepository() interfaces.KnowledgeBaseRepository { return s.repo }

type webRankKnowledge struct {
	interfaces.KnowledgeService
	rows interfaces.KnowledgeRepository
}

func (s webRankKnowledge) GetKnowledgeByIDOnly(ctx context.Context, id string) (*types.Knowledge, error) {
	return s.rows.GetKnowledgeByIDOnly(ctx, id)
}

// Called by the disposable migrated PostgreSQL fixture, never by a mock ranker.
func exerciseLargeWebDocumentRank(ctx context.Context, t *testing.T, db *gorm.DB,
	resolver *access.WebWorkspaceAccessResolver, shares interfaces.KBShareService,
) {
	t.Helper()
	rows := repository.NewKnowledgeRepository(db)
	registry := retriever.NewRetrieveEngineRegistry(nil, nil)
	engine := retriever.NewKVHybridRetrieveEngine(pgdriver.NewPostgresRetrieveEngineRepository(db),
		types.PostgresRetrieverEngineType)
	require.NoError(t, registry.Register(engine))
	require.NoError(t, db.Exec(`UPDATE tenants SET retriever_engines=? WHERE id IN (2,3)`,
		`{"engines":[{"retriever_type":"keywords","retriever_engine_type":"postgres"}]}`).Error)
	require.NoError(t, db.Exec(`UPDATE knowledge_bases SET indexing_strategy=? WHERE id IN ('member','shared')`,
		`{"keyword_enabled":true,"vector_enabled":false}`).Error)
	search := service.NewWebDocumentSearchService(db, resolver, webRankUsers{db: db},
		webRankKBs{repo: repository.NewKnowledgeBaseRepository(db)}, webRankKnowledge{rows: rows}, rows,
		repository.NewChunkRepository(db), shares, repository.NewTenantRepository(db), nil, registry, nil)
	for _, owner := range []struct {
		kb     string
		tenant uint64
	}{{"member", 2}, {"shared", 3}} {
		t.Run("rank_large_"+owner.kb, func(t *testing.T) {
			require.NoError(
				t,
				db.Exec(`INSERT INTO knowledges(id,tenant_id,knowledge_base_id,type,title,source,
file_name,
parse_status,enable_status,channel) SELECT ?||'-filler-'||n,?,?,'url','filler','synthetic','filler.txt',
'completed','enabled','web' FROM generate_series(1,2050) n`, owner.kb, owner.tenant, owner.kb).Error,
			)
			tail := owner.kb + "-tail-after-2048"
			require.NoError(
				t,
				db.Exec(`INSERT INTO knowledges(id,tenant_id,knowledge_base_id,type,title,source,
file_name,
parse_status,enable_status,channel,created_at) VALUES(?,?,?,'url','Old tail','synthetic','irrelevant.txt',
'completed','enabled','web','2000-01-01')`, tail, owner.tenant, owner.kb).Error,
			)
			require.NoError(t, db.Exec(`INSERT INTO chunks(id,tenant_id,knowledge_base_id,knowledge_id,content,
chunk_type,is_enabled,chunk_index,start_at,end_at)
VALUES(?,?,?,?,'rarecobaltneedle original text','text',true,0,0,length('rarecobaltneedle original text'))`,
				tail+"-chunk", owner.tenant, owner.kb, tail).Error)
			require.NoError(t, db.Exec(`INSERT INTO embeddings(source_id,source_type,chunk_id,knowledge_id,
knowledge_base_id,content,dimension,embedding,is_enabled) VALUES(?,?,?,?,?,'rarecobaltneedle original text',
3,'[1,0,0]',true)`, tail+"-chunk", types.ChunkSourceType, tail+"-chunk", tail, owner.kb).Error)
			require.NoError(t, db.Exec(`INSERT INTO chunks(id,tenant_id,knowledge_base_id,knowledge_id,content,
chunk_type,is_enabled,chunk_index,start_at,end_at)
SELECT ?||'-dense-'||n,?,?,?,'rarecobaltneedle original text','text',true,n,0,
length('rarecobaltneedle original text') FROM generate_series(1,200) n`,
				tail, owner.tenant, owner.kb, tail).Error)
			require.NoError(t, db.Exec(`INSERT INTO embeddings(source_id,source_type,chunk_id,knowledge_id,
knowledge_base_id,content,dimension,embedding,is_enabled)
SELECT id,?,id,knowledge_id,knowledge_base_id,content,3,'[1,0,0]',true FROM chunks
WHERE knowledge_id=? AND chunk_index>0`, types.ChunkSourceType, tail).Error)
			second := owner.kb + "-second-after-2048"
			require.NoError(
				t,
				db.Exec(`INSERT INTO knowledges(id,tenant_id,knowledge_base_id,type,title,source,
file_name,
parse_status,enable_status,channel,created_at) VALUES(?,?,?,'url','Second tail','synthetic','second.txt',
'completed','enabled','web','2000-01-01')`, second, owner.tenant, owner.kb).Error,
			)
			require.NoError(t, db.Exec(`INSERT INTO chunks(id,tenant_id,knowledge_base_id,knowledge_id,content,
chunk_type,is_enabled,chunk_index,start_at,end_at)
VALUES(?,?,?,?,'rarecobaltneedle second text','text',true,0,0,length('rarecobaltneedle second text'))`,
				second+"-chunk", owner.tenant, owner.kb, second).Error)
			require.NoError(t, db.Exec(`INSERT INTO embeddings(source_id,source_type,chunk_id,knowledge_id,
knowledge_base_id,content,dimension,embedding,is_enabled)
VALUES(?,?,?,?,?,'rarecobaltneedle second text',3,'[1,0,0]',true)`,
				second+"-chunk", types.ChunkSourceType, second+"-chunk", second, owner.kb).Error)
			// Strong filename candidates that lack subject approval must be
			// excluded inside SQL, before the metadata candidate page limit.
			require.NoError(
				t,
				db.Exec(`INSERT INTO knowledges(id,tenant_id,knowledge_base_id,type,title,source,
file_name,
parse_status,enable_status,channel)
SELECT ?||'-denied-'||n,?,?,'url','rarecobaltneedle','synthetic','rarecobaltneedle.txt',
'completed','enabled','web' FROM generate_series(1,130) n`, owner.kb, owner.tenant, owner.kb).Error,
			)
			require.NoError(t, db.Exec(`INSERT INTO knowledge_access_policies(knowledge_id,state,policy,content_class,
source_acl_state,revision,resource_version,proposed_by,updated_by)
SELECT id,'pending_review','inherit','ordinary','local',1,'unapproved','sharer','sharer' FROM knowledges
WHERE knowledge_base_id=? AND id LIKE ?`, owner.kb, owner.kb+"-denied-%").Error)
			require.NoError(
				t,
				db.Exec(`INSERT INTO knowledges(id,tenant_id,knowledge_base_id,type,title,source,
file_name,
parse_status,enable_status,channel)
SELECT ?||'-stale-'||n,?,?,'url','rarecobaltneedle','synthetic','rarecobaltneedle.txt',
'completed','enabled','web' FROM generate_series(1,66) n`, owner.kb, owner.tenant, owner.kb).Error,
			)
			require.NoError(t, db.Exec(`INSERT INTO knowledge_access_policies(knowledge_id,state,policy,content_class,
source_acl_state,revision,resource_version,proposed_by,reviewed_by,reviewed_at,updated_by)
SELECT id,'approved','inherit','ordinary','local',1,repeat('0',64),'sharer','reader',now(),'reader'
FROM knowledges WHERE knowledge_base_id=? AND id LIKE ?`, owner.kb, owner.kb+"-stale-%").Error)
			var rankQueries atomic.Int64
			var allQueries atomic.Int64
			count := func(tx *gorm.DB) {
				allQueries.Add(1)
				sql := tx.Statement.SQL.String()
				if strings.Contains(sql, "web_lexical") || strings.Contains(sql, "MAX(rank_score)") ||
					strings.Contains(sql, "k.id AS document_id") {
					rankQueries.Add(1)
				}
			}
			callback := "web_large_rank_" + owner.kb
			require.NoError(t, db.Callback().Query().After("gorm:query").Register(callback, count))
			require.NoError(t, db.Callback().Row().After("gorm:row").Register(callback, count))
			t.Cleanup(func() {
				_ = db.Callback().Query().Remove(callback)
				_ = db.Callback().Row().Remove(callback)
			})
			started := time.Now()
			var indexFailure atomic.Bool
			traced := service.WithWebDocumentSearchDiagnostics(
				withWebStageEvidence(ctx, t, db),
				func(stage, class string) {
					if stage == "rank_index" {
						indexFailure.Store(true)
					}
					t.Logf("synthetic Web search failure stage=%s class=%s", stage, class)
				},
			)
			result, err := search.Search(traced, service.WebDocumentSearchRequest{
				Query: "rarecobaltneedle", Scope: "current_kb", KBID: owner.kb, Limit: 50,
			})
			require.NoError(t, err)
			require.False(t, indexFailure.Load(), "metadata rank must execute its indexed channel")
			require.NotContains(t, result.Meta.Reasons, "body_unavailable")
			t.Logf("real PostgreSQL %s >2048 ranked service duration=%s rank_queries=%d meta=%+v", owner.kb,
				time.Since(started), rankQueries.Load(), result.Meta)
			require.GreaterOrEqual(
				t,
				rankQueries.Load(),
				int64(4),
				"stale leading proofs require another actual rank page",
			)
			require.LessOrEqual(t, rankQueries.Load(), int64(6), "bounded rank pages independent of KB/chunk size")
			require.True(t, result.Meta.Partial)
			require.Contains(t, result.Meta.Reasons, "candidate_revalidation_failed")
			require.Len(t, result.Documents, 2, "201 chunks in one document cannot starve a different document")
			ids := []string{}
			for _, hit := range result.Documents {
				ids = append(ids, hit.DocumentID)
				require.Contains(t, hit.Snippet, "rarecobaltneedle")
				require.Equal(t, owner.tenant, hit.TenantID)
				require.Equal(t, owner.kb, hit.KBID)
			}
			require.ElementsMatch(t, []string{tail, second}, ids)
			for _, id := range []string{second, tail} {
				before := allQueries.Load()
				started := time.Now()
				preview, err := search.PreviewAt(traced, id, id+"-chunk")
				t.Logf("real PG preview document=%s duration=%s queries=%d", id,
					time.Since(started), allQueries.Load()-before)
				require.NoError(t, err)
				require.Equal(t, id, preview.Document.DocumentID)
			}
		})
	}
}
