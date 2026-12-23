package postgres_test

import (
	"context"
	"database/sql"
	"strings"
	"sync/atomic"
	"testing"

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

type exhaustedWebRankRows struct {
	interfaces.KnowledgeRepository
	invalidated *atomic.Bool
	unfiltered  atomic.Int64
	filtered    atomic.Int64
	document    atomic.Int64
}

func (r *exhaustedWebRankRows) ListKnowledgePageIdentities(ctx context.Context, tenant uint64, kb string,
	page *types.Pagination, filter types.KnowledgeListFilter,
) ([]string, int64, error) {
	if r.invalidated.Load() {
		if filter.Keyword == "" {
			r.unfiltered.Add(1)
			return nil, 0, access.ErrForbidden
		}
		r.filtered.Add(1)
	}
	return r.KnowledgeRepository.(interface {
		ListKnowledgePageIdentities(context.Context, uint64, string, *types.Pagination,
			types.KnowledgeListFilter) ([]string, int64, error)
	}).ListKnowledgePageIdentities(ctx, tenant, kb, page, filter)
}

func (r *exhaustedWebRankRows) GetKnowledgeByID(ctx context.Context, tenant uint64,
	id string,
) (*types.Knowledge, error) {
	if r.invalidated.Load() {
		r.document.Add(1)
	}
	return r.KnowledgeRepository.GetKnowledgeByID(ctx, tenant, id)
}

func exerciseWebRankExhaustedAlternative(ctx context.Context, t *testing.T, db *gorm.DB,
	resolver *access.WebWorkspaceAccessResolver, shares interfaces.KBShareService,
) {
	t.Helper()
	// This source workspace has exactly one share provenance and no published
	// Portal. Preserve both settings, including SQL NULL, for sibling fixtures.
	var originalStrategy, originalEngines sql.NullString
	require.NoError(t, db.Raw("SELECT indexing_strategy FROM knowledge_bases WHERE id='shared'").
		Row().Scan(&originalStrategy))
	require.NoError(t, db.Raw("SELECT retriever_engines FROM tenants WHERE id=3").Row().Scan(&originalEngines))
	callback := "web_rank_exhausted_alternative"
	t.Cleanup(func() {
		_ = db.Callback().Row().Remove(callback)
		require.NoError(t, db.Exec("UPDATE knowledge_bases SET indexing_strategy=? WHERE id='shared'",
			originalStrategy).Error)
		require.NoError(t, db.Exec("UPDATE tenants SET retriever_engines=? WHERE id=3", originalEngines).Error)
	})
	require.NoError(t, db.Exec("UPDATE tenants SET retriever_engines=? WHERE id=3",
		`{"engines":[{"retriever_type":"keywords","retriever_engine_type":"postgres"}]}`).Error)
	require.NoError(t, db.Exec("UPDATE knowledge_bases SET indexing_strategy=? WHERE id='shared'",
		`{"keyword_enabled":true,"vector_enabled":false}`).Error)
	registry := retriever.NewRetrieveEngineRegistry(nil, nil)
	require.NoError(t, registry.Register(retriever.NewKVHybridRetrieveEngine(
		pgdriver.NewPostgresRetrieveEngineRepository(db), types.PostgresRetrieverEngineType)))
	var invalidated atomic.Bool
	rows := &exhaustedWebRankRows{
		KnowledgeRepository: repository.NewKnowledgeRepository(db), invalidated: &invalidated,
	}
	search := service.NewWebDocumentSearchService(db, resolver, webRankUsers{db: db},
		webRankKBs{repo: repository.NewKnowledgeBaseRepository(db)}, webRankKnowledge{rows: rows}, rows,
		repository.NewChunkRepository(db), shares, repository.NewTenantRepository(db), nil, registry, nil)
	var mutationError error
	require.NoError(t, db.Callback().Row().After("gorm:row").Register(callback, func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), "web_lexical") && invalidated.CompareAndSwap(false, true) {
			mutationError = db.Exec("UPDATE knowledge_bases SET indexing_strategy=? WHERE id='shared'",
				`{"keyword_enabled":false,"vector_enabled":false}`).Error
		}
	}))
	var configRejected atomic.Bool
	result, err := search.Search(service.WithWebDocumentSearchDiagnostics(ctx, func(stage, _ string) {
		if stage == "rank_config" {
			configRejected.Store(true)
		}
	}), service.WebDocumentSearchRequest{Query: "needle", Scope: "current_kb", KBID: "shared", Limit: 10})
	require.NoError(t, mutationError)
	require.True(t, invalidated.Load(), "the real PostgreSQL lexical rank must execute before invalidation")
	require.True(t, configRejected.Load(), "exercise fresh post-rank config rejection, not an earlier guard failure")
	require.Zero(t, rows.unfiltered.Load(), "exhausted native proofs cannot sample the first256 body candidates")
	require.NoError(t, err)
	require.Empty(t, result.Documents)
	require.Contains(t, result.Meta.Reasons, "candidate_revalidation_failed")
	require.Equal(t, int64(1), rows.filtered.Load(), "only the exact query's filename fallback remains permitted")
	require.Zero(t, rows.document.Load(), "no document body rows may follow exhausted native config proofs")
}

func exerciseWebRankAlternativeRevocation(ctx context.Context, t *testing.T, db *gorm.DB,
	resolver *access.WebWorkspaceAccessResolver, shares interfaces.KBShareService,
) {
	t.Helper()
	require.NoError(t, db.Exec(`UPDATE tenants SET retriever_engines=? WHERE id=2`,
		`{"engines":[{"retriever_type":"keywords","retriever_engine_type":"postgres"}]}`).Error)
	require.NoError(t, db.Exec(`UPDATE knowledge_bases SET indexing_strategy=? WHERE id='member'`,
		`{"keyword_enabled":true,"vector_enabled":false}`).Error)
	require.NoError(t, db.Exec(`INSERT INTO knowledges(id,tenant_id,knowledge_base_id,type,title,source,
file_name,parse_status,enable_status,channel) VALUES('public-alternative',2,'member','file','Original',
'synthetic','original.txt','completed','enabled','web')`).Error)
	require.NoError(t, db.Exec(`INSERT INTO chunks(id,tenant_id,knowledge_base_id,knowledge_id,content,
chunk_type,is_enabled,chunk_index,start_at,end_at) VALUES('public-alternative-chunk',2,'member',
'public-alternative','alternateproofneedle','text',true,0,0,length('alternateproofneedle'))`).Error)
	require.NoError(t, db.Exec(`INSERT INTO embeddings(source_id,source_type,chunk_id,knowledge_id,
knowledge_base_id,content,dimension,embedding,is_enabled) VALUES('public-alternative-chunk',?,
'public-alternative-chunk','public-alternative','member','alternateproofneedle',3,'[0,1,0]',true)`,
		types.ChunkSourceType).Error)
	registry := retriever.NewRetrieveEngineRegistry(nil, nil)
	require.NoError(t, registry.Register(retriever.NewKVHybridRetrieveEngine(
		pgdriver.NewPostgresRetrieveEngineRepository(db), types.PostgresRetrieverEngineType)))
	rows := repository.NewKnowledgeRepository(db)
	search := service.NewWebDocumentSearchService(db, resolver, webRankUsers{db: db},
		webRankKBs{repo: repository.NewKnowledgeBaseRepository(db)}, webRankKnowledge{rows: rows}, rows,
		repository.NewChunkRepository(db), shares, repository.NewTenantRepository(db), nil, registry, nil)
	var revoked atomic.Bool
	var mutationError error
	callback := "web_rank_alternative_revocation"
	require.NoError(t, db.Callback().Row().After("gorm:row").Register(callback, func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), "web_lexical") && revoked.CompareAndSwap(false, true) {
			mutationError = db.Exec(`UPDATE tenant_members SET status='disabled'
WHERE user_id='reader' AND tenant_id=2`).Error
		}
	}))
	defer func() {
		_ = db.Callback().Row().Remove(callback)
		require.NoError(t, db.Exec(`UPDATE tenant_members SET status='active'
WHERE user_id='reader' AND tenant_id=2`).Error)
	}()
	result, err := search.Search(service.WithWebDocumentSearchDiagnostics(ctx, func(stage, class string) {
		t.Logf("synthetic alternative failure stage=%s class=%s", stage, class)
	}), service.WebDocumentSearchRequest{Query: "alternateproofneedle", Scope: "current_kb", KBID: "member", Limit: 10})
	require.NoError(t, mutationError)
	require.True(t, revoked.Load(), "real rank SQL must cross the revocation boundary")
	require.NoError(t, err)
	require.Len(t, result.Documents, 1, "a fresh independent public proof preserves the permitted body")
	require.Equal(t, "public-alternative", result.Documents[0].DocumentID)
	require.Equal(t, "alternateproofneedle", result.Documents[0].Snippet)
}
