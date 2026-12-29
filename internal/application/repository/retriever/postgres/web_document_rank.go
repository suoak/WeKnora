package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// RankWebDocuments aggregates document scores before its only candidate limit.
// It returns metadata hints only; neither this query nor a receipt row grants a
// parsed read. Exact subject/source/file/manifest proof is required afterwards.
func (g *pgRepository) RankWebDocuments(ctx context.Context, target *access.WebTextTargetUnion,
	p access.WebDocumentRankParams,
) ([]access.WebDocumentRankCandidate, bool, error) {
	if g == nil || g.db == nil || g.db.Name() != "postgres" || target == nil || p.Limit < 1 ||
		p.Limit > 128 || len(p.Excluded) > 1024 || p.Query == "" || len(p.Query) > 4096 || len(p.Embedding) > 4096 {
		return nil, false, access.ErrDocumentFilterDenied
	}
	threshold := p.Threshold
	if threshold == 0 {
		threshold = (*types.RetrievalConfig)(nil).GetEffectiveVectorThreshold()
	}
	if math.IsNaN(threshold) || math.IsInf(threshold, 0) || threshold < 0 || threshold > 1 {
		return nil, false, access.ErrDocumentFilterDenied
	}
	bindings, err := target.Bindings(ctx, g.db.Config)
	if err != nil {
		return nil, false, err
	}
	d := bindings[0].Descriptor
	if d.TenantID > math.MaxInt64 {
		return nil, false, access.ErrDocumentFilterDenied
	}
	read := ctx
	branches := g.db.Where("1=0")
	for _, binding := range bindings {
		selection := binding.Selection
		if selection.Mode == access.WebDocumentsNone {
			continue
		}
		current, err := binding.Target.Context(ctx)
		if err != nil {
			return nil, false, err
		}
		current, err = access.BindWebTextCanonicalProfile(current, g.db.Config)
		if err != nil {
			return nil, false, err
		}
		read = current
		// Each OR branch retains its own complete scope/source/public policy.
		user := types.CallerFromContext(current).UserID
		branch := g.db.Where(
			portalReadCanonicalPredicate(current, g.db, "?", binding.Public, binding.Public),
			d.TenantID, types.ChunkSourceType,
		).
			Where(privateSourceCandidatePredicate("?"), types.CallerFromContext(current).UserID).
			Where(webRankSubjectPredicate, user, user).
			Where(webRankSourcePredicate(current))
		if selection.Mode == access.WebDocumentsSelected {
			branch = branch.Where("embeddings.knowledge_id IN ?", selection.IDs)
		}
		branches = branches.Or(branch)
	}
	baseOn := func(db *gorm.DB) *gorm.DB {
		q := db.WithContext(read).Table("embeddings").
			Where("embeddings.knowledge_base_id=? AND "+
				"(embeddings.is_enabled IS NULL OR embeddings.is_enabled=true)", d.ID).
			Where(branches).
			Where("NOT (" + types.GeneratedQuestionRowPredicate("embeddings") + ")")
		if predicate := types.EvaluationCorpusSQL(db, "embeddings.knowledge_base_id", "?", "?"); predicate != "" {
			tenant, kb := types.EvaluationCorpusAccess(read)
			q = q.Where(predicate, kb, tenant)
		}
		if len(p.Excluded) > 0 {
			q = q.Where("embeddings.knowledge_id NOT IN ?", p.Excluded)
		}
		return q
	}
	base := func() *gorm.DB { return baseOn(g.db) }
	byID := map[string]access.WebDocumentRankCandidate{}
	truncated := false
	var channelError error
	nameBranches := g.db.Where("1=0")
	for _, binding := range bindings {
		if binding.Selection.Mode == access.WebDocumentsNone {
			continue
		}
		branch := g.db.Where(
			"k.tenant_id=? AND k.knowledge_base_id=?",
			binding.Descriptor.TenantID,
			binding.Descriptor.ID,
		)
		current, err := binding.Target.Context(ctx)
		if err != nil {
			return nil, false, err
		}
		source := "((" + ordinaryNativeSourceCandidatePredicate(current) + ") OR (" +
			"k.channel='feishu_personal' AND " + webRankNameReceiptPredicate + "))"
		source = strings.ReplaceAll(source, "embeddings.knowledge_base_id", "k.knowledge_base_id")
		source = strings.ReplaceAll(source, "embeddings.knowledge_id", "k.id")
		branch = branch.Where(source)
		if binding.Public {
			policy := strings.ReplaceAll(portalCanonicalPolicy(true, true), "acl_k.", "k.")
			policy = strings.ReplaceAll(policy, "acl_b.id", "k.knowledge_base_id")
			branch = branch.Where("TRUE " + policy)
		}
		if binding.Selection.Mode == access.WebDocumentsSelected {
			branch = branch.Where("k.id IN ?", binding.Selection.IDs)
		}
		nameBranches = nameBranches.Or(branch)
	}
	nameQuery := g.db.WithContext(read).Table("knowledges k").
		Select("k.tenant_id,k.knowledge_base_id AS kb_id,k.id AS document_id").
		Where(nameBranches).
		Where("k.deleted_at IS NULL AND k.parse_status<>'deleting' AND "+
			"COALESCE(k.enable_status,'enabled')<>'disabled'").
		Where("STRPOS(LOWER(COALESCE(k.file_name,'')),LOWER(?))>0 OR STRPOS(LOWER(COALESCE(k.title,'')),LOWER(?))>0",
			p.Query, p.Query).
		Where(strings.ReplaceAll(webRankSubjectPredicate, "embeddings.knowledge_id", "k.id"),
			types.CallerFromContext(read).UserID, types.CallerFromContext(read).UserID).
		Where("NOT EXISTS(SELECT 1 FROM feishu_private_kbs p WHERE p.kb_id=k.knowledge_base_id AND p.owner_id<>?)",
			types.CallerFromContext(read).UserID)
	if predicate := types.EvaluationCorpusSQL(g.db, "k.knowledge_base_id", "?", "?"); predicate != "" {
		tenant, kb := types.EvaluationCorpusAccess(read)
		nameQuery = nameQuery.Where(predicate, kb, tenant)
	}
	if len(p.Excluded) > 0 {
		nameQuery = nameQuery.Where("k.id NOT IN ?", p.Excluded)
	}
	var names []access.WebDocumentRankCandidate
	if err := nameQuery.Order("k.id").Limit(p.Limit + 1).Find(&names).Error; err != nil {
		return nil, false, err
	}
	if len(names) > p.Limit {
		truncated = true
		names = names[:p.Limit]
	}
	for _, row := range names {
		if err := target.CheckWebDocumentRankCandidate(row); err != nil {
			return nil, false, err
		}
		row.Score = 2
		byID[row.DocumentID] = row
	}
	indexedCtx, finishIndexed := access.BeginWebRankSQLStage(read, "rank_indexed")
	indexed, probeErr := webRankProbeExists(g.db.WithContext(indexedCtx), base().Select("1").Limit(1))
	finishIndexed()
	if probeErr != nil {
		return nil, false, probeErr
	}
	if !indexed {
		channelError = access.ErrWebDocumentIndexNotReady
	}
	collect := func(build func(*gorm.DB) *gorm.DB, keyword bool) error {
		var rows []access.WebDocumentRankCandidate
		if keyword {
			keywordCtx, finishKeyword := access.BeginWebRankSQLStage(read, "rank_keyword")
			defer finishKeyword()
			sql, vars := webRankKeywordSQL(build(g.db).WithContext(keywordCtx), d, p)
			if err := portalKeywordQuerySession(g.db.WithContext(keywordCtx), func(tx *gorm.DB) error {
				return tx.Raw("?", clause.Expr{SQL: sql, Vars: vars}).Scan(&rows).Error
			}); err != nil {
				return err
			}
		} else {
			vectorCtx, finishVector := access.BeginWebRankSQLStage(read, "rank_vector")
			defer finishVector()
			// Construct the same query on the owned transaction instead of
			// rebinding a statement/connection or rendering SQL with callbacks.
			// This retains one actual aggregate and the original parameters.
			err := webRankVectorRows(g.db.WithContext(vectorCtx), func(tx *gorm.DB) *gorm.DB {
				return build(tx).WithContext(vectorCtx).
					Select("CAST(? AS bigint) AS tenant_id,knowledge_base_id AS kb_id,"+
						"knowledge_id AS document_id,MAX(rank_score) AS score", int64(d.TenantID)).
					Group("knowledge_base_id,knowledge_id").
					Order("score DESC,knowledge_id ASC").
					Limit(p.Limit + 1)
			}, &rows)
			if err != nil {
				return err
			}
		}
		if len(rows) > p.Limit {
			truncated = true
			rows = rows[:p.Limit]
		}
		for rank, row := range rows {
			if err := target.CheckWebDocumentRankCandidate(row); err != nil || math.IsNaN(row.Score) ||
				math.IsInf(row.Score, 0) {
				return access.ErrDocumentFilterDenied
			}
			// Reciprocal ranks combine independent keyword/vector document lists.
			row.Score = 1 / float64(61+rank)
			prior := byID[row.DocumentID]
			row.Score += prior.Score
			byID[row.DocumentID] = row
		}
		return nil
	}
	if p.Keyword && indexed {
		if err := collect(baseOn, true); err != nil {
			channelError = errors.Join(access.ErrWebDocumentIndexIncomplete, err)
		}
	}
	if len(p.Embedding) > 0 && indexed {
		for _, value := range p.Embedding {
			if math.IsNaN(float64(value)) || math.IsInf(float64(value), 0) {
				return nil, false, access.ErrDocumentFilterDenied
			}
		}
		vector, err := json.Marshal(p.Embedding)
		if err != nil {
			return nil, false, err
		}
		dimension := strconv.Itoa(len(p.Embedding))
		probe := base().Select("1").Where("dimension IS DISTINCT FROM ?", len(p.Embedding)).Limit(1)
		dimensionCtx, finishDimension := access.BeginWebRankSQLStage(read, "rank_dimension")
		incompatible, dimensionErr := webRankProbeExists(g.db.WithContext(dimensionCtx), probe)
		finishDimension()
		if dimensionErr != nil {
			return nil, false, dimensionErr
		}
		if incompatible {
			channelError = access.ErrWebDocumentIndexIncomplete
		}
		// Aggregate the complete authorized current relation, rather than a
		// chunk TopK that can starve all but one many-chunk document.
		vectorQuery := func(db *gorm.DB) *gorm.DB {
			q := baseOn(db).Where("dimension=? AND embedding IS NOT NULL", len(p.Embedding)).
				Where("embedding::halfvec("+dimension+") <=> ?::halfvec("+dimension+") <= ?",
					string(vector), 1-threshold).
				Select("embeddings.*,1-(embedding::halfvec("+dimension+") <=> ?::halfvec("+
					dimension+")) AS rank_score", string(vector))
			return db.WithContext(read).Table("(?) AS embeddings", q)
		}
		if err := collect(vectorQuery, false); err != nil {
			channelError = errors.Join(access.ErrWebDocumentIndexIncomplete, err)
		}
	}
	if _, err := target.Bindings(access.WithoutPortalSnapshotReads(ctx), g.db.Config); err != nil {
		return nil, false, err
	}
	rows := make([]access.WebDocumentRankCandidate, 0, len(byID))
	for _, row := range byID {
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Score == rows[j].Score {
			return rows[i].DocumentID < rows[j].DocumentID
		}
		return rows[i].Score > rows[j].Score
	})
	if len(rows) > p.Limit {
		truncated = true
		rows = rows[:p.Limit]
	}
	return rows, truncated, channelError
}

// Explicit policy combinations must be known before candidate LIMIT. Reviewed
// canonical versions and both exact grants are still freshly proved after rank.
const webRankSubjectPredicate = `NOT EXISTS(SELECT 1 FROM knowledge_access_policies p
WHERE p.knowledge_id=embeddings.knowledge_id AND NOT COALESCE((
p.state='approved' AND p.revision>0 AND p.source_acl_state='local' AND
((p.policy='inherit' AND p.content_class='ordinary') OR
(p.policy IN ('restricted','mcp_blocked') AND p.content_class IN ('ordinary','mixed') AND
EXISTS(SELECT 1 FROM document_subject_grants s WHERE s.knowledge_id=p.knowledge_id AND s.user_id=?
 AND s.operation='read' AND s.state='approved' AND s.revision>0 AND s.resource_version=p.resource_version) AND
EXISTS(SELECT 1 FROM document_subject_grants s WHERE s.knowledge_id=p.knowledge_id AND s.user_id=?
 AND s.operation='search' AND s.state='approved' AND s.revision>0 AND s.resource_version=p.resource_version)))),false))`

const webRankNameReceiptPredicate = `NOT EXISTS(SELECT 1 FROM task_pending_ops bad
WHERE bad.scope_id=k.id AND bad.scope='personal_exact_receipt_v1' AND bad.op<>'published')
AND (COALESCE(k.channel,'')<>'feishu_personal' OR EXISTS(SELECT 1 FROM task_pending_ops r
WHERE r.tenant_id=k.tenant_id AND r.scope_id=k.id AND
((r.scope='personal_exact_receipt_v1' AND r.op='published') OR
(r.scope='personal_index_receipt' AND r.op='verified' AND r.payload->>'payload_version'='1'
AND r.payload->>'knowledge_id'=k.id AND r.payload->>'file_hash'=k.file_hash
AND r.payload->>'attempt_id'=k.metadata::jsonb->>'feishu_mvp_attempt'
AND r.payload->>'manifest_sha256'=k.metadata::jsonb->>'feishu_manifest_sha256'))))`

func webRankSourcePredicate(ctx context.Context) string {
	// This is ONLY metadata eligibility. The concrete parsed issuer must check
	// publication bytes/manifest/output before any candidate body is selected.
	return "((" + ordinaryNativeSourceCandidatePredicate(ctx) + `) OR (
EXISTS(SELECT 1 FROM task_pending_ops r
JOIN knowledges k ON k.id=embeddings.knowledge_id AND k.knowledge_base_id=embeddings.knowledge_base_id
WHERE r.tenant_id=k.tenant_id AND r.scope_id=k.id AND k.channel='feishu_personal' AND
((r.scope='personal_exact_receipt_v1' AND r.op='published' AND
 ((r.payload->>'vectors_db_manifest')::jsonb)->>embeddings.source_id=
 encode(sha256(convert_to((to_jsonb(embeddings)-'created_at'-'updated_at'-'id'-'rank_score')::text,'UTF8')),'hex')) OR
(r.scope='personal_index_receipt' AND r.op='verified' AND r.payload->>'payload_version'='1'
 AND r.payload->>'knowledge_id'=k.id AND r.payload->>'file_hash'=k.file_hash
 AND r.payload->>'attempt_id'=k.metadata::jsonb->>'feishu_mvp_attempt'
 AND r.payload->>'manifest_sha256'=k.metadata::jsonb->>'feishu_manifest_sha256'
 AND r.dedup_key='index-'||(r.payload->>'attempt_id')
 AND r.payload->>'pg_vector_rows_verified'='true' AND r.payload->>'bm25_document_readback'='true'))
 AND NOT EXISTS(SELECT 1 FROM task_pending_ops other WHERE other.scope_id=k.id
 AND other.scope IN ('personal_exact_receipt_v1','personal_index_receipt') AND other.id<>r.id))
))`
}
