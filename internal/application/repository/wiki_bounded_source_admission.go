package repository

import (
	"context"
	"encoding/json"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const WikiBoundedSourceFinalizeScope = "wiki_source_finalize"

type wikiBoundedSourceKey struct{}
type wikiBoundedSourceGrant struct {
	Tenant           uint64
	KB, Source, Plan string
}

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
	if err := validateWikiBoundedSource(r.db.WithContext(bound), bound); err != nil {
		return ctx, err
	}
	return bound, nil
}

func validateWikiBoundedSource(tx *gorm.DB, ctx context.Context) error {
	g, ok := ctx.Value(wikiBoundedSourceKey{}).(*wikiBoundedSourceGrant)
	if !ok {
		return nil
	}
	plan, err := readWikiSourceRecoveryPlan(tx, g.Tenant, g.KB, g.Plan, false)
	if err != nil {
		return err
	}
	a := plan.BoundedSource
	if a == nil || a.Scope != "source-v1" || a.TenantID != g.Tenant || a.KBID != g.KB ||
		a.SourceID != g.Source || plan.KnowledgeID != g.Source || plan.SourceVersion != a.SourceVersion ||
		plan.PageRefresh != nil || a.SourceEpoch == "" {
		return ErrWikiCheckpointConflict
	}
	var blockRow types.TaskPendingOp
	if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).Where("tenant_id=? AND scope=? AND scope_id=? AND task_type='wiki:state'",
		g.Tenant, wikiStateScope, g.KB).Take(&blockRow).Error; err != nil {
		return err
	}
	var block WikiProcessingBlock
	if json.Unmarshal(blockRow.Payload, &block) != nil || (block.Reason != "verified_regeneration_required" && block.Reason != "source_verification_required") ||
		wikiDigest(&block) != a.BlockDigest {
		return ErrWikiMCPInputsChanged
	}
	_, proof, err := selectWikiInputsWithin(tx, g.KB, g.Tenant, true, map[string]bool{g.Source: true})
	if err != nil {
		return err
	}
	if proof.Tenant != g.Tenant || proof.Sources[g.Source] != a.SourceVersion || proof.Epochs[g.Source] != a.SourceEpoch {
		return ErrWikiMCPInputsChanged
	}
	var op types.TaskPendingOp
	if err := tx.Where("id=? AND tenant_id=? AND scope='knowledge_base' AND scope_id=? AND task_type='wiki:ingest' AND op='ingest' AND dedup_key=?",
		plan.OperationID, g.Tenant, g.KB, g.Source).Take(&op).Error; err != nil {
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
	if json.Unmarshal(op.Payload, &payload) != nil || payload.KnowledgeID != g.Source || payload.Attempt != plan.Attempt || payload.Op != "ingest" {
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

// EnqueueWikiBoundedSourceFinalize owns a separate durable lane. Ordinary
// finalize cannot consume it, and an aborted ingest retries with its original
// claim/attempt and cumulative model budget.
func EnqueueWikiBoundedSourceFinalize(ctx context.Context, repo interfaces.WikiPageRepository, rows []*types.TaskPendingOp) error {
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
		if err := validateWikiBoundedSource(tx, ctx); err != nil {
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
			if err := tx.Model(&types.TaskPendingOp{}).Where("tenant_id=? AND task_type=? AND scope=? AND scope_id=? AND dedup_key=?",
				g.Tenant, row.TaskType, row.Scope, row.ScopeID, row.DedupKey).Count(&count).Error; err != nil {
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
