package repository

import (
	"bytes"
	"context"
	"encoding/json"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func (r *knowledgeRepository) ReparseExecutionReady(ctx context.Context) error {
	if !types.AssetLifecycleGuardsEnabled(r.db) {
		return types.ErrReparseCleanupReview
	}
	present, err := reparseJournalPresent(r.db.WithContext(ctx))
	if err != nil {
		return err
	}
	if !present {
		return types.ErrReparseCleanupReview
	}
	// Fail before IO for a same-version draft schema missing execution fields.
	return r.db.WithContext(ctx).Exec(
		"SELECT request_key,fingerprint,lifecycle_version,original_knowledge," +
			"target_attempt,target_root,task_id,task_queue,task_payload,dispatch_state," +
			"execution_state,execution_owner" +
			" FROM knowledge_reparse_cleanups WHERE 1=0").Error
}

// Find only returns the same actor's exact logical request. This is evidence
// lookup, not a business grant, and must follow current endpoint authorization.
func (r *knowledgeRepository) FindReparseCleanup(
	ctx context.Context,
	k *types.Knowledge,
	key string,
) (*types.KnowledgeReparseCleanup, error) {
	if k == nil || key == "" || types.PrivateKBReadUser(ctx) == "" {
		return nil, types.ErrReparseCleanupReview
	}
	var run types.KnowledgeReparseCleanup
	err := r.db.WithContext(ctx).
		Where("tenant_id=? AND knowledge_base_id=? AND knowledge_id=? AND actor_id=? AND request_key=?", k.TenantID,
			k.KnowledgeBaseID, k.ID, types.PrivateKBReadUser(ctx), key).Take(&run).Error
	return &run, err
}

func sameReparseReceipt(saved, run *types.KnowledgeReparseCleanup) bool {
	return run != nil && saved.ID == run.ID && saved.Owner == run.Owner && saved.ActorID == run.ActorID &&
		saved.TenantID == run.TenantID && saved.KnowledgeBaseID == run.KnowledgeBaseID &&
		saved.KnowledgeID == run.KnowledgeID && saved.Attempt == run.Attempt && saved.Snapshot == run.Snapshot &&
		saved.SourceProof == run.SourceProof && saved.RequestKey == run.RequestKey &&
		saved.LifecycleVersion == run.LifecycleVersion
}

func reparseExecutionContext(ctx context.Context, run *types.KnowledgeReparseCleanup) context.Context {
	ctx = types.WithLegacyReadScope(ctx)
	ctx = types.WithAssetTaskFence(ctx, run.KnowledgeID, run.LifecycleVersion)
	return types.WithReparseCleanupOwner(ctx, run)
}

// Finalize accounts, allocates exactly one replacement root, resets the row,
// and freezes its dispatch bytes in ONE SQL transaction. It performs no IO.
func (r *knowledgeRepository) FinalizeReparseCleanup(
	ctx context.Context,
	run *types.KnowledgeReparseCleanup,
	expected *types.Knowledge,
	payload types.DocumentProcessPayload,
) (*types.KnowledgeReparseCleanup, error) {
	if run == nil || expected == nil || run.LifecycleVersion <= 0 {
		return nil, types.ErrReparseCleanupReview
	}
	ctx = reparseExecutionContext(ctx, run)
	var out types.KnowledgeReparseCleanup
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockReparseGroup(tx, run.KnowledgeBaseID); err != nil {
			return err
		}
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id=?", run.ID).Take(&out).Error; err != nil {
			return err
		}
		if !sameReparseReceipt(&out, run) || out.ActorID != types.PrivateKBReadUser(ctx) {
			return types.ErrReparseCleanupReview
		}
		// A committed finalization is confirmed by its frozen receipt; it never
		// authorizes another reset/root/charge, including after a lost COMMIT.
		if out.State == "accounted" && out.TargetRoot != "" && len(out.TaskPayload) > 0 {
			return nil
		}
		if out.State != "external_done" || out.DispatchState != "not_ready" {
			return types.ErrReparseCleanupReview
		}
		if payload.TenantID != expected.TenantID || payload.KnowledgeID != expected.ID ||
			payload.KnowledgeBaseID != expected.KnowledgeBaseID || payload.FilePath != expected.FilePath ||
			payload.FileName != expected.FileName || payload.URL != "" || payload.FileURL != "" ||
			len(payload.Passages) != 0 || payload.DispatchID != "" || payload.PersonalAttemptID != "" ||
			payload.OrdinaryEmbeddingID != 0 {
			return types.ErrReparseCleanupReview
		}
		if err := (&knowledgeRepository{db: tx}).SettleReparseCleanup(ctx, &out, expected); err != nil {
			return err
		}
		out.TargetAttempt = out.Attempt + 1
		out.TargetRoot = uuid.NewString()
		now := time.Now().UTC().Truncate(time.Microsecond)
		root := types.KnowledgeProcessingSpan{
			KnowledgeID: out.KnowledgeID, Attempt: out.TargetAttempt,
			SpanID: out.TargetRoot, Name: "knowledge_processing", Kind: types.SpanKindRoot,
			Status: types.SpanStatusRunning, StartedAt: &now,
		}
		if err := tx.Create(&root).Error; err != nil {
			return err
		}
		payload.Attempt = out.TargetAttempt
		payload.ReparseCleanupID = out.ID
		payload.LifecycleVersion = out.LifecycleVersion
		body, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		out.TaskID = "knowledge-reparse-" + out.ID
		out.TaskQueue = types.QueueDefault
		out.TaskPayload = body
		out.State = "accounted"
		out.DispatchState = "ready"
		q := tx.Model(&types.Knowledge{}).
			Where("id=? AND tenant_id=? AND knowledge_base_id=? AND storage_size=0", expected.ID, expected.TenantID,
				expected.KnowledgeBaseID).
			Updates(map[string]any{
				"parse_status": types.ParseStatusPending, "enable_status": "disabled",
				"error_message": "", "pending_subtasks_count": 0,
			})
		if q.Error != nil {
			return q.Error
		}
		if q.RowsAffected != 1 {
			return types.ErrReparseCleanupReview
		}
		q = tx.Model(&types.KnowledgeReparseCleanup{}).
			Where("id=? AND owner=? AND state='accounted' AND dispatch_state='not_ready'", out.ID, out.Owner).
			Updates(map[string]any{
				"target_attempt": out.TargetAttempt, "target_root": out.TargetRoot,
				"task_id": out.TaskID, "task_queue": out.TaskQueue, "task_payload": out.TaskPayload,
				"dispatch_state": "ready",
			})
		if q.Error != nil {
			return q.Error
		}
		if q.RowsAffected != 1 {
			return types.ErrReparseCleanupReview
		}
		return nil
	})
	if err != nil {
		// Exact read-back only. An absent/unreadable receipt never authorizes
		// another cleanup or a new task identity.
		var saved types.KnowledgeReparseCleanup
		read := r.db.WithContext(ctx).Where("id=?", run.ID).Take(&saved).Error
		if read == nil && sameReparseReceipt(&saved, run) && saved.State == "accounted" && saved.TargetRoot != "" &&
			len(saved.TaskPayload) > 0 {
			return &saved, nil
		}
		return nil, err
	}
	return &out, nil
}

func reparseDispatchDocument(ctx context.Context, tx *gorm.DB, run *types.KnowledgeReparseCleanup) error {
	var original types.Knowledge
	if json.Unmarshal(run.OriginalKnowledge, &original) != nil {
		return types.ErrReparseCleanupReview
	}
	k, err := reparseAuthorizedDocument(ctx, tx, &original)
	if err != nil {
		return err
	}
	if k.FilePath != original.FilePath || k.FileHash != original.FileHash || k.FileSize != original.FileSize ||
		run.TargetAttempt != run.Attempt+1 || run.TargetRoot == "" {
		return types.ErrReparseCleanupReview
	}
	var roots []types.KnowledgeProcessingSpan
	if err := tx.Where("knowledge_id=? AND kind=? AND attempt>=?", k.ID, types.SpanKindRoot, run.TargetAttempt).
		Find(&roots).Error; err != nil {
		return err
	}
	if len(roots) != 1 || roots[0].Attempt != run.TargetAttempt || roots[0].SpanID != run.TargetRoot {
		return types.ErrReparseCleanupReview
	}
	return nil
}

func (r *knowledgeRepository) TransitionReparseDispatch(
	ctx context.Context,
	run *types.KnowledgeReparseCleanup,
	from,
	to string,
) error {
	allowed := (from == "ready" && to == "sending") ||
		(from == "sending" && (to == "queued" || to == "unknown")) ||
		((from == "unknown" || from == "queued") && to == "queued")
	if run == nil || !allowed {
		return types.ErrReparseCleanupReview
	}
	ctx = reparseExecutionContext(ctx, run)
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockReparseGroup(tx, run.KnowledgeBaseID); err != nil {
			return err
		}
		var saved types.KnowledgeReparseCleanup
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id=?", run.ID).Take(&saved).Error; err != nil {
			return err
		}
		if !sameReparseReceipt(&saved, run) || saved.State != "accounted" ||
			!bytes.Equal(saved.TaskPayload, run.TaskPayload) {
			return types.ErrReparseCleanupReview
		}
		// Transport facts never move backwards behind an exact receive.
		if saved.DispatchState == "received" {
			return nil
		}
		if saved.DispatchState != from {
			return types.ErrReparseCleanupReview
		}
		if to == "sending" {
			if err := reparseDispatchDocument(ctx, tx, &saved); err != nil {
				return err
			}
		}
		q := tx.Model(&types.KnowledgeReparseCleanup{}).
			Where("id=? AND owner=? AND dispatch_state=?", saved.ID, saved.Owner, from).Update("dispatch_state", to)
		if q.Error != nil {
			return q.Error
		}
		if q.RowsAffected != 1 {
			return types.ErrReparseCleanupReview
		}
		return nil
	})
}

// ReceiveReparseDocument checks an exact transport delivery before constructing
// a current actor grant. Transport receipt and business execution are separate.
// A claimed/uncertain delivery never ACKs as completed or re-enters the parser.
func (r *knowledgeRepository) ReceiveReparseDocument(
	ctx context.Context,
	id,
	queue,
	taskID string,
	body []byte,
) (context.Context, bool, error) {
	var run types.KnowledgeReparseCleanup
	if err := r.db.WithContext(ctx).Where("id=?", id).Take(&run).Error; err != nil {
		return ctx, false, err
	}
	first := false
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockReparseGroup(tx, run.KnowledgeBaseID); err != nil {
			return err
		}
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id=?", id).Take(&run).Error; err != nil {
			return err
		}
		if run.State != "accounted" || run.TaskID != taskID || run.TaskQueue != queue ||
			!bytes.Equal(run.TaskPayload, body) {
			return types.ErrReparseCleanupReview
		}
		if run.ExecutionState == "parent_done" {
			return nil
		}
		if run.ExecutionState != "unclaimed" || run.ExecutionOwner != "" {
			return types.ErrReparseCleanupReview
		}
		if run.DispatchState != "sending" && run.DispatchState != "queued" && run.DispatchState != "unknown" {
			return types.ErrReparseCleanupReview
		}
		var member types.TenantMember
		if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).
			Where("user_id=? AND tenant_id=? AND status=?", run.ActorID, run.TenantID, types.TenantMemberStatusActive).
			Take(&member).Error; err != nil {
			return err
		}
		if !member.Role.HasPermission(types.TenantRoleContributor) {
			return types.ErrReparseCleanupReview
		}
		actor := types.WithCaller(ctx, types.Caller{UserID: run.ActorID, TenantID: run.TenantID, Role: member.Role})
		actor = types.WithPrincipal(actor, types.Principal{Type: types.PrincipalWebUser, ID: run.ActorID})
		actor = context.WithValue(actor, types.UserIDContextKey, run.ActorID)
		actor = types.WithExecutionTenant(actor, run.TenantID)
		actor = reparseExecutionContext(actor, &run)
		var kb types.KnowledgeBase
		if err := tx.WithContext(actor).Where("id=? AND tenant_id=?", run.KnowledgeBaseID, run.TenantID).
			Take(&kb).Error; err != nil {
			return err
		}
		grant, err := access.ResolveKB(actor, access.KBRequest{Caller: types.CallerFromContext(actor)}, &kb,
			types.OrgRoleEditor, nil, nil)
		if err != nil {
			return err
		}
		actor = grant.Context(actor)
		if err := reparseDispatchDocument(actor, tx.WithContext(actor), &run); err != nil {
			return err
		}
		token := uuid.NewString()
		q := tx.Model(&types.KnowledgeReparseCleanup{}).
			Where("id=? AND dispatch_state=? AND execution_state='unclaimed' AND execution_owner=''", run.ID,
				run.DispatchState).
			Updates(map[string]any{
				"dispatch_state": "received", "execution_state": "claimed",
				"execution_owner": token,
			})
		if q.Error != nil {
			return q.Error
		}
		if q.RowsAffected != 1 {
			return types.ErrReparseCleanupReview
		}
		ctx = types.WithReparseDocumentClaim(actor, run.ID, token)
		first = true
		return nil
	})
	if err != nil {
		return ctx, false, err
	}
	return ctx, first, nil
}

// FinishReparseDocument records the root handler's known result separately from
// its transport ACK. A crash before this receipt remains claimed, never replayed.
// parent_done confirms only this handler, not the later enrichment or Wiki work.
func (r *knowledgeRepository) FinishReparseDocument(ctx context.Context, id string, processErr error) error {
	claimID, token, ok := types.ReparseDocumentClaim(ctx)
	if !ok || claimID != id {
		return types.ErrReparseCleanupReview
	}
	var identity types.KnowledgeReparseCleanup
	if err := r.db.WithContext(ctx).Where("id=?", id).Take(&identity).Error; err != nil {
		return err
	}
	refused := false
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockReparseGroup(tx, identity.KnowledgeBaseID); err != nil {
			return err
		}
		var run types.KnowledgeReparseCleanup
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id=?", id).Take(&run).Error; err != nil {
			return err
		}
		if run.ExecutionOwner != token || run.DispatchState != "received" || run.State != "accounted" {
			return types.ErrReparseCleanupReview
		}
		if run.ExecutionState == "parent_done" {
			return nil
		}
		if run.ExecutionState == "review" {
			refused = true
			return nil
		}
		if run.ExecutionState != "claimed" {
			return types.ErrReparseCleanupReview
		}
		target := "review"
		if processErr == nil {
			if err := reparseDispatchDocument(ctx, tx, &run); err != nil {
				return err
			}
			var k types.Knowledge
			if err := tx.
				Where("id=? AND tenant_id=? AND knowledge_base_id=?", run.KnowledgeID, run.TenantID,
					run.KnowledgeBaseID).Take(&k).Error; err != nil {
				return err
			}
			var parsed int64
			if err := tx.Model(&types.KnowledgeProcessingSpan{}).
				Where("knowledge_id=? AND attempt=? AND kind=? AND name=? AND status=?", run.KnowledgeID,
					run.TargetAttempt, types.SpanKindStage, types.StageDocReader, types.SpanStatusDone).
				Count(&parsed).Error; err != nil {
				return err
			}
			if parsed == 1 && (k.ParseStatus == types.ParseStatusProcessing ||
				k.ParseStatus == types.ParseStatusFinalizing || k.ParseStatus == types.ParseStatusCompleted) {
				target = "parent_done"
			}
		}
		refused = target == "review"
		q := tx.Model(&types.KnowledgeReparseCleanup{}).
			Where("id=? AND execution_state='claimed' AND execution_owner=?", id, token).
			Update("execution_state", target)
		if q.Error != nil {
			return q.Error
		}
		if q.RowsAffected != 1 {
			return types.ErrReparseCleanupReview
		}
		return nil
	})
	if err != nil {
		return err
	}
	if refused {
		return types.ErrReparseCleanupReview
	}
	return nil
}

// A replacement has its own admitted source-change protocol. It must not
// mutate a source currently held by a reparse receipt and discover the hold
// only after cancelling tasks or changing the original file binding.
func (r *knowledgeRepository) CheckReparseReplacement(ctx context.Context, k *types.Knowledge) error {
	return r.withReparseReplacementSource(ctx, k, nil)
}

func sameReparseReplacementSource(a, b *types.Knowledge) bool {
	if a == nil || b == nil {
		return false
	}
	encode := func(k *types.Knowledge) ([]byte, error) {
		return json.Marshal([]any{
			k.TenantID, k.KnowledgeBaseID, k.ID, k.Type, k.Channel, k.Source, k.Title,
			k.FolderPath, k.FileName, k.FileType, k.FilePath, k.FileHash, k.FileSize, k.Metadata,
		})
	}
	left, le := encode(a)
	right, re := encode(b)
	return le == nil && re == nil && bytes.Equal(left, right)
}

// UpdateReparseReplacementSource compares the ORIGINAL source under the same
// group/parent locks as cleanup admission. A post-SaveFile precheck alone is
// insufficient: a new cleanup or another replacement may win after it returns.
func (r *knowledgeRepository) UpdateReparseReplacementSource(
	ctx context.Context,
	k *types.Knowledge,
	values map[string]interface{},
) error {
	if k == nil {
		return types.ErrReparseCleanupReview
	}
	path, pathOK := values["file_path"].(string)
	hash, hashOK := values["file_hash"].(string)
	size, sizeOK := values["file_size"].(int64)
	if !pathOK || !hashOK || !sizeOK || path == "" || hash == "" || size < 0 {
		return types.ErrReparseCleanupReview
	}
	return r.withReparseReplacementSource(ctx, k, func(tx *gorm.DB) error {
		// Preserve the existing exact/derived-source write adapters. No new
		// ordinary SQL route may bypass their protocol or permission checks.
		if err := (&knowledgeRepository{db: tx}).UpdateKnowledgeColumns(ctx, k.ID, values); err != nil {
			return err
		}
		var current types.Knowledge
		if err := tx.Where("id=? AND tenant_id=? AND knowledge_base_id=?", k.ID, k.TenantID, k.KnowledgeBaseID).
			Take(&current).Error; err != nil {
			return err
		}
		if current.FilePath != path || current.FileHash != hash || current.FileSize != size {
			return types.ErrReparseCleanupReview
		}
		return nil
	})
}

func (r *knowledgeRepository) withReparseReplacementSource(ctx context.Context, k *types.Knowledge,
	write func(*gorm.DB) error,
) error {
	if k == nil {
		return types.ErrReparseCleanupReview
	}
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockReparseGroup(tx, k.KnowledgeBaseID); err != nil {
			return err
		}
		if err := rejectReparseHeldWrite(tx, k.TenantID, k.KnowledgeBaseID, k.ID); err != nil {
			return err
		}
		return types.WithExactDocumentWrite(ctx, tx, k.TenantID, k.ID, k.KnowledgeBaseID, func(exact *gorm.DB) error {
			return types.WithAssetTaskRows(ctx, exact, "knowledges", "id", []string{k.ID}, func(locked *gorm.DB,
				ids []string,
			) error {
				if len(ids) != 1 || ids[0] != k.ID {
					return types.ErrReparseCleanupReview
				}
				var current types.Knowledge
				if err := locked.Clauses(clause.Locking{Strength: "UPDATE"}).
					Where("id=? AND tenant_id=? AND knowledge_base_id=?", k.ID, k.TenantID, k.KnowledgeBaseID).
					Take(&current).Error; err != nil {
					return err
				}
				if !sameReparseReplacementSource(k, &current) {
					return types.ErrReparseCleanupReview
				}
				if write != nil {
					return write(locked)
				}
				return nil
			})
		})
	})
}
