package repository

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/Tencent/WeKnora/internal/models/physicalcall"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const wikiSourceRecoveryScope = "wiki_source_recovery_plan"

// WikiSourceRecoveryPlan is immutable admission evidence. Updating ordinary
// source/task completion states is exclusively the normal worker's job.
type WikiSourceRecoveryPlan struct {
	PlanID              string                       `json:"plan_id"`
	KnowledgeID         string                       `json:"knowledge_id"`
	Attempt             int                          `json:"attempt"`
	OperationID         int64                        `json:"operation_id"`
	OperationDigest     string                       `json:"original_operation_digest,omitempty"`
	ReviewedSnapshot    string                       `json:"reviewed_snapshot,omitempty"`
	SourceVersion       string                       `json:"source_version"`
	MaxModelCalls       int                          `json:"max_model_calls"`
	RebuildKnownResults []string                     `json:"rebuild_known_results,omitempty"`
	PageRefresh         *WikiSinglePageRefreshTarget `json:"page_refresh,omitempty"`
	BoundedSource       *WikiBoundedSourceAudit      `json:"bounded_source_v1,omitempty"`
}

func readWikiSourceRecoveryPlan(tx *gorm.DB, tenant uint64, kb, id string, lock bool) (*WikiSourceRecoveryPlan, error) {
	decoded, err := hex.DecodeString(id)
	if err != nil || len(decoded) != 32 {
		return nil, ErrWikiCheckpointConflict
	}
	var row types.TaskPendingOp
	q := tx.Where(
		"tenant_id=? AND scope=? AND scope_id=? AND task_type='wiki:source_recovery' "+
			"AND dedup_key=? AND op='planned'",
		tenant,
		wikiSourceRecoveryScope,
		kb,
		id,
	)
	if lock {
		q = q.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	if err = q.Take(&row).Error; err != nil {
		return nil, err
	}
	var plan WikiSourceRecoveryPlan
	if json.Unmarshal(row.Payload, &plan) != nil || plan.PlanID != id || plan.KnowledgeID == "" ||
		plan.OperationID <= 0 || plan.MaxModelCalls < 0 || plan.MaxModelCalls > 16 || len(plan.SourceVersion) != 64 {
		return nil, ErrWikiCheckpointConflict
	}
	ids, err := CanonicalWikiKnownResultCalls(plan.RebuildKnownResults)
	if err != nil {
		return nil, ErrWikiCheckpointConflict
	}
	plan.RebuildKnownResults = ids
	return &plan, nil
}

// ActivateWikiSourceRecovery requires the exact original operation and the full
// server-verified current source version, before any model dispatch occurs.
func ActivateWikiSourceRecovery(
	ctx context.Context,
	repo interfaces.WikiPageRepository,
	id, source string,
	operation int64,
) (context.Context, error) {
	r, ok := repo.(*wikiPageRepository)
	proof, _ := ctx.Value(wikiGenerationProofKey{}).(*wikiGenerationProof)
	if !ok || proof == nil || source == "" {
		return ctx, ErrWikiCheckpointConflict
	}
	plan, err := readWikiSourceRecoveryPlan(r.db.WithContext(ctx), proof.Tenant, proof.KB, id, false)
	if err != nil {
		return ctx, err
	}
	if plan.KnowledgeID != source || plan.OperationID != operation || plan.SourceVersion != proof.Sources[source] {
		return ctx, ErrWikiMCPInputsChanged
	}
	var op types.TaskPendingOp
	if err = r.db.WithContext(ctx).Where("id=? AND tenant_id=? AND scope='knowledge_base' AND scope_id=? AND "+
		"task_type='wiki:ingest' AND op='ingest' AND dedup_key=?",
		operation, proof.Tenant, proof.KB, source).Take(&op).Error; err != nil {
		return ctx, err
	}
	var identity struct {
		KnowledgeID        string `json:"knowledge_id"`
		Attempt            int    `json:"attempt"`
		DerivedRefreshOnly bool   `json:"derived_refresh_only"`
	}
	if json.Unmarshal(op.Payload, &identity) != nil || identity.KnowledgeID != source ||
		identity.Attempt != plan.Attempt {
		return ctx, ErrWikiCheckpointConflict
	}
	var latest int
	if err = r.db.WithContext(ctx).Table("knowledge_processing_spans").Select("COALESCE(MAX(attempt),0)").
		Where("knowledge_id=?", source).Scan(&latest).Error; err != nil {
		return ctx, err
	}
	if latest > 0 && latest != plan.Attempt {
		return ctx, ErrWikiMCPInputsChanged
	}
	if plan.PageRefresh != nil {
		if !identity.DerivedRefreshOnly || plan.MaxModelCalls != 1 {
			return ctx, ErrWikiCheckpointConflict
		}
		if err := bindWikiSinglePageRefresh(ctx, r.db, proof, source, plan.PlanID, plan.PageRefresh); err != nil {
			return ctx, err
		}
		ctx = context.WithValue(ctx, wikiSinglePageRefreshKey{}, true)
	}
	return physicalcall.WithSourceRecovery(ctx, id, source, plan.SourceVersion), nil
}

func admitWikiRecoveryBudget(tx *gorm.DB, call physicalcall.Started) error {
	m := call.Metadata
	if m.RecoveryPlanID == "" {
		return nil
	}
	plan, err := readWikiSourceRecoveryPlan(tx, m.TenantID, m.KnowledgeBaseID, m.RecoveryPlanID, true)
	if err != nil {
		return err
	}
	if plan.KnowledgeID != m.RecoveryKnowledgeID || plan.SourceVersion != m.RecoverySourceVersion {
		return errors.New("source recovery plan identity mismatch")
	}
	if plan.BoundedSource != nil {
		grant, ok := tx.Statement.Context.Value(wikiBoundedSourceKey{}).(*wikiBoundedSourceGrant)
		if !ok || grant.Plan != plan.PlanID || grant.Tenant != m.TenantID || grant.KB != m.KnowledgeBaseID ||
			grant.Source != plan.KnowledgeID {
			return ErrWikiCheckpointConflict
		}
		if err := validateWikiBoundedSource(tx.Statement.Context, tx); err != nil {
			return err
		}
	}
	if target := plan.PageRefresh; target != nil && (m.WikiPageID != target.PageID ||
		m.WikiPageSlug != target.Slug || len(m.DocumentIDs) != 1 || m.DocumentIDs[0] != plan.KnowledgeID) {
		return errors.New("single-page budget cannot admit another page or model stage")
	}
	var used int64
	if err = tx.Table("physical_model_calls").Where("tenant_id=? AND metadata->>'recovery_plan_id'=?",
		m.TenantID, m.RecoveryPlanID).Count(&used).Error; err != nil {
		return err
	}
	// Each committed admission, including an unresolved call, consumes a slot.
	// The row lock and insert share this transaction across concurrent workers.
	if used >= int64(plan.MaxModelCalls) {
		return physicalcall.ErrRecoveryBudgetExhausted
	}
	if target := plan.PageRefresh; target != nil {
		return rejectUnresolvedPageRefreshCalls(singlePageRefreshCalls(tx, m.TenantID,
			m.KnowledgeBaseID, plan.KnowledgeID, target.PageID, target.Slug))
	}
	return nil
}
