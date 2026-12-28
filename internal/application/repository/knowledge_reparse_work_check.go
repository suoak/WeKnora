package repository

import (
	"context"
	"encoding/json"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
)

// GetKnowledgeReparseIdentity resolves the persisted owner for the KB guard.
// A shared KB may have a different tenant from the authenticated caller.
func (r *knowledgeRepository) GetKnowledgeReparseIdentity(
	ctx context.Context, id string,
) (*types.Knowledge, error) {
	var rows []types.Knowledge
	if err := r.db.WithContext(ctx).Table("knowledges").Select("id,tenant_id,knowledge_base_id").
		Where("id=? AND deleted_at IS NULL", id).Limit(1).Scan(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) != 1 {
		return nil, ErrKnowledgeNotFound
	}
	if err := types.CheckLegacySourceRead(r.db.WithContext(ctx), id, rows[0].KnowledgeBaseID); err != nil {
		return nil, err
	}
	rows[0].MetadataOnly = true
	return &rows[0], nil
}

// GetKnowledgeReparseMetadata never selects source/body, summaries or profiles.
// This is a projection for the already scoped check, not a content read grant.
func (r *knowledgeRepository) GetKnowledgeReparseMetadata(
	ctx context.Context, tenant uint64, id string,
) (*types.Knowledge, error) {
	var rows []struct {
		types.Knowledge
		Transfer *string
	}
	err := r.db.WithContext(ctx).Table("knowledges").
		Select("id,tenant_id,knowledge_base_id,type,channel,parse_status,pending_subtasks_count,file_path,"+
			"CAST(metadata->'_knowledge_transfer' AS TEXT) AS transfer").
		Where("id=? AND tenant_id=? AND deleted_at IS NULL", id, tenant).Limit(1).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	if len(rows) != 1 {
		return nil, ErrKnowledgeNotFound
	}
	// Scan bypasses Knowledge.AfterFind. Preserve its lifecycle, private and source checks.
	if err := types.CheckLegacySourceRead(r.db.WithContext(ctx), id, rows[0].KnowledgeBaseID); err != nil {
		return nil, err
	}
	row := &rows[0].Knowledge
	if rows[0].Transfer != nil {
		metadata, err := json.Marshal(map[string]json.RawMessage{
			types.KnowledgeTransferMetadataKey: json.RawMessage(*rows[0].Transfer),
		})
		if err != nil {
			return nil, err
		}
		row.Metadata = metadata
	}
	row.MetadataOnly = true
	return row, nil
}

// CheckReparseWork performs SELECTs only: no locks, Prepare, queue/storage IO,
// schema probing, or outcome reconciliation. Independent observations may race;
// even all not_observed/quiescent values do not authorize a POST.
func (r *knowledgeRepository) CheckReparseWork(
	ctx context.Context, expected *types.Knowledge,
) (*types.ReparseWorkCheck, error) {
	out := &types.ReparseWorkCheck{Normal: "unknown", Source: "unknown", Generation: "unknown", Settlement: "unknown"}
	if expected == nil || expected.ID == "" || expected.TenantID == 0 {
		return out, types.ErrReparseCleanupReview
	}
	var kb types.KnowledgeBase
	if err := r.db.WithContext(ctx).Select("id,tenant_id").
		Where("id=? AND tenant_id=?", expected.KnowledgeBaseID, expected.TenantID).Take(&kb).Error; err != nil {
		return out, types.ErrReparseCleanupReview
	}
	if err := access.RequireKBWrite(ctx, &kb); err != nil {
		return out, types.ErrReparseCleanupReview
	}
	k, err := r.GetKnowledgeReparseMetadata(ctx, kb.TenantID, expected.ID)
	if err != nil || k == nil || k.KnowledgeBaseID != kb.ID {
		return out, types.ErrReparseCleanupReview
	}
	if err := access.RejectMovingKnowledge(k); err != nil {
		return out, types.ErrReparseCleanupReview
	}
	protocol, err := r.LoadPersonalReparseMetadata(ctx, k.ID)
	if err != nil || protocol == nil || protocol.ID != "" {
		return out, types.ErrReparseCleanupReview
	}
	// Bound all samples. Truncation is unknown, never evidence of absence.
	var spans []types.KnowledgeProcessingSpan
	if err := r.db.WithContext(ctx).Model(&types.KnowledgeProcessingSpan{}).
		Select("attempt,kind,parent_span_id,status").Where("knowledge_id=?", k.ID).
		Order("id").Limit(257).Find(&spans).Error; err == nil && len(spans) <= 256 {
		out.Generation = reparseObservedGeneration(spans)
		attempt := 0
		for _, span := range spans {
			if span.Attempt > attempt {
				attempt = span.Attempt
			}
		}
		out.Normal = r.observeReparseOriginals(ctx, k, attempt)
	}
	var blocks []struct{ Op, Reason string }
	if err := r.db.WithContext(ctx).Table("task_pending_ops").Select("op,payload->>'reason' AS reason").
		Where("tenant_id=? AND scope_id=? AND scope=? AND task_type=?",
			kb.TenantID, kb.ID, wikiStateScope, "wiki:state").
		Limit(2).Scan(&blocks).Error; err == nil {
		if len(blocks) == 0 {
			out.Source = "not_observed"
		} else if len(blocks) == 1 && blocks[0].Op == "blocked" {
			switch blocks[0].Reason {
			case "source_verification_required", "verified_regeneration_required":
				out.Source = "blocked"
			default:
				out.Source = "review"
			}
		}
	}
	// Only state columns, never frozen document/task payloads or identifiers.
	var receipts []struct{ State, DispatchState, ExecutionState string }
	if err := r.db.WithContext(ctx).Model(&types.KnowledgeReparseCleanup{}).
		Select("CASE WHEN knowledge_base_id=? THEN state ELSE '' END AS state,dispatch_state,execution_state", kb.ID).
		Where("tenant_id=? AND knowledge_id=?", kb.TenantID, k.ID).
		Limit(2).Scan(&receipts).Error; err == nil {
		if len(receipts) == 0 {
			out.Settlement = "not_observed"
		} else if len(receipts) == 1 {
			out.Settlement = reparseObservedSettlement(
				receipts[0].State, receipts[0].DispatchState, receipts[0].ExecutionState,
			)
		}
	}
	return out, nil
}

// Prepare decodes with encoding/json, which folds field names. Exact SQL
// extraction alone can hide a second reference under a differently cased
// key. Return only an ambiguity bit, never the unfiltered task payload.
// U+212A is the non-ASCII simple fold of K in knowledge_id.
func (r *knowledgeRepository) observeReparseOriginals(
	ctx context.Context, k *types.Knowledge, attempt int,
) string {
	const columns = `tenant_id,task_type,scope,scope_id,dedup_key,op,claimed_at,fail_count,
'{"knowledge_id":' || COALESCE(CAST(payload->'knowledge_id' AS TEXT),'null') ||
',"attempt":' || COALESCE(CAST(payload->'attempt' AS TEXT),'null') ||
',"op":' || COALESCE(CAST(payload->'op' AS TEXT),'null') || '}' AS projected`
	var ambiguous, invalid string
	switch r.db.Name() {
	case "postgres":
		ambiguous = `EXISTS (
SELECT 1 FROM jsonb_object_keys(payload) AS keys(field)
WHERE lower(replace(field, 'K', 'k') COLLATE "C") IN ('knowledge_id','attempt','op','language')
AND field NOT IN ('knowledge_id','attempt','op','language'))`
		invalid = `((dedup_key = ? OR payload->>'knowledge_id' = ?) AND (
EXISTS (SELECT 1 FROM jsonb_object_keys(payload) AS keys(field)
WHERE lower(replace(field, 'K', 'k') COLLATE "C") IN (` + `'derived_refresh_only','doc_title','doc_summary',` +
			`'page_slugs','folder_ids'))
OR COALESCE(jsonb_typeof(payload->'language'), '') NOT IN ('', 'string')
OR COALESCE(jsonb_typeof(payload->'knowledge_id'), '') NOT IN ('', 'string')
OR COALESCE(jsonb_typeof(payload->'attempt'), '') NOT IN ('', 'number')
OR COALESCE(jsonb_typeof(payload->'op'), '') NOT IN ('', 'string')
))`
	case "sqlite":
		// SQLite also permits duplicate keys and escaped spellings whose
		// decoded names are not necessarily found by exact path lookup.
		ambiguous = `EXISTS (
SELECT 1 FROM json_each(payload)
WHERE lower(replace(key, 'K', 'k')) IN ('knowledge_id','attempt','op','language')
GROUP BY key
HAVING key NOT IN ('knowledge_id','attempt','op','language') OR count(*) <> 1
OR json_type(payload, '$.' || key) IS NULL)`
		invalid = `((dedup_key = ? OR payload->>'knowledge_id' = ?) AND (
EXISTS (SELECT 1 FROM json_each(payload)
WHERE lower(replace(key, 'K', 'k')) IN ('derived_refresh_only','doc_title','doc_summary','page_slugs','folder_ids'))
OR EXISTS (SELECT 1 FROM json_each(payload) GROUP BY key HAVING count(*) <> 1)
OR COALESCE(json_type(payload, '$.language'), '') NOT IN ('', 'text')
OR COALESCE(json_type(payload, '$.knowledge_id'), '') NOT IN ('', 'text')
OR COALESCE(json_type(payload, '$.attempt'), '') NOT IN ('', 'integer')
OR COALESCE(json_type(payload, '$.op'), '') NOT IN ('', 'text')
))`
	default:
		return "unknown"
	}
	var observed []struct {
		types.TaskPendingOp
		Projected string
		Ambiguous bool
		Invalid   bool
	}
	query := columns + ", " + ambiguous + " AS ambiguous, " + invalid + " AS invalid"
	args := []any{k.ID, k.ID}
	if r.db.Name() != "postgres" && r.db.Name() != "sqlite" {
		return "unknown"
	}
	err := r.db.WithContext(ctx).Model(&types.TaskPendingOp{}).
		Select(query, args...).
		Where("scope_id=?", k.KnowledgeBaseID).Order("id").Limit(257).Scan(&observed).Error
	if err != nil || len(observed) > 256 {
		return "unknown"
	}
	rows := make([]types.TaskPendingOp, len(observed))
	for i, sample := range observed {
		if sample.Ambiguous || sample.Invalid {
			return "review"
		}
		rows[i] = sample.TaskPendingOp
		rows[i].Payload = json.RawMessage(sample.Projected)
	}
	return reparseObservedOriginals(k, attempt, rows)
}

func reparseObservedSettlement(state, dispatch, execution string) string {
	switch state {
	case "prepared", "external_started", "external_done", "review", "accounted":
	default:
		return "unknown"
	}
	switch dispatch {
	case "not_ready", "ready", "sending", "unknown", "queued", "received":
	default:
		return "unknown"
	}
	switch execution {
	case "unclaimed", "claimed", "parent_done", "review":
	default:
		return "unknown"
	}
	if state == "external_started" || state == "review" || dispatch == "sending" || dispatch == "unknown" ||
		execution == "review" {
		return "uncertain"
	}
	return "retained"
}

func reparseObservedGeneration(spans []types.KnowledgeProcessingSpan) string {
	attempt := 0
	for _, span := range spans {
		if span.Attempt > attempt {
			attempt = span.Attempt
		}
	}
	if attempt <= 0 {
		return "unknown"
	}
	for _, span := range spans {
		if span.Attempt == attempt &&
			(span.Status == types.SpanStatusPending || span.Status == types.SpanStatusRunning) {
			return "active"
		}
	}
	if reparseGenerationRows(spans, attempt) != nil {
		return "review"
	}
	return "quiescent"
}

func reparseObservedOriginals(k *types.Knowledge, attempt int, rows []types.TaskPendingOp) string {
	if attempt <= 0 {
		return "unknown"
	}
	count := 0
	failed, review := false, false
	for _, row := range rows {
		var payload struct {
			KnowledgeID string `json:"knowledge_id"`
		}
		_ = json.Unmarshal(row.Payload, &payload)
		if row.DedupKey != k.ID && payload.KnowledgeID != k.ID {
			if (row.TaskType == types.TypeWikiIngest && row.Scope == types.TaskScopeKnowledgeBase &&
				row.DedupKey != "") ||
				payload.KnowledgeID != "" {
				continue
			}
			review = true
			continue
		}
		count++
		// Observe fail only for the exact original normal operation identity.
		identity, valid := decodeReparseOriginalIdentity(row.Payload)
		if !valid || !reparseOriginalMatches(k, attempt, row, identity) {
			review = true
		} else if row.FailCount < 0 || row.FailCount > types.WikiMaxFailRetries {
			review = true
		} else if row.FailCount != 0 {
			failed = true
		}
	}
	if failed {
		return "fail_nonzero"
	}
	if review || count > 1 || k.PendingSubtasksCount != count {
		return "review"
	}
	if count == 0 {
		return "not_observed"
	}
	return "fail_zero"
}
