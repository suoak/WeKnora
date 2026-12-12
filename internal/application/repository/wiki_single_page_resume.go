package repository

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// InspectWikiSinglePageRefreshResume validates an existing, unspent page plan.
// It creates no plan, operation, budget, claim or document lifecycle transition.
// The caller supplies a repeatable-read transaction and separately inspects the
// exact archived Redis delivery before using its native RunTask operation.
func InspectWikiSinglePageRefreshResume(ctx context.Context, db *gorm.DB, tenant uint64,
	kb, source, pageID, planID string,
) (*WikiSinglePageRefreshPreview, error) {
	tx := db.WithContext(ctx)
	if db.Name() != "postgres" || tenant == 0 || !WikiDocumentSelectionForKB(kb) {
		return nil, ErrWikiMCPUnverified
	}
	plan, err := readWikiSourceRecoveryPlan(tx, tenant, kb, planID, false)
	if err != nil {
		return nil, err
	}
	if plan.KnowledgeID != source || plan.MaxModelCalls != 1 || plan.PageRefresh == nil ||
		plan.PageRefresh.PageID != pageID || len(plan.RebuildKnownResults) != 0 {
		return nil, ErrWikiCheckpointConflict
	}
	if err := checkWikiMCPEpochCoverage(tx); err != nil {
		return nil, err
	}
	proof, err := wikiDependenciesSelected(tx, kb, nil, map[string]bool{source: true})
	if err != nil {
		return nil, err
	}
	if proof.Tenant != tenant || proof.EmptySources[source] || proof.Sources[source] != plan.SourceVersion {
		return nil, ErrWikiMCPInputsChanged
	}
	if err := singlePageRefreshEpochMatches(tx, proof, source, plan.PageRefresh.SourceEpoch); err != nil {
		return nil, err
	}
	page, err := singlePageRefreshIdentity(tx, tenant, kb, source, pageID)
	if err != nil {
		return nil, err
	}
	if page.Version != plan.PageRefresh.Version || page.Slug != plan.PageRefresh.Slug ||
		page.BodyDependencyETag() != plan.PageRefresh.BodyETag {
		return nil, ErrWikiPageConflict
	}
	var op types.TaskPendingOp
	if err := tx.Where("id=? AND tenant_id=? AND scope='knowledge_base' AND scope_id=? AND "+
		"task_type='wiki:ingest' AND op='ingest' AND dedup_key=? AND claimed_at IS NULL",
		plan.OperationID, tenant, kb, source).Take(&op).Error; err != nil {
		return nil, err
	}
	var identity struct {
		KnowledgeID        string `json:"knowledge_id"`
		Attempt            int    `json:"attempt"`
		DerivedRefreshOnly bool   `json:"derived_refresh_only"`
	}
	if json.Unmarshal(op.Payload, &identity) != nil || identity.KnowledgeID != source ||
		identity.Attempt != plan.Attempt || !identity.DerivedRefreshOnly {
		return nil, ErrWikiCheckpointConflict
	}
	var attempt int
	if err := tx.Table("knowledge_processing_spans").Select("COALESCE(MAX(attempt),0)").
		Where("knowledge_id=?", source).Scan(&attempt).Error; err != nil {
		return nil, err
	}
	if attempt > 0 && attempt != plan.Attempt {
		return nil, ErrWikiMCPInputsChanged
	}
	var operations, calls int64
	if err := tx.Table("task_pending_ops").Where("tenant_id=? AND scope_id=? AND "+
		"scope IN ('knowledge_base','wiki_skipped_ops') AND task_type='wiki:ingest' AND dedup_key=?",
		tenant, kb, source).Count(&operations).Error; err != nil {
		return nil, err
	}
	if operations != 1 {
		return nil, errors.New("page resume requires its sole existing source operation")
	}
	callsForPage := singlePageRefreshCalls(tx, tenant, kb, source, pageID, page.Slug)
	if err := rejectUnresolvedPageRefreshCalls(callsForPage); err != nil {
		return nil, err
	}
	if err := tx.Table("physical_model_calls").Where("tenant_id=? AND metadata->>'recovery_plan_id'=?",
		tenant, planID).Count(&calls).Error; err != nil {
		return nil, err
	}
	if calls != 0 {
		return nil, errors.New("page resume has physical-call records; replay refused")
	}
	epoch, err := singlePageRefreshEpoch(tx, tenant, kb, source)
	if err != nil {
		return nil, err
	}
	return &WikiSinglePageRefreshPreview{
		TenantID: tenant, KBID: kb, SourceID: source, SourceVersion: plan.SourceVersion,
		Attempt: plan.Attempt, Target: *plan.PageRefresh, NeedsModel: true, MaxModelCalls: 1, Plan: plan,
		Snapshot: wikiDigest([]any{"wiki-single-page-resume-v1", plan, op, epoch, wikiDigest(page)}),
	}, nil
}
