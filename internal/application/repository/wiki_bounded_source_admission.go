package repository

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// WikiBoundedSourceFinalizeScope isolates convergence from ordinary KB work.
const WikiBoundedSourceFinalizeScope = "wiki_source_finalize"

// ErrWikiSourceReviewFence prevents a source review from resolving a whole KB.
var ErrWikiSourceReviewFence = errors.New("source review cannot resolve the full-KB processing block")

type (
	wikiBoundedSourceKey   struct{}
	wikiBoundedSourceGrant struct {
		Tenant           uint64
		KB, Source, Plan string
	}
)

// WikiSourceRecoveryOperationDigest excludes only the worker-owned lease.
// Original attempt, payload, retry budget and enqueue identity stay immutable.
func WikiSourceRecoveryOperationDigest(op types.TaskPendingOp) string {
	op.ClaimedAt = nil
	op.EnqueuedAt = op.EnqueuedAt.UTC()
	return wikiDigest(op)
}

// WikiBoundedSourceRecoveryActive only recognizes a server-loaded plan. Queue
// payloads cannot create this context capability.
func WikiBoundedSourceRecoveryActive(ctx context.Context) bool {
	_, ok := ctx.Value(wikiBoundedSourceKey{}).(*wikiBoundedSourceGrant)
	return ok
}

// WikiBoundedSourceRecoveryForKB checks the server capability's exact KB.
func WikiBoundedSourceRecoveryForKB(ctx context.Context, kb string) bool {
	g, ok := ctx.Value(wikiBoundedSourceKey{}).(*wikiBoundedSourceGrant)
	return ok && g.KB == kb
}

// WikiBoundedSourceBlockFence keeps unreviewed KB work quarantined even when
// approved source writes change the dependency fingerprint or the cooldown ends.
// Completed source plans retain this fence; they never certify the rest of a KB.
func WikiBoundedSourceBlockFence(ctx context.Context, repo interfaces.WikiPageRepository, kb string) (bool, error) {
	r, ok := repo.(*wikiPageRepository)
	if !ok || r.db.Name() != "postgres" {
		return false, nil
	}
	var row types.TaskPendingOp
	err := r.db.WithContext(ctx).
		Where("scope=? AND scope_id=? AND task_type='wiki:state'", wikiStateScope, kb).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return wikiBoundedSourceBlockFence(r.db.WithContext(ctx), &row)
}

func wikiBoundedSourceBlockFence(tx *gorm.DB, block *types.TaskPendingOp) (bool, error) {
	if tx.Name() != "postgres" || block.Op != "blocked" {
		return false, nil
	}
	var held bool
	err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM task_pending_ops
 WHERE tenant_id=? AND scope=? AND scope_id=? AND task_type='wiki:source_recovery'
 AND op IN ('planned','ingest_applied') AND payload->'bounded_source_v1'->>'scope'='source-v1'
 AND payload->'bounded_source_v1'->>'expected_block_operation_id'=?)`,
		block.TenantID, wikiSourceRecoveryScope, block.ScopeID, strconv.FormatInt(block.ID, 10)).Scan(&held).Error
	return held, err
}

// WikiBoundedSourceRecoveryCompleted recognizes only an observed natural
// completion, allowing duplicate deliveries to stop without taking new rights.
func WikiBoundedSourceRecoveryCompleted(ctx context.Context, repo interfaces.WikiPageRepository,
	tenant uint64, kb, source, id string,
) (bool, error) {
	r, ok := repo.(*wikiPageRepository)
	if !ok {
		return false, ErrWikiCheckpointUnavailable
	}
	var row types.TaskPendingOp
	err := r.db.WithContext(ctx).
		Where("tenant_id=? AND scope=? AND scope_id=? AND task_type='wiki:source_recovery' "+
			"AND dedup_key=? AND op='ingest_applied'",
			tenant, wikiSourceRecoveryScope, kb, id).
		Take(&row).
		Error
	if err == gorm.ErrRecordNotFound {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var plan WikiSourceRecoveryPlan
	if json.Unmarshal(row.Payload, &plan) != nil || plan.PlanID != id ||
		plan.BoundedSource == nil || plan.KnowledgeID != source ||
		plan.BoundedSource.TenantID != tenant ||
		plan.BoundedSource.KBID != kb ||
		plan.BoundedSource.SourceID != source {
		return false, ErrWikiCheckpointConflict
	}
	var done bool
	err = r.db.WithContext(types.WithLegacyKBAdminMetadata(ctx, kb)).Raw(`SELECT
 EXISTS(SELECT 1 FROM knowledges WHERE tenant_id=? AND knowledge_base_id=? AND id=? AND deleted_at IS NULL
 AND parse_status='completed' AND enable_status='enabled' AND pending_subtasks_count=0)
 AND NOT EXISTS(SELECT 1 FROM task_pending_ops WHERE id=?)
 AND NOT EXISTS(SELECT 1 FROM task_pending_ops WHERE tenant_id=? AND scope=? AND scope_id=?)
 AND EXISTS(SELECT 1 FROM task_pending_ops WHERE tenant_id=? AND scope='wiki_source_recovery_audit'
 AND scope_id=? AND payload->>'plan_id'=? AND payload->>'status'='ingest_applied')`,
		tenant, kb, source, plan.OperationID, tenant, WikiBoundedSourceFinalizeScope, id, tenant, kb, id).
		Scan(&done).Error
	if err != nil {
		return false, err
	}
	if !done {
		return false, ErrWikiCheckpointConflict
	}
	return true, nil
}

// BindWikiBoundedSourceRecovery preflights a persisted plan before the block
// guard. Legacy source plans return the original context and retain old rules.
func BindWikiBoundedSourceRecovery(ctx context.Context, repo interfaces.WikiPageRepository,
	tenant uint64, kb, source, id string,
) (context.Context, error) {
	r, ok := repo.(*wikiPageRepository)
	if !ok {
		return ctx, ErrWikiCheckpointUnavailable
	}
	plan, err := readWikiSourceRecoveryPlan(r.db.WithContext(ctx), tenant, kb, id, false)
	if err != nil {
		return ctx, err
	}
	if plan.BoundedSource == nil {
		return ctx, nil
	}
	grant := &wikiBoundedSourceGrant{Tenant: tenant, KB: kb, Source: source, Plan: id}
	bound := context.WithValue(ctx, wikiBoundedSourceKey{}, grant)
	if err := validateWikiBoundedSource(bound, r.db.WithContext(bound)); err != nil {
		return ctx, err
	}
	return bound, nil
}

func validateWikiBoundedSource(ctx context.Context, tx *gorm.DB) error {
	g, ok := ctx.Value(wikiBoundedSourceKey{}).(*wikiBoundedSourceGrant)
	if !ok {
		return nil
	}
	if !types.AssetLifecycleGuardsEnabled(tx) {
		return ErrWikiMCPUnverified
	}
	if err := rejectWikiBoundedSourceHolds(tx, g.Tenant, g.KB, g.Source); err != nil {
		return err
	}
	plan, err := readWikiSourceRecoveryPlan(tx, g.Tenant, g.KB, g.Plan, false)
	if err != nil {
		return err
	}
	a := plan.BoundedSource
	if a == nil || a.Scope != "source-v1" || a.TenantID != g.Tenant || a.KBID != g.KB ||
		a.SourceID != g.Source || plan.KnowledgeID != g.Source || plan.SourceVersion != a.SourceVersion ||
		plan.PageRefresh != nil || a.SourceEpoch == "" || len(a.ManifestDigest) != 64 ||
		len(plan.ReviewedSnapshot) != 64 || a.BlockRowID <= 0 {
		return ErrWikiCheckpointConflict
	}
	var blockRow types.TaskPendingOp
	if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).
		Where("tenant_id=? AND scope=? AND scope_id=? AND task_type='wiki:state'",
			g.Tenant, wikiStateScope, g.KB).
		Take(&blockRow).
		Error; err != nil {
		return err
	}
	var block WikiProcessingBlock
	if blockRow.ID != a.BlockRowID || json.Unmarshal(blockRow.Payload, &block) != nil ||
		(block.Reason != "verified_regeneration_required" && block.Reason != "source_verification_required") ||
		wikiDigest(&block) != a.BlockDigest {
		return ErrWikiMCPInputsChanged
	}
	if len(a.SourceVersions) == 0 || len(a.SourceVersions) > 2048 || a.SourceVersions[g.Source] != a.SourceVersion ||
		a.SourceEpochs[g.Source] != a.SourceEpoch {
		return ErrWikiCheckpointConflict
	}
	if len(a.SourceAttempts) != len(a.SourceVersions) || len(a.SourceSpanFence) != len(a.SourceVersions) {
		return ErrWikiCheckpointConflict
	}
	sourceAttempt, ok := a.SourceAttempts[g.Source]
	if !ok || (sourceAttempt != 0 && sourceAttempt != plan.Attempt) {
		return ErrWikiCheckpointConflict
	}
	ids := map[string]bool{}
	for id := range a.SourceVersions {
		ids[id] = true
	}
	_, proof, err := selectWikiInputsWithin(tx, g.KB, g.Tenant, true, ids)
	if err != nil {
		return err
	}
	for id, version := range a.SourceVersions {
		epoch, err := singlePageRefreshEpoch(tx, g.Tenant, g.KB, id)
		if err != nil {
			return err
		}
		if proof.Tenant != g.Tenant || proof.Sources[id] != version || epoch != a.SourceEpochs[id] {
			return ErrWikiMCPInputsChanged
		}
		attempt, spanFence, err := wikiBoundedAttemptFence(tx, g.Tenant, g.KB, id)
		if err != nil {
			return err
		}
		if a.SourceAttempts[id] != attempt || a.SourceSpanFence[id] != spanFence {
			return ErrWikiMCPInputsChanged
		}
	}
	var op types.TaskPendingOp
	if err := tx.Where("id=? AND tenant_id=? AND scope='knowledge_base' AND scope_id=? "+
		"AND task_type='wiki:ingest' AND op='ingest' AND dedup_key=?",
		plan.OperationID, g.Tenant, g.KB, g.Source).
		Take(&op).
		Error; err != nil {
		return err
	}
	var payload struct {
		KnowledgeID string `json:"knowledge_id"`
		Attempt     int    `json:"attempt"`
		Op          string `json:"op"`
	}
	if plan.OperationDigest == "" || WikiSourceRecoveryOperationDigest(op) != plan.OperationDigest {
		return ErrWikiCheckpointConflict
	}
	if json.Unmarshal(op.Payload, &payload) != nil || payload.KnowledgeID != g.Source ||
		payload.Attempt != plan.Attempt ||
		payload.Op != "ingest" {
		return ErrWikiCheckpointConflict
	}
	if op.ClaimedAt != nil {
		// Only the existing claim owner can keep using a plan after admission.
		owner, exists := types.WikiClaimOwnerFromContext(ctx)
		if !exists || owner.TenantID != g.Tenant || owner.KBID != g.KB ||
			!owner.Claims[op.ID].Equal(*op.ClaimedAt) {
			return ErrWikiCheckpointConflict
		}
	}
	return nil
}

// SettleWikiBoundedSourceFinalize consumes only this plan's unclaimed finalize
// rows while rechecking the original ingest claim. It never relaxes the generic
// ingest claim predicate or grants authority to other pending rows.
func SettleWikiBoundedSourceFinalize(ctx context.Context, repo interfaces.WikiPageRepository, ids []int64) error {
	r, ok := repo.(*wikiPageRepository)
	g, bound := ctx.Value(wikiBoundedSourceKey{}).(*wikiBoundedSourceGrant)
	owner, owned := types.WikiClaimOwnerFromContext(ctx)
	if !ok || !bound || !owned || owner.TenantID != g.Tenant || owner.KBID != g.KB ||
		len(ids) == 0 || len(ids) > wikiSourceAuditPageLimit {
		return ErrWikiCheckpointConflict
	}
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := checkWikiBacklinkRetirements(ctx, tx); err != nil {
			return err
		}
		var anchor struct{ ID string }
		if err := tx.Table("knowledge_bases").Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").
			Where("tenant_id=? AND id=? AND deleted_at IS NULL", g.Tenant, g.KB).Take(&anchor).Error; err != nil {
			return err
		}
		if err := validateWikiBoundedSource(ctx, tx); err != nil {
			return err
		}
		plan, err := readWikiSourceRecoveryPlan(tx, g.Tenant, g.KB, g.Plan, false)
		if err != nil {
			return err
		}
		stamp, exists := owner.Claims[plan.OperationID]
		if !exists {
			return types.ErrWikiClaimChanged
		}
		var op types.TaskPendingOp
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id=? AND claimed_at=?", plan.OperationID, stamp).
			Take(&op).
			Error; err != nil {
			return err
		}
		result := tx.Where("tenant_id=? AND scope=? AND scope_id=? AND task_type='wiki:finalize' "+
			"AND claimed_at IS NULL AND id IN ?",
			g.Tenant, WikiBoundedSourceFinalizeScope, g.Plan, ids).
			Delete(&types.TaskPendingOp{})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != int64(len(ids)) {
			return types.ErrWikiClaimChanged
		}
		return nil
	})
}

func rejectWikiBoundedSourceHolds(tx *gorm.DB, tenant uint64, kb, source string) error {
	var held bool
	if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM knowledge_asset_wiki_holds h
 WHERE h.tenant_id=? AND (h.knowledge_id=? OR EXISTS(SELECT 1 FROM wiki_pages p
 WHERE p.tenant_id=h.tenant_id AND p.knowledge_base_id=? AND p.id=h.page_id AND p.deleted_at IS NULL
 AND EXISTS(SELECT 1 FROM jsonb_array_elements_text(CASE WHEN jsonb_typeof(p.source_refs::jsonb)='array'
 THEN p.source_refs::jsonb ELSE '[]'::jsonb END) ref WHERE split_part(ref,'|',1)=?))))`,
		tenant, source, kb, source).Scan(&held).Error; err != nil {
		return err
	}
	if held {
		return types.ErrAssetNotVisible
	}
	return nil
}

// EnqueueWikiBoundedSourceFinalize owns a separate durable lane. Ordinary
// finalize cannot consume it, and an aborted ingest retries with its original
// claim/attempt and cumulative model budget.
func EnqueueWikiBoundedSourceFinalize(
	ctx context.Context,
	repo interfaces.WikiPageRepository,
	rows []*types.TaskPendingOp,
) error {
	r, ok := repo.(*wikiPageRepository)
	g, bound := ctx.Value(wikiBoundedSourceKey{}).(*wikiBoundedSourceGrant)
	if !ok || !bound || len(rows) > wikiSourceAuditPageLimit {
		return ErrWikiCheckpointConflict
	}
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var anchor struct{ ID string }
		if err := tx.Table("knowledge_bases").Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").
			Where("tenant_id=? AND id=? AND deleted_at IS NULL", g.Tenant, g.KB).Take(&anchor).Error; err != nil {
			return err
		}
		if err := validateWikiBoundedSource(ctx, tx); err != nil {
			return err
		}
		for _, row := range rows {
			if row.TenantID != g.Tenant {
				return ErrWikiCheckpointConflict
			}
			row.Scope, row.ScopeID = WikiBoundedSourceFinalizeScope, g.Plan
			// Slug/change rows become stable per-plan identities, including
			// changes which use an empty ordinary dedup key.
			row.DedupKey = wikiDigest([]any{row.Op, json.RawMessage(row.Payload)})
			var count int64
			if err := tx.Model(&types.TaskPendingOp{}).
				Where("tenant_id=? AND task_type=? AND scope=? AND scope_id=? AND dedup_key=?",
					g.Tenant, row.TaskType, row.Scope, row.ScopeID, row.DedupKey).
				Count(&count).
				Error; err != nil {
				return err
			}
			if count == 0 {
				if err := tx.Create(row).Error; err != nil {
					return err
				}
			}
		}
		return nil
	})
}
