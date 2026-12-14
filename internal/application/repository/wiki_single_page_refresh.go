package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// WikiSinglePageRefreshTarget is identity/CAS metadata, never the historical body.
// It requests a new contribution from current sources, not a historical signature.
type WikiSinglePageRefreshTarget struct {
	PageID      string `json:"page_id"`
	Slug        string `json:"slug"`
	Version     int    `json:"version"`
	BodyETag    string `json:"body_etag"`
	SourceEpoch string `json:"source_epoch"`
}

type wikiSinglePageRefreshKey struct{}

// WikiSinglePageRefreshActive marks only a server-activated immutable page plan.
func WikiSinglePageRefreshActive(ctx context.Context) bool {
	active, _ := ctx.Value(wikiSinglePageRefreshKey{}).(bool)
	return active
}

// WikiSinglePageRefreshPreview contains scoped admission metadata without historical page bodies.
type WikiSinglePageRefreshPreview struct {
	TenantID      uint64                      `json:"tenant_id"`
	KBID          string                      `json:"knowledge_base_id"`
	SourceID      string                      `json:"source_id"`
	SourceVersion string                      `json:"source_version"`
	Attempt       int                         `json:"attempt"`
	Target        WikiSinglePageRefreshTarget `json:"target"`
	Snapshot      string                      `json:"snapshot"`
	NeedsModel    bool                        `json:"needs_model_call"`
	MaxModelCalls int                         `json:"max_model_calls"`
	PriorCalls    int64                       `json:"prior_physical_calls"`
	Plan          *WikiSourceRecoveryPlan     `json:"plan,omitempty"`
}

func singlePageRefreshCalls(tx *gorm.DB, tenant uint64, kb, source, page, slug string) *gorm.DB {
	return tx.Table("physical_model_calls").Where("tenant_id=? AND metadata->>'knowledge_base_id'=? AND "+
		"(jsonb_exists(metadata->'document_ids',?) OR metadata->>'wiki_page_id'=? OR "+
		"metadata->>'wiki_page_slug'=?)", tenant, kb, source, page, slug)
}

func rejectUnresolvedPageRefreshCalls(q *gorm.DB) error {
	var unresolved int64
	if err := q.Session(&gorm.Session{}).Where("NOT ((outcome='http_success' AND body_complete=true " +
		"AND response_received_at IS NOT NULL) OR (" + physicalRetrySafeSQL + "))").
		Count(&unresolved).Error; err != nil {
		return err
	}
	if unresolved != 0 {
		return errors.New("source or page has unresolved physical calls; original evidence retained")
	}
	return nil
}

func singlePageRefreshIdentity(tx *gorm.DB, tenant uint64, kb, source, pageID string) (*types.WikiPage, error) {
	var sourceRow struct {
		ParseStatus          string
		PendingSubtasksCount int
	}
	if err := tx.Table("knowledges").Select("parse_status,pending_subtasks_count").
		Where("id=? AND tenant_id=? AND knowledge_base_id=? AND deleted_at IS NULL", source, tenant, kb).
		Take(&sourceRow).Error; err != nil {
		return nil, err
	}
	if sourceRow.ParseStatus != "completed" || sourceRow.PendingSubtasksCount != 0 {
		return nil, errors.New("single-page refresh requires a completed source with no parse slot")
	}
	var page types.WikiPage
	// Private admission evidence: this unsigned historical row must stay hidden
	// from generation reads. Read its exact identity for plan/CAS validation;
	// the caller proves the current source independently before admitting work.
	if err := tx.Raw(`SELECT * FROM wiki_pages
WHERE id=? AND tenant_id=? AND knowledge_base_id=? AND deleted_at IS NULL`, pageID, tenant, kb).
		Scan(&page).Error; err != nil {
		return nil, err
	}
	if page.ID == "" {
		return nil, gorm.ErrRecordNotFound
	}
	refs := page.SourceKnowledgeIDs()
	var metadata map[string]json.RawMessage
	if len(page.PageMetadata) > 0 && json.Unmarshal(page.PageMetadata, &metadata) != nil {
		return nil, errors.New("page metadata is invalid")
	}
	if page.Status != types.WikiPageStatusPublished || page.PageType == types.WikiPageTypeIndex ||
		page.LastEditSource != types.WikiEditSourcePipeline || page.LastEditorID != "" ||
		len(refs) != 1 || refs[0] != source || len(metadata) != 0 {
		return nil, errors.New("page is not an unchanged single-source pipeline publication")
	}
	var seal WikiMCPProvenance
	err := tx.Where("page_id=? AND tenant_id=? AND knowledge_base_id=?", pageID, tenant, kb).Take(&seal).Error
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		if err != nil {
			return nil, err
		}
		return nil, errors.New("page has provenance; use its ordinary verification or refresh path")
	}
	return &page, nil
}

// PrepareWikiSinglePageRefresh uses the existing durable claim and paid-call cap.
// A supplemental operation owns no document parse slot. Missing old provenance
// cannot become model input; the old row survives until the existing revision CAS.
func PrepareWikiSinglePageRefresh(ctx context.Context, db *gorm.DB, tenant uint64,
	kb, source, pageID string, callBudget int, expected string, apply bool,
) (*WikiSinglePageRefreshPreview, error) {
	if db.Name() != "postgres" || tenant == 0 || kb == "" || source == "" || pageID == "" ||
		!WikiDocumentSelectionForKB(kb) || callBudget < 0 || callBudget > 1 ||
		apply && (expected == "" || callBudget != 1) {
		return nil, errors.New("exact page/source scope required; a fresh page needs exactly one model admission")
	}
	var out *WikiSinglePageRefreshPreview
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if apply {
			var anchor struct{ ID string }
			if err := tx.Table("knowledge_bases").Clauses(clause.Locking{Strength: "UPDATE"}).
				Where("id=? AND tenant_id=? AND deleted_at IS NULL", kb, tenant).Take(&anchor).Error; err != nil {
				return err
			}
		}
		if err := checkWikiMCPEpochCoverage(tx); err != nil {
			return err
		}
		proof, err := wikiDependenciesSelected(tx, kb, nil, map[string]bool{source: true})
		if err != nil || proof == nil || proof.Tenant != tenant || proof.EmptySources[source] {
			if err != nil {
				return err
			}
			return ErrWikiMCPUnverified
		}
		page, err := singlePageRefreshIdentity(tx, tenant, kb, source, pageID)
		if err != nil {
			return err
		}
		var operations int64
		if err := tx.Table("task_pending_ops").Where("tenant_id=? AND scope_id=? AND "+
			"scope IN ('knowledge_base','wiki_skipped_ops') AND task_type='wiki:ingest' AND dedup_key=?",
			tenant, kb, source).Count(&operations).Error; err != nil {
			return err
		}
		if operations != 0 {
			return errors.New("source has existing work; do not supersede or restart it")
		}
		var calls []struct {
			PhysicalCallID, Outcome string
			ResponseReceivedAt      *time.Time
		}
		q := singlePageRefreshCalls(tx, tenant, kb, source, page.ID, page.Slug)
		if err := rejectUnresolvedPageRefreshCalls(q); err != nil {
			return err
		}
		if err := q.Select("physical_call_id,outcome,response_received_at").Order("physical_call_id").
			Limit(4097).Find(&calls).Error; err != nil {
			return err
		}
		if len(calls) > 4096 {
			return errors.New("single-page physical-call bound exceeded")
		}
		out = &WikiSinglePageRefreshPreview{
			TenantID: tenant, KBID: kb, SourceID: source, SourceVersion: proof.Sources[source],
			NeedsModel: true, MaxModelCalls: callBudget, PriorCalls: int64(len(calls)),
			Target: WikiSinglePageRefreshTarget{
				PageID: page.ID, Slug: page.Slug, Version: page.Version, BodyETag: page.BodyDependencyETag(),
				SourceEpoch: proof.Epochs[source],
			},
		}
		if err := tx.Table("knowledge_processing_spans").Select("COALESCE(MAX(attempt),0)").
			Where("knowledge_id=?", source).Scan(&out.Attempt).Error; err != nil {
			return err
		}
		epoch, err := singlePageRefreshEpoch(tx, tenant, kb, source)
		if err != nil {
			return err
		}
		out.Target.SourceEpoch = epoch
		out.Snapshot = wikiDigest([]any{
			"wiki-single-page-refresh-v1", tenant, kb, source, proof.Sources, proof.Epochs,
			wikiDigest(page), out.Attempt, calls, callBudget,
		})
		if !apply {
			return nil
		}
		if expected != out.Snapshot {
			return errors.New("page refresh snapshot changed; preview again")
		}
		var previous int64
		if err := tx.Table("task_pending_ops").Where("tenant_id=? AND scope=? AND scope_id=? AND dedup_key=?",
			tenant, wikiSourceRecoveryScope, kb, out.Snapshot).Count(&previous).Error; err != nil {
			return err
		}
		if previous != 0 {
			return errors.New("page refresh already admitted; inspect its original task")
		}
		raw, _ := json.Marshal(map[string]any{
			"op": "ingest", "knowledge_id": source, "attempt": out.Attempt,
			"derived_refresh_only": true, "language": "zh-CN",
		})
		op := types.TaskPendingOp{
			TenantID: tenant, TaskType: "wiki:ingest", Scope: "knowledge_base", ScopeID: kb,
			Op: "ingest", DedupKey: source, Payload: raw, EnqueuedAt: time.Now().UTC(),
		}
		if err := tx.Create(&op).Error; err != nil {
			return err
		}
		out.Plan = &WikiSourceRecoveryPlan{
			PlanID: out.Snapshot, KnowledgeID: source, Attempt: out.Attempt,
			OperationID: op.ID, SourceVersion: out.SourceVersion, MaxModelCalls: 1, PageRefresh: &out.Target,
		}
		raw, err = json.Marshal(out.Plan)
		if err != nil {
			return err
		}
		return tx.Create(&types.TaskPendingOp{
			TenantID: tenant, TaskType: "wiki:source_recovery", Scope: wikiSourceRecoveryScope,
			ScopeID: kb, Op: "planned", DedupKey: out.Plan.PlanID, Payload: raw, EnqueuedAt: time.Now().UTC(),
		}).Error
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: !apply})
	return out, err
}

func bindWikiSinglePageRefresh(ctx context.Context, db *gorm.DB, proof *wikiGenerationProof,
	source, planID string, target *WikiSinglePageRefreshTarget,
) error {
	state := preservingGeneration(ctx)
	if state == nil {
		return ErrWikiMCPInputsChanged
	}
	if err := singlePageRefreshEpochMatches(db.WithContext(ctx), proof, source, target.SourceEpoch); err != nil {
		return err
	}
	if err := rejectUnresolvedPageRefreshCalls(singlePageRefreshCalls(db.WithContext(ctx),
		proof.Tenant, proof.KB, source, target.PageID, target.Slug)); err != nil {
		return err
	}
	// A worker can stop after its new page commits but before publication or
	// operation settlement. Resume only THIS plan's exact, currently proved
	// committed result; the old unproved body never qualifies for this path.
	var current types.WikiPage
	// This private resume read checks only this immutable plan's exact row.
	// A new row still needs the complete proof/checkpoint checks below; an old
	// row remains outside the generation readable set and supplies no old body.
	if err := db.WithContext(ctx).Raw(`SELECT * FROM wiki_pages
WHERE id=? AND tenant_id=? AND knowledge_base_id=? AND deleted_at IS NULL`,
		target.PageID, proof.Tenant, proof.KB).Scan(&current).Error; err != nil {
		return err
	}
	if current.ID == "" {
		return gorm.ErrRecordNotFound
	}
	if current.Version > target.Version && current.Slug == target.Slug &&
		current.LastEditSource == types.WikiEditSourcePipeline && current.LastEditorID == "" &&
		(current.Status == types.WikiPageStatusDraft || current.Status == types.WikiPageStatusPublished ||
			isWikiDerivedHistory(&current)) {
		if err := verifyWikiProof(db.WithContext(ctx), &current, proof, false, nil); err != nil {
			return err
		}
		var receipts int64
		etags := []string{current.BodyDependencyETag()}
		if current.Status == types.WikiPageStatusPublished {
			// The existing atomic publisher changes only status/updated_at.
			// A crash after publishing may leave this plan's receipt at draft.
			// Match every other signed byte; never extend this to old unsigned rows.
			draft := current
			draft.Status = types.WikiPageStatusDraft
			etags = append(etags, draft.BodyDependencyETag())
		}
		if err := db.WithContext(ctx).Table("wiki_generation_checkpoints c").
			Joins("JOIN physical_model_calls p ON p.metadata->>'generation_id'=c.checkpoint_key "+
				"AND p.tenant_id=c.tenant_id AND p.metadata->>'generation_owner'=c.owner_token").
			Where("c.tenant_id=? AND c.knowledge_base_id=? AND c.state='persisted' AND c.persisted_page_id=? "+
				"AND c.persisted_page_etag IN ? AND p.metadata->>'recovery_plan_id'=? "+
				"AND p.outcome='http_success' AND p.body_complete=true AND p.response_received_at IS NOT NULL",
				proof.Tenant, proof.KB, target.PageID, etags, planID).Count(&receipts).Error; err != nil {
			return err
		}
		if receipts != 1 {
			return ErrWikiCheckpointConflict
		}
		state.mu.Lock()
		defer state.mu.Unlock()
		if !state.readable[current.ID] {
			return ErrWikiMCPUnverified
		}
		if state.refresh == nil {
			state.refresh = map[string]WikiDerivedRefreshTarget{}
		}
		state.refresh[current.Slug] = WikiDerivedRefreshTarget{
			PageID: current.ID, Slug: current.Slug,
			Title: current.Title, PageType: current.PageType, Version: current.Version,
			SourceRefs: current.SourceRefs, Sources: []string{source}, ChangedSources: []string{source},
			AlreadyProduced: true,
		}
		return nil
	}
	page, err := singlePageRefreshIdentity(db.WithContext(ctx), proof.Tenant, proof.KB, source, target.PageID)
	if err != nil {
		return err
	}
	if page.Version != target.Version || page.Slug != target.Slug || page.BodyDependencyETag() != target.BodyETag {
		return ErrWikiPageConflict
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.stale[page.Slug] != wikiDigest(page) || state.readable[page.ID] {
		return ErrWikiMCPUnverified
	}
	if state.refresh == nil {
		state.refresh = map[string]WikiDerivedRefreshTarget{}
	}
	state.refresh[page.Slug] = WikiDerivedRefreshTarget{
		PageID: page.ID, Slug: page.Slug, Title: page.Title,
		PageType: page.PageType, Version: page.Version, BodyETag: target.BodyETag, EditSource: page.LastEditSource,
		SourceRefs: append(types.StringArray(nil), page.SourceRefs...), Sources: []string{source},
		ChangedSources:          []string{source},
		FreshFromVerifiedSource: true,
	}
	return nil
}
