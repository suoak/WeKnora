package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/pgvector/pgvector-go"
	pgdriver "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// This is an independent ordinary-only plan. Existing Web/finite-allow SQL
// builders and their entrypoints retain their existing behavior.
func manifestCanonicalRelation(db *gorm.DB, tenant string) string {
	return portalCanonicalChunkRelation(db, tenant, true, true) + `
 AND acl_b.type='document'
 AND NOT EXISTS(SELECT 1 FROM feishu_private_kbs p WHERE p.kb_id=acl_b.id)
 AND NOT EXISTS(SELECT 1 FROM evaluation_runs e WHERE e.kb_id=acl_b.id AND
   e.tenant_id=acl_b.tenant_id)
 AND NOT EXISTS(SELECT 1 FROM data_sources d WHERE d.knowledge_base_id=acl_b.id AND
 (d.legacy_access_state IS DISTINCT FROM 'unmanaged' OR d.tenant_id IS NULL OR
   d.tenant_id<>acl_b.tenant_id))
 AND NOT EXISTS(SELECT 1 FROM feishu_legacy_resources l WHERE
   l.knowledge_base_id=acl_b.id)
 AND acl_k.channel IS DISTINCT FROM 'feishu_personal'
 AND NOT EXISTS(SELECT 1 FROM task_pending_ops receipt WHERE
   receipt.scope='personal_exact_receipt_v1' AND receipt.scope_id=acl_k.id)
 AND NOT EXISTS(SELECT 1 FROM knowledges inventory LEFT JOIN document_access_epochs
   epoch ON epoch.knowledge_id=inventory.id
 WHERE inventory.knowledge_base_id=acl_b.id AND inventory.deleted_at IS NULL AND
 (inventory.id='' OR inventory.tenant_id IS NULL OR
   inventory.tenant_id<>acl_b.tenant_id OR
 epoch.knowledge_id IS NULL OR epoch.generation IS NULL OR epoch.generation<=0 OR
   epoch.incarnation IS NULL OR length(epoch.incarnation)<>32 OR
 inventory.updated_at IS NULL OR NOT isfinite(inventory.updated_at) OR
   inventory.updated_at<=TIMESTAMPTZ '0001-01-01 00:00:00+00'))
 AND NOT EXISTS(SELECT 1 FROM knowledge_access_policies deny JOIN knowledges
   inventory ON inventory.id=deny.knowledge_id
 WHERE inventory.knowledge_base_id=acl_b.id AND inventory.deleted_at IS NULL AND
 (deny.state='revoked' OR deny.policy IN ('restricted','mcp_blocked','deny') OR
   deny.content_class='mixed' OR deny.source_acl_state='revoked'))`
}

func manifestRetrievalSQL(db *gorm.DB, tenant uint64, kb string, p types.RetrieveParams) (string, []any) {
	// Explicit IDs are already strictly matched by the grant; still bind them
	// within the canonical relation, before its sole result LIMIT.
	ids := func(start int) (string, []any) {
		marks := []string{}
		args := []any{}
		for i, id := range p.KnowledgeIDs {
			marks = append(marks, fmt.Sprintf("$%d", start+i))
			args = append(args, id)
		}
		if len(marks) == 0 {
			return "", nil
		}
		return " AND acl_k.id IN (" + strings.Join(marks, ",") + ")", args
	}
	if p.RetrieverType == types.KeywordsRetrieverType {
		filter, args := ids(6)
		relation := manifestCanonicalRelation(db, "$3") + filter
		query := `WITH lexical AS MATERIALIZED (
 SELECT id,paradedb.score(id) AS score FROM embeddings WHERE content ||| $1 AND
   knowledge_base_id=$2 AND is_enabled=true
 ) SELECT proof.*,lexical.score FROM lexical JOIN LATERAL (
 SELECT embeddings.id,canonical.content,embeddings.source_id,embeddings.source_type,
   embeddings.chunk_id,
 embeddings.knowledge_id,embeddings.knowledge_base_id,embeddings.tag_id
 FROM embeddings JOIN LATERAL (SELECT acl_c.content ` + relation + `
 AND acl_c.id=embeddings.chunk_id AND acl_c.id=embeddings.source_id
 AND acl_c.knowledge_id=embeddings.knowledge_id AND
   acl_c.knowledge_base_id=embeddings.knowledge_base_id
 AND ` + portalCanonicalIndexText() + ` AND embeddings.source_type=$4 OFFSET 0) canonical ON true
 WHERE embeddings.id=lexical.id OFFSET 0) proof ON true ORDER BY lexical.score DESC,
   lexical.id LIMIT $5`
		return query, append([]any{p.Query, kb, tenant, types.ChunkSourceType, p.TopK}, args...)
	}
	filter, args := ids(9)
	relation := manifestCanonicalRelation(db, "$3") + filter
	where := `WHERE embeddings.knowledge_base_id=$5 AND embeddings.is_enabled=true AND $2::int>0`
	query := portalVectorSQLWithRelation(len(p.Embedding), "$3", "", where, relation, 6, 7, 8)
	return query, append(
		[]any{
			pgvector.NewHalfVector(p.Embedding),
			len(p.Embedding),
			tenant,
			types.ChunkSourceType,
			kb,
			100,
			1 - p.Threshold,
			p.TopK,
		},
		args...)
}

// RetrievePortalManifest retrieves only through the explicit manifest capability.
func (g *pgRepository) RetrievePortalManifest(
	ctx context.Context,
	grant *access.PortalManifestGrant,
	p types.RetrieveParams,
) ([]*types.RetrieveResult, error) {
	if g == nil || g.db == nil || ctx == nil || grant == nil {
		return nil, access.ErrDocumentFilterDenied
	}
	if _, ok := g.db.Dialector.(*pgdriver.Dialector); !ok {
		return nil, access.ErrDocumentFilterDenied
	}
	pool, ok := g.db.ConnPool.(*sql.DB)
	if !ok || !grant.AuthorizesSQLPool(pool) {
		return nil, access.ErrDocumentFilterDenied
	}
	if g.db.Statement != nil && g.db.Statement.ConnPool != pool {
		return nil, access.ErrDocumentFilterDenied
	}
	if !types.AssetLifecycleGuardsEnabled(g.db) || !types.LegacyReadGuardsEnabled(g.db) ||
		!types.PrivateKBGuardsEnabled(g.db) ||
		!types.EvaluationCorpusGuardsEnabled(g.db) {
		return nil, access.ErrDocumentFilterDenied
	}
	p, err := grant.PrepareRetrieval(ctx, types.PostgresRetrieverEngineType, p)
	if err != nil {
		return nil, err
	}
	tenant, kb := grant.ResourceIdentity()
	query, args := manifestRetrievalSQL(g.db, tenant, kb, p)
	bounded, cancel := context.WithTimeout(access.WithoutPortalSnapshotReads(ctx), 2*time.Second)
	defer cancel()
	var rows []pgVectorWithScore
	err = g.db.WithContext(bounded).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL jit = off").Error; err != nil {
			return err
		}
		return tx.Raw(query, args...).Scan(&rows).Error
	}, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, err
	}
	// A direct driver call has the same fresh boundary as the service adapter.
	ids := []string{}
	seen := map[string]bool{}
	results := make([]*types.IndexWithScore, 0, len(rows))
	match := types.MatchTypeKeywords
	if p.RetrieverType == types.VectorRetrieverType {
		match = types.MatchTypeEmbedding
	}
	for i := range rows {
		row := &rows[i]
		if i >= p.TopK || row.KnowledgeBaseID != kb || row.KnowledgeID == "" || row.ChunkID == "" ||
			row.SourceID != row.ChunkID ||
			row.SourceType != int(types.ChunkSourceType) {
			return nil, access.ErrDocumentFilterDenied
		}
		if !seen[row.KnowledgeID] {
			ids = append(ids, row.KnowledgeID)
			seen[row.KnowledgeID] = true
		}
		results = append(results, fromDBVectorEmbeddingWithScore(row, match))
	}
	if len(ids) > 0 {
		err = grant.MatchesDocuments(ctx, ids)
	} else {
		err = grant.Revalidate(ctx)
	}
	if err != nil {
		return nil, err
	}
	return []*types.RetrieveResult{
		{Results: results, RetrieverEngineType: types.PostgresRetrieverEngineType, RetrieverType: p.RetrieverType},
	}, nil
}
