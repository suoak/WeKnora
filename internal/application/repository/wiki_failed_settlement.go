package repository

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// WikiFailedOpSettlement is a closed request for one already-failed original op.
// It cannot dispatch work, reset budgets, or authorize a source read.
type WikiFailedOpSettlement struct {
	TenantID     uint64
	KBID         string
	OpID         int64
	KnowledgeID  string
	Op           string
	Attempt      int
	ReleaseSlot  bool
	RequireClaim bool
	RetryLimit   int
	Archive      *types.TaskDeadLetter
	SourceGuard  func(context.Context) error
}

// RequeueFailedWikiPendingOp handles native stores as one transaction. Opaque
// non-native adapters retain their historical service contract (handled=false).
// Mixed native/opaque stores, typed nils and differing DB handles fail closed.
func RequeueFailedWikiPendingOp(ctx context.Context, pending interfaces.TaskPendingOpsRepository,
	archive interfaces.TaskDeadLetterRepository, knowledge interfaces.KnowledgeRepository,
	req WikiFailedOpSettlement) (bool, error) {
	typedNil := func(value interface{}) bool {
		if value == nil {
			return false
		}
		v := reflect.ValueOf(value)
		return (v.Kind() == reflect.Ptr || v.Kind() == reflect.Interface) && v.IsNil()
	}
	if typedNil(pending) || typedNil(archive) || typedNil(knowledge) {
		return true, ErrWikiCheckpointUnavailable
	}
	p, native := pending.(*taskPendingOpsRepository)
	a, archiveNative := archive.(*taskDeadLetterRepository)
	if !native {
		if archiveNative {
			return true, ErrWikiCheckpointUnavailable
		}
		return false, nil
	}
	if p == nil || p.db == nil {
		return true, ErrWikiCheckpointUnavailable
	}
	if archive != nil && (!archiveNative || a == nil || a.db == nil || a.db != p.db) {
		return true, ErrWikiCheckpointUnavailable
	}
	if req.ReleaseSlot {
		k, ok := knowledge.(*knowledgeRepository)
		if !ok || k == nil || k.db == nil || k.db != p.db {
			return true, ErrWikiCheckpointUnavailable
		}
	}
	if req.TenantID == 0 || req.KBID == "" || req.OpID <= 0 || req.Attempt < 0 || req.RetryLimit < 0 {
		return true, ErrWikiCheckpointConflict
	}
	if req.SourceGuard != nil {
		if err := wikiSourceGuardInitializationError(p.db); err != nil {
			return true, err
		}
	}
	owner, hasOwner := types.WikiClaimOwnerFromContext(ctx)
	if req.RequireClaim && !hasOwner {
		return true, types.ErrWikiClaimChanged
	}
	var claim time.Time
	if hasOwner {
		if owner.TenantID != req.TenantID || owner.KBID != req.KBID {
			return true, types.ErrWikiClaimChanged
		}
		var found bool
		claim, found = owner.Claims[req.OpID]
		if !found || claim.IsZero() {
			return true, types.ErrWikiClaimChanged
		}
	}
	err := privateWikiCheckpointDB(p.db.WithContext(ctx)).Transaction(func(tx *gorm.DB) error {
		if tx.Name() == "postgres" {
			key := fmt.Sprintf("wiki-conflict-retry:%d:%s:%d", req.TenantID, req.KBID, req.OpID)
			if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?,0))", key).Error; err != nil {
				return err
			}
		}
		// Reuse this exact CAS for every mutation; an unowned caller must never
		// archive/release/delete a row currently claimed by another worker.
		scoped := func() *gorm.DB {
			q := tx.Model(&types.TaskPendingOp{}).Where("id=? AND tenant_id=? AND scope=? AND scope_id=? AND task_type=?",
				req.OpID, req.TenantID, types.TaskScopeKnowledgeBase, req.KBID, types.TypeWikiIngest)
			if hasOwner {
				return q.Where("claimed_at=?", claim)
			}
			return q.Where("claimed_at IS NULL")
		}
		var row types.TaskPendingOp
		q := scoped()
		if tx.Name() == "postgres" {
			q = q.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if err := q.Take(&row).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return types.ErrWikiClaimChanged
			}
			return err
		}
		if row.FailCount < 0 {
			return ErrWikiCheckpointConflict
		}
		count := row.FailCount
		// A retained legacy exhausted row must not accrue new failures merely
		// because a previous settlement transaction rolled back.
		if count <= req.RetryLimit {
			count++
		}
		if count <= req.RetryLimit {
			update := scoped().Updates(map[string]interface{}{"fail_count": count, "claimed_at": nil})
			if update.Error != nil {
				return update.Error
			}
			if update.RowsAffected != 1 {
				return types.ErrWikiClaimChanged
			}
			return nil
		}
		if a == nil || req.Archive == nil {
			return errors.New("terminal Wiki failure requires durable dead letter")
		}
		var stored struct {
			KnowledgeID        string `json:"knowledge_id"`
			Attempt            int    `json:"attempt"`
			Op                 string `json:"op"`
			DerivedRefreshOnly bool   `json:"derived_refresh_only"`
		}
		var decodeErr error
		if len(row.Payload) > 0 {
			decodeErr = json.Unmarshal(row.Payload, &stored)
		}
		identityValid := decodeErr == nil && req.KnowledgeID != "" && row.DedupKey != "" &&
			row.DedupKey == req.KnowledgeID && (stored.KnowledgeID == "" || stored.KnowledgeID == req.KnowledgeID) &&
			row.Op == req.Op && (req.Op == "ingest" || req.Op == "retract") &&
			stored.Attempt == req.Attempt && (stored.Op == "" || stored.Op == req.Op)
		if identityValid && req.SourceGuard != nil {
			if err := withWikiSourceGuardTransaction(ctx, p.db, tx, req.SourceGuard); err != nil {
				return err
			}
		}
		// Empty/mismatched identities are terminal quarantine, not endlessly
		// returned claim errors. Archive only the exact owned row; never read or
		// decrement an unproved source, and never dispatch a replacement task.
		dl := *req.Archive
		dl.ID = 0
		dl.TenantID, dl.Scope, dl.ScopeID, dl.TaskType = req.TenantID, types.TaskScopeKnowledgeBase, req.KBID, types.TypeWikiIngest
		dl.FailCount, dl.FailedAt = count, time.Now().UTC()
		if !identityValid {
			digest := sha256.Sum256(row.Payload)
			dl.Payload, _ = json.Marshal(map[string]interface{}{
				"invalid_identity": true, "original_op_id": req.OpID,
				"payload_sha256": fmt.Sprintf("%x", digest), "payload_bytes": len(row.Payload),
			})
			dl.RelatedID = ""
			dl.LastError = "invalid Wiki operation identity; archived without source settlement"
		}
		if len(dl.Payload) == 0 {
			dl.Payload = []byte("{}")
		}
		update := scoped().UpdateColumn("fail_count", count)
		if update.Error != nil {
			return update.Error
		}
		if update.RowsAffected != 1 {
			return types.ErrWikiClaimChanged
		}
		if err := tx.Create(&dl).Error; err != nil {
			return err
		}
		deleted := scoped().Delete(&types.TaskPendingOp{})
		if deleted.Error != nil {
			return deleted.Error
		}
		if deleted.RowsAffected != 1 {
			return types.ErrWikiClaimChanged
		}
		if err := tx.Where("tenant_id=? AND task_type=? AND scope=? AND scope_id=? AND op='retry' AND dedup_key=?",
			req.TenantID, WikiConflictRetryTaskType, WikiConflictRetryScope, req.KBID, wikiConflictDedupKey(req.OpID)).
			Delete(&types.TaskPendingOp{}).Error; err != nil {
			return err
		}
		if identityValid && req.ReleaseSlot && !stored.DerivedRefreshOnly {
			return finalizeWikiSubtask(tx, req.TenantID, req.KBID, req.KnowledgeID, req.Attempt)
		}
		return nil
	})
	return true, err
}
