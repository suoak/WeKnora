package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/journal"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/recycle"
	apperrors "github.com/Tencent/WeKnora/internal/errors"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	personalKBContainerTrashed   = types.AuditAction("kb.trashed")
	personalKBContainerRestoring = types.AuditAction("kb.restoring")
	personalKBContainerRestored  = types.AuditAction("kb.restored")
)

type personalKBDocManifest struct {
	DocumentID          string              `json:"document_id"`
	UpdatedAt           time.Time           `json:"updated_at"`
	Version             int64               `json:"version"`
	ResourceFingerprint string              `json:"resource_fingerprint"`
	Resources           []recycleReceiptRef `json:"resources"`
	Recovery            json.RawMessage     `json:"recovery"`
	PermissionSnap      json.RawMessage     `json:"permission_snapshot"`
}

func personalKBTrashRequestHash(kbID, reason, operation string) (string, error) {
	return personalKBHash(struct {
		KBID      string `json:"knowledge_base_id"`
		Reason    string `json:"reason"`
		Operation string `json:"operation_id"`
	}{kbID, reason, operation})
}

func lockPersonalKBTenant(tx *gorm.DB, tenant uint64) error {
	if tx == nil || tenant == 0 {
		return ErrInvalidAssetRequest
	}
	if tx.Name() == "postgres" {
		return tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?,0))",
			fmt.Sprintf("personal-kb:%d", tenant)).Error
	}
	return nil
}

func personalKBBuildManifest(
	q *personalKBQualification, evidence map[string]personalDocumentEvidence,
) ([]personalKBDocManifest, error) {
	out := make([]personalKBDocManifest, 0, len(q.Documents))
	for i := range q.Documents {
		doc := &q.Documents[i]
		ev, ok := evidence[doc.ID]
		if !ok {
			return nil, recycle.ErrIncomplete
		}
		doc.Resources = receiptsFromRecycle(ev.Resources)
		doc.ResourceFingerprint = ev.ResourceFingerprint
		doc.Recovery = append(types.JSON(nil), ev.Recovery...)
		out = append(out, personalKBDocManifest{
			DocumentID: doc.ID, UpdatedAt: doc.UpdatedAt, Version: doc.Version,
			ResourceFingerprint: doc.ResourceFingerprint,
			Resources:           doc.Resources, Recovery: clonePersonalRaw(ev.Recovery),
			PermissionSnap: clonePersonalRaw(ev.PermissionSnap),
		})
	}
	return out, nil
}

func receiptsFromRecycle(receipts []recycle.ResourceReceipt) []recycleReceiptRef {
	out := make([]recycleReceiptRef, 0, len(receipts))
	for _, receipt := range receipts {
		out = append(out, recycleReceiptRef{ID: receipt.ID, SHA256: receipt.SHA256, Size: receipt.Size})
	}
	return out
}

func toRecycleReceipts(receipts []recycleReceiptRef) []recycle.ResourceReceipt {
	out := make([]recycle.ResourceReceipt, 0, len(receipts))
	for _, receipt := range receipts {
		out = append(out, recycle.ResourceReceipt{ID: receipt.ID, SHA256: receipt.SHA256, Size: receipt.Size})
	}
	return out
}

func clonePersonalRaw(value []byte) json.RawMessage {
	if len(value) == 0 {
		return nil
	}
	return append(json.RawMessage(nil), value...)
}

func samePersonalJSON(a, b []byte) bool {
	if len(a) == 0 || len(b) == 0 {
		return len(a) == 0 && len(b) == 0
	}
	var left, right any
	if json.Unmarshal(a, &left) != nil || json.Unmarshal(b, &right) != nil {
		return false
	}
	le, err := json.Marshal(left)
	if err != nil {
		return false
	}
	re, err := json.Marshal(right)
	if err != nil {
		return false
	}
	return string(le) == string(re)
}

func mustPersonalJSON(value any) []byte {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	return raw
}

func equalPersonalEvidence(a, b map[string]personalDocumentEvidence) bool {
	if len(a) != len(b) {
		return false
	}
	for id, left := range a {
		right, ok := b[id]
		if !ok || len(left.Resources) != len(right.Resources) ||
			left.ResourceFingerprint != right.ResourceFingerprint ||
			string(left.Recovery) != string(right.Recovery) ||
			string(left.PermissionSnap) != string(right.PermissionSnap) {
			return false
		}
		for i := range left.Resources {
			if left.Resources[i] != right.Resources[i] {
				return false
			}
		}
	}
	return true
}

// PersonalKBTrash moves an entire server-qualified personal knowledge base into
// recoverable retention. File verification runs before the write transaction;
// final qualification, all per-document Trash writes, the container record,
// audit and KB soft delete commit in one DB transaction.
func (s *AssetLifecycleService) PersonalKBTrash(
	ctx context.Context, request PersonalKBTrashRequest,
) (*PersonalKBOperationResult, error) {
	if s == nil || s.db == nil || request.KnowledgeBaseID == "" || len(request.Reason) > 2048 {
		return nil, ErrInvalidAssetRequest
	}
	operation, err := assetOperationID(request.OperationID)
	if err != nil {
		return nil, err
	}
	ctx = types.WithLegacyReadScope(ctx)
	principal, ok := types.PrincipalFromContext(ctx)
	caller := types.CallerFromContext(ctx)
	if !ok || principal.Type != types.PrincipalWebUser || principal.ID == "" ||
		principal.ID != caller.UserID || caller.TenantID == 0 || types.IsSyntheticUserID(principal.ID) {
		return nil, access.ErrUnauthorized
	}
	if _, keyed := types.TenantAPIKeyScopeFromContext(ctx); keyed {
		return nil, access.ErrForbidden
	}
	reason := strings.TrimSpace(request.Reason)

	// Phase 1: bounded live qualification + replay check, then external file
	// verification with no broad transaction lock.
	var pre *personalKBQualification
	var preEvidence map[string]personalDocumentEvidence
	var replayResult *PersonalKBOperationResult
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var previous struct {
			ID          string
			KBID        string
			ActorID     string
			RequestHash string
			Status      string
			DocCount    int
		}
		replay := tx.Table("knowledge_base_trash_records").
			Select("id,knowledge_base_id AS kb_id,actor_id,request_hash,status,document_count AS doc_count").
			Where("tenant_id=? AND operation_id=?", caller.TenantID, operation).Take(&previous).Error
		if replay == nil {
			hash, err := personalKBTrashRequestHash(request.KnowledgeBaseID, reason, operation)
			if err != nil {
				return err
			}
			if previous.KBID != request.KnowledgeBaseID || previous.ActorID != principal.ID ||
				previous.RequestHash != hash {
				return journal.ErrReplayMismatch
			}
			replayAllowDeleted := previous.Status == "trashed" || previous.Status == "restoring"
			if previous.Status != "trashed" && previous.Status != "restoring" && previous.Status != "restored" {
				return journal.ErrConflict
			}
			replayOwner, err := s.qualifyPersonalKBOwner(
				ctx, tx, principal.ID, previous.KBID, false, replayAllowDeleted)
			if err != nil {
				return err
			}
			if caller.TenantID != replayOwner.Base.TenantID {
				return personalKBErr(assetlifecycle.KBReasonNotPersonalHome)
			}
			replayResult = &PersonalKBOperationResult{
				KnowledgeBaseID: previous.KBID, RecordID: previous.ID,
				Status: previous.Status, DocumentCount: previous.DocCount,
			}
			return nil
		}
		if !errors.Is(replay, gorm.ErrRecordNotFound) {
			return replay
		}
		q, err := s.qualifyPersonalKB(ctx, tx, request.KnowledgeBaseID, false, false)
		if err != nil {
			return err
		}
		pre = q
		return nil
	})
	if err != nil {
		return nil, err
	}
	if replayResult != nil {
		return replayResult, nil
	}
	// External provider hashes run outside any DB transaction and lock.
	preEvidence, err = s.collectPersonalTrashEvidence(ctx, s.db, pre)
	if err != nil {
		return nil, err
	}

	var result *PersonalKBOperationResult
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockPersonalKBTenant(tx, pre.Base.TenantID); err != nil {
			return err
		}
		var previous struct {
			ID          string
			KBID        string
			ActorID     string
			RequestHash string
			Status      string
			DocCount    int
		}
		replay := tx.Table("knowledge_base_trash_records").
			Select("id,knowledge_base_id AS kb_id,actor_id,request_hash,status,document_count AS doc_count").
			Where("tenant_id=? AND operation_id=?", pre.Base.TenantID, operation).Take(&previous).Error
		if replay == nil {
			hash, err := personalKBTrashRequestHash(request.KnowledgeBaseID, reason, operation)
			if err != nil {
				return err
			}
			if previous.KBID != request.KnowledgeBaseID || previous.ActorID != principal.ID ||
				previous.RequestHash != hash {
				return journal.ErrReplayMismatch
			}
			replayAllowDeleted := previous.Status == "trashed" || previous.Status == "restoring"
			if previous.Status != "trashed" && previous.Status != "restoring" && previous.Status != "restored" {
				return journal.ErrConflict
			}
			replayOwner, err := s.qualifyPersonalKBOwner(ctx, tx, principal.ID, previous.KBID, true, replayAllowDeleted)
			if err != nil {
				return err
			}
			if caller.TenantID != replayOwner.Base.TenantID {
				return personalKBErr(assetlifecycle.KBReasonNotPersonalHome)
			}
			result = &PersonalKBOperationResult{
				KnowledgeBaseID: previous.KBID, RecordID: previous.ID,
				Status: previous.Status, DocumentCount: previous.DocCount,
			}
			return nil
		}
		if !errors.Is(replay, gorm.ErrRecordNotFound) {
			return replay
		}
		q, err := s.qualifyPersonalKB(ctx, tx, request.KnowledgeBaseID, true, false)
		if err != nil {
			return err
		}
		if q.BaseDigest != pre.BaseDigest || q.DocsDigest != pre.DocsDigest || !q.KBUpdated.Equal(pre.KBUpdated) {
			return fmt.Errorf("%w: replay qualification drift", journal.ErrConflict)
		}
		// Recheck DB-derived evidence bindings under the lock. Provider bytes
		// were checked in preEvidence and final receipt hashes are copied from it.
		lockedEvidence, err := s.lockedPersonalTrashEvidence(ctx, tx, q, preEvidence)
		if err != nil {
			return err
		}
		if len(lockedEvidence) == 0 && len(preEvidence) != 0 {
			return fmt.Errorf("%w: empty locked evidence", journal.ErrConflict)
		}
		if !equalPersonalEvidence(preEvidence, lockedEvidence) {
			return fmt.Errorf("%w: evidence drift", journal.ErrConflict)
		}
		manifest, err := personalKBBuildManifest(q, preEvidence)
		if err != nil {
			return err
		}
		manifestRaw, err := json.Marshal(manifest)
		if err != nil {
			return err
		}
		requestHash, err := personalKBTrashRequestHash(request.KnowledgeBaseID, reason, operation)
		if err != nil {
			return err
		}
		grantID := uuid.NewString()
		containerID := uuid.NewString()
		now := time.Now().UTC().Truncate(time.Microsecond)
		selections := make([]recycle.Selection, 0, len(q.Documents))
		for i := range q.Documents {
			doc := &q.Documents[i]
			ev := preEvidence[doc.ID]
			selections = append(selections, recycle.Selection{
				ID: doc.ID, Version: doc.Version, UpdatedAt: doc.UpdatedAt,
				Resources:          toRecycleReceipts(doc.Resources),
				PermissionSnapshot: clonePersonalRaw(ev.PermissionSnap),
				RecoveryMetadata:   clonePersonalRaw(ev.Recovery),
			})
		}
		// The container command's digest is verified by the persisted recycle
		// store before its reviewed personal-container admission is honored.
		manifestDigestForStore, err := recycle.PersonalContainerManifestDigest(
			q.Base.TenantID, q.KnowledgeBaseID, principal.ID, selections)
		if err != nil {
			return err
		}
		qualificationDigest, err := personalKBHash(struct {
			BaseDigest string `json:"base_digest"`
			DocsDigest string `json:"docs_digest"`
		}{q.BaseDigest, q.DocsDigest})
		if err != nil {
			return err
		}
		if err := tx.Table("knowledge_base_personal_recovery_grants").Create(map[string]any{
			"id": grantID, "tenant_id": q.Base.TenantID, "knowledge_base_id": q.KnowledgeBaseID,
			"owner_id": principal.ID, "kb_updated_at": q.KBUpdated,
			"qualification_digest": qualificationDigest,
			"manifest_digest":      manifestDigestForStore,
			"document_count":       len(q.Documents), "issued_at": now,
		}).Error; err != nil {
			return err
		}
		snapshotRaw, err := json.Marshal(struct {
			Base      personalKBBase       `json:"base"`
			Documents []personalKBDocument `json:"documents"`
			KBVersion time.Time            `json:"kb_updated_at"`
		}{q.Base, q.Documents, q.KBUpdated})
		if err != nil {
			return err
		}
		if err := tx.Table("knowledge_base_trash_records").Create(map[string]any{
			"id": containerID, "tenant_id": q.Base.TenantID, "knowledge_base_id": q.KnowledgeBaseID,
			"actor_id": principal.ID, "operation_id": operation, "request_hash": requestHash,
			"reason": reason, "status": "trashed", "grant_id": grantID,
			"kb_updated_at": q.KBUpdated, "trashed_at": now, "document_count": len(q.Documents),
			"manifest": string(manifestRaw), "manifest_digest": manifestDigestForStore,
			"snapshot": string(snapshotRaw), "created_at": now,
		}).Error; err != nil {
			return err
		}
		command := recycle.TrashCommand{
			TenantID: q.Base.TenantID, KBID: q.KnowledgeBaseID, ActorID: principal.ID,
			OperationID: operation, Reason: reason, Cause: assetlifecycle.UserTrash, Items: selections,
		}
		var records []recycle.TrashRecord
		if len(command.Items) > 0 {
			records, err = recycle.New(tx).TrashPersonalContainer(ctx, command)
			if err != nil {
				return err
			}
		}
		if len(records) != len(q.Documents) {
			return recycle.ErrIncomplete
		}
		sort.Slice(records, func(i, j int) bool { return records[i].KnowledgeID < records[j].KnowledgeID })
		docIDs := make([]string, 0, len(q.Documents))
		for _, doc := range q.Documents {
			docIDs = append(docIDs, doc.ID)
		}
		sort.Strings(docIDs)
		for i, record := range records {
			if record.KnowledgeID != docIDs[i] {
				return fmt.Errorf("%w: record order drift", journal.ErrConflict)
			}
			if err := tx.Table("knowledge_base_trash_documents").Create(map[string]any{
				"tenant_id": q.Base.TenantID, "base_trash_record_id": containerID,
				"knowledge_id": record.KnowledgeID, "knowledge_trash_record_id": record.ID, "ordinal": i,
			}).Error; err != nil {
				return err
			}
		}
		kbQuery := tx.Table("knowledge_bases").
			Where("id=? AND tenant_id=? AND deleted_at IS NULL", q.KnowledgeBaseID, q.Base.TenantID)
		if tx.Name() == "sqlite" {
			var token struct {
				UpdatedAt time.Time
				Token     string
			}
			if err := tx.Raw(
				"SELECT updated_at,CAST(updated_at AS TEXT) AS token FROM knowledge_bases WHERE id=? AND tenant_id=?",
				q.KnowledgeBaseID, q.Base.TenantID).Scan(&token).Error; err != nil {
				return err
			}
			if !token.UpdatedAt.Equal(q.KBUpdated) {
				return fmt.Errorf("%w: kb timestamp drift", journal.ErrConflict)
			}
			kbQuery = kbQuery.Where("updated_at=?", token.Token)
		} else {
			kbQuery = kbQuery.Where("updated_at=?", q.KBUpdated)
		}
		kbUpdate := kbQuery.Update("deleted_at", now)
		if kbUpdate.Error != nil {
			return kbUpdate.Error
		}
		if kbUpdate.RowsAffected != 1 {
			return fmt.Errorf("%w: kb CAS mismatch", journal.ErrConflict)
		}
		if err := tx.Table("knowledge_bases").Where("id=? AND tenant_id=?", q.KnowledgeBaseID, q.Base.TenantID).
			Update("generated_profile", nil).Error; err != nil {
			return err
		}
		for i, record := range records {
			resultRow := AssetOperationResult{
				KnowledgeID: record.KnowledgeID, RecordID: record.ID,
				State: assetlifecycle.Trashed, Version: command.Items[i].Version + 1,
			}
			// Item order in command is docID sorted too.
			for _, item := range command.Items {
				if item.ID == record.KnowledgeID {
					resultRow.Version = item.Version + 1
				}
			}
			if err := writeAssetLifecycleAudit(ctx, tx, record.TenantID, record.KnowledgeBaseID,
				resultRow, types.AuditActionKnowledgeTrashed); err != nil {
				return err
			}
			payload, err := json.Marshal(resultRow)
			if err != nil {
				return err
			}
			if err := tx.Create(&types.TaskPendingOp{
				TenantID: record.TenantID, TaskType: assetCancellationTask,
				Scope: "knowledge_asset", ScopeID: record.KnowledgeID, Op: "verify_task_fence",
				DedupKey: record.ID, Payload: payload, EnqueuedAt: now,
			}).Error; err != nil {
				return err
			}
			if err := repository.QueueAssetWikiRepairs(ctx, tx, record.TenantID,
				record.KnowledgeBaseID, record.KnowledgeID); err != nil {
				return err
			}
		}
		details, _ := json.Marshal(map[string]any{
			"record_id": containerID, "document_count": len(q.Documents),
			"request_hash": requestHash, "scope": "personal_kb_container",
		})
		if err := NewAuditLogService(repository.NewAuditLogRepository(tx)).Log(ctx, &types.AuditLog{
			TenantID: q.Base.TenantID, ActorUserID: principal.ID, ActorRole: string(types.TenantRoleOwner),
			Action: personalKBContainerTrashed, ScopeType: "knowledge_base", ScopeID: q.KnowledgeBaseID,
			TargetType: "knowledge_base", TargetID: q.KnowledgeBaseID,
			Outcome: types.AuditOutcomeSuccess, Details: types.JSON(details),
		}); err != nil {
			return err
		}
		result = &PersonalKBOperationResult{
			KnowledgeBaseID: q.KnowledgeBaseID, RecordID: containerID,
			Status: "trashed", DocumentCount: len(q.Documents),
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	_ = drainAssetTaskCancellations(ctx, s.db, s.inspector, nil)
	dispatchAssetWikiRepairs(ctx, s.db, s.task)
	return result, nil
}

// lockedPersonalTrashEvidence constructs the final evidence from locked DB rows
// while keeping the provider receipts produced by preflight. It compares the
// exact current rows/bindings and never trusts a stale preflight.
func (s *AssetLifecycleService) lockedPersonalTrashEvidence(
	ctx context.Context, tx *gorm.DB, q *personalKBQualification, pre map[string]personalDocumentEvidence,
) (map[string]personalDocumentEvidence, error) {
	evidence := map[string]personalDocumentEvidence{}
	if len(q.Documents) == 0 {
		return evidence, nil
	}
	refs := personalKBRefs(q)
	grant, err := access.NewResourceAuthorizer(s.transactionLoader(tx)).
		AuthorizeBatch(ctx, types.ResourceTrash, refs)
	if err != nil {
		return nil, err
	}
	for _, doc := range q.Documents {
		var persisted types.Knowledge
		lockSQL := "SELECT * FROM knowledges WHERE id=? AND tenant_id=? AND knowledge_base_id=? AND deleted_at IS NULL"
		if tx.Name() == "postgres" {
			lockSQL += " FOR UPDATE"
		}
		if err := tx.Raw(lockSQL, doc.ID, q.Base.TenantID, q.Base.KnowledgeBaseID).Scan(&persisted).Error; err != nil {
			return nil, err
		}
		if persisted.ID != doc.ID || !persisted.UpdatedAt.Equal(doc.UpdatedAt) {
			return nil, journal.ErrConflict
		}
		var resources []types.StoredResource
		if err := tx.Raw(`SELECT DISTINCT r.* FROM resources r
JOIN resource_bindings b ON b.resource_id=r.id
WHERE b.tenant_id=? AND b.owner_type='knowledge' AND b.owner_id=? ORDER BY r.id`,
			q.Base.TenantID, doc.ID).Scan(&resources).Error; err != nil {
			return nil, err
		}
		receipts := make([]recycle.ResourceReceipt, 0, len(resources))
		for _, resource := range resources {
			if resource.ID == "" || resource.TenantID != q.Base.TenantID ||
				resource.State != types.ResourceStateActive || resource.DeletedAt.Valid ||
				resource.Lifecycle != types.ResourceLifecyclePersistent || resource.ExpiresAt != nil ||
				resource.StorageBackendID == "" || resource.Provider == "" || resource.Provider == "dummy" ||
				resource.Size < 0 {
				return nil, recycle.ErrIncomplete
			}
			receipts = append(receipts, recycle.ResourceReceipt{ID: resource.ID})
		}
		// Bind every locked resource row and full storage metadata to the
		// provider-verified preflight. No provider I/O occurs under this lock.
		prior, ok := pre[doc.ID]
		currentFingerprint, err := personalResourceRowsFingerprint(resources)
		if err != nil {
			return nil, err
		}
		if !ok || len(prior.Resources) != len(receipts) ||
			prior.ResourceFingerprint == "" || prior.ResourceFingerprint != currentFingerprint {
			return nil, recycle.ErrIncomplete
		}
		current := make([]recycle.ResourceReceipt, 0, len(receipts))
		for _, resource := range resources {
			matched := false
			for _, expected := range prior.Resources {
				if expected.ID != resource.ID {
					continue
				}
				if len(expected.SHA256) != 64 || (resource.Size > 0 && resource.Size != expected.Size) ||
					!strings.EqualFold(resource.ContentHash, expected.SHA256) {
					return nil, recycle.ErrIncomplete
				}
				matched = true
				current = append(current, expected)
				break
			}
			if !matched {
				return nil, recycle.ErrIncomplete
			}
		}
		recovery, err := captureAssetRecovery(tx, persisted)
		if err != nil {
			return nil, err
		}
		if !recovery.ModelUsable {
			return nil, personalKBErr(assetlifecycle.KBReasonEmbeddingModelUnavailable)
		}
		recoveryRaw, err := json.Marshal(recovery)
		if err != nil {
			return nil, err
		}
		auditRaw, err := personalKBAuditSnapshot(grant, doc.ID)
		if err != nil {
			return nil, err
		}
		evidence[doc.ID] = personalDocumentEvidence{
			Resources: current, ResourceFingerprint: currentFingerprint,
			Recovery: recoveryRaw, PermissionSnap: auditRaw,
		}
	}
	if err := grant.Require(ctx, types.ResourceTrash, refs); err != nil {
		return nil, err
	}
	return evidence, nil
}

// personalKBRecoveryForbidden preserves the access.ErrForbidden identity while
// carrying why the personal-container recovery list is not applicable to the
// current workspace. HTTP status (403), error code (1002) and message stay
// unchanged; only details.reason is added for stable client handling.
type personalKBRecoveryForbidden struct {
	reason assetlifecycle.PersonalKBReason
}

func (e *personalKBRecoveryForbidden) Error() string { return access.ErrForbidden.Error() }

func (e *personalKBRecoveryForbidden) Unwrap() error { return access.ErrForbidden }

func personalKBRecycleForbidden(reason assetlifecycle.PersonalKBReason) error {
	return &personalKBRecoveryForbidden{reason: reason}
}

func personalKBRecoveryForbiddenReason(err error) (assetlifecycle.PersonalKBReason, bool) {
	var forbidden *personalKBRecoveryForbidden
	if errors.As(err, &forbidden) && forbidden != nil && forbidden.reason != "" {
		return forbidden.reason, true
	}
	return "", false
}

// PersonalKBRecoveryHTTPError maps typed personal KB errors to a stable HTTP
// envelope preserving 409 conflict and machine reason without technical text.
func PersonalKBRecoveryHTTPError(err error) error {
	if err == nil {
		return nil
	}
	// A restore that entered durable restoring state but failed a later check
	// stays retryable; keep that contract ahead of a nested qualification reason.
	if errors.Is(err, assetlifecycle.ErrPersonalKBRestoringIncomplete) {
		return &apperrors.AppError{
			Code: apperrors.ErrConflict, HTTPCode: http.StatusConflict,
			Message: "知识库仍处于恢复中且尚未开放；已保留恢复记录，请稍后重试",
			Details: map[string]any{"reason": "restoring_incomplete"},
		}
	}
	if reason, ok := assetlifecycle.PersonalKBQualificationReason(err); ok {
		return &apperrors.AppError{
			Code: apperrors.ErrConflict, HTTPCode: http.StatusConflict,
			Message: PersonalKBReasonMessage(reason), Details: map[string]any{"reason": string(reason)},
		}
	}
	switch {
	case errors.Is(err, ErrInvalidAssetRequest):
		return apperrors.NewBadRequestError("无效的个人知识库回收请求")
	case errors.Is(err, access.ErrUnauthorized):
		return apperrors.NewUnauthorizedError("登录或凭据已失效")
	case errors.Is(err, access.ErrForbidden):
		forbidden := apperrors.NewForbiddenError("当前无权操作此个人知识库")
		if reason, ok := personalKBRecoveryForbiddenReason(err); ok {
			forbidden.Details = map[string]any{"reason": string(reason)}
		}
		return forbidden
	case errors.Is(err, assetlifecycle.ErrPersonalKBRestoreWindow):
		return &apperrors.AppError{
			Code: apperrors.ErrConflict, HTTPCode: http.StatusConflict,
			Message: "当前恢复时限或身份不允许恢复该知识库",
			Details: map[string]any{"reason": "restore_window_denied"},
		}
	case errors.Is(err, recycle.ErrIncomplete):
		return &apperrors.AppError{
			Code: apperrors.ErrConflict, HTTPCode: http.StatusConflict,
			Message: "原始文件或资源关系未通过完整性校验，知识库仍保留",
			Details: map[string]any{"reason": "incomplete_manifest"},
		}
	case errors.Is(err, recycle.ErrRebuildRequired):
		return &apperrors.AppError{
			Code: apperrors.ErrConflict, HTTPCode: http.StatusConflict,
			Message: "当前模型或索引需要重建，知识库尚未恢复",
			Details: map[string]any{"reason": "rebuild_required"},
		}
	case errors.Is(err, journal.ErrConflict), errors.Is(err, journal.ErrReplayMismatch),
		errors.Is(err, access.ErrResourceAuthorizationChanged),
		errors.Is(err, recycle.ErrPersonalContainerGrantInvalid):
		return &apperrors.AppError{
			Code: apperrors.ErrConflict, HTTPCode: http.StatusConflict,
			Message: "知识库或当前权限已变化，请刷新后重试",
			Details: map[string]any{"reason": "conflict"},
		}
	}
	return apperrors.NewServiceUnavailableError("知识库操作暂未完成，请保留操作标识后重试")
}

// PersonalKBReasonMessage returns the accurate Chinese reason for a typed
// personal knowledge-base qualification denial.
func PersonalKBReasonMessage(reason assetlifecycle.PersonalKBReason) string {
	switch reason {
	case assetlifecycle.KBReasonNotPersonalHome:
		return "仅本人个人空间中的知识库可使用回收站删除；企业或组织空间仍受组织资产保护"
	case assetlifecycle.KBReasonNotSolePersonalOwner:
		return "当前空间包含其他成员或权限归属，不能按个人知识库回收删除"
	case assetlifecycle.KBReasonAmbiguousHomeOwnership:
		return "无法确认该空间为本人独立个人空间，已保护知识资产"
	case assetlifecycle.KBReasonNotKBCreator:
		return "仅该个人知识库的创建者本人可执行回收删除"
	case assetlifecycle.KBReasonOtherPrivateOwner:
		return "该知识库受其他成员私有归属保护"
	case assetlifecycle.KBReasonUnsupportedKBType:
		return "当前仅支持普通文档型个人知识库的回收删除"
	case assetlifecycle.KBReasonOrganizationWorkspace:
		return "该空间已加入组织，仍受组织知识资产保护"
	case assetlifecycle.KBReasonSharedKBOrAgent:
		return "该知识库已被共享或关联智能体，请先解除共享后再操作"
	case assetlifecycle.KBReasonPublishedOrPolicyBound:
		return "该知识库已发布或受组织策略约束，仍受保护"
	case assetlifecycle.KBReasonManagedOrProtectedSource:
		return "该知识库包含来源同步或受保护来源文档，已保留资产"
	case assetlifecycle.KBReasonCoreProtectedOrOtherOwner:
		return "该知识库包含核心保护或其他成员知识资产"
	case assetlifecycle.KBReasonDocumentLimitExceeded:
		return "该知识库超过 200 份文档的可恢复整库操作上限，请先分批将文档移入回收站"
	case assetlifecycle.KBReasonDeletingInProgress:
		return "知识库中存在正在删除的文档，请稍后重试"
	case assetlifecycle.KBReasonLifecycleConflict:
		return "知识库中的部分文档生命周期正在变化，请刷新后重试"
	case assetlifecycle.KBReasonDocumentNotRecoverable:
		return "该知识库包含尚未解析完成、解析失败或仍有待处理任务的文档，无法保证整库可恢复，请先完成这些文档的解析后重试"
	case assetlifecycle.KBReasonEmbeddingModelUnavailable:
		return "该知识库使用的嵌入模型当前不可用（未就绪或已删除），无法保证整库可恢复，请先恢复或更换可用模型后重试"
	default:
		return "该知识库未满足个人知识库回收条件，已保护知识资产"
	}
}

// PersonalKBRecycleList lists retained personal containers for the live actor.
func (s *AssetLifecycleService) PersonalKBRecycleList(
	ctx context.Context, page, pageSize int,
) (*PersonalKBRecoveryPage, error) {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 100 {
		pageSize = 20
	}
	principal, ok := types.PrincipalFromContext(ctx)
	caller := types.CallerFromContext(ctx)
	if !ok || principal.Type != types.PrincipalWebUser || principal.ID == "" ||
		principal.ID != caller.UserID || caller.TenantID == 0 {
		return nil, access.ErrUnauthorized
	}
	if _, keyed := types.TenantAPIKeyScopeFromContext(ctx); keyed {
		return nil, access.ErrForbidden
	}
	var user struct {
		ID       string
		TenantID *uint64
		IsActive bool
	}
	if err := s.db.WithContext(ctx).Table("users").Select("id,tenant_id,is_active").
		Where("id=? AND deleted_at IS NULL", principal.ID).Take(&user).Error; err != nil || !user.IsActive {
		return nil, access.ErrUnauthorized
	}
	if user.TenantID == nil || *user.TenantID == 0 || *user.TenantID != caller.TenantID {
		return nil, personalKBRecycleForbidden(assetlifecycle.KBReasonNotPersonalHome)
	}
	var memberCount int64
	if err := s.db.WithContext(ctx).Unscoped().Table("tenant_members").Where("tenant_id=?", caller.TenantID).
		Count(&memberCount).Error; err != nil {
		return nil, err
	}
	if memberCount != 1 {
		return nil, personalKBRecycleForbidden(assetlifecycle.KBReasonNotSolePersonalOwner)
	}
	var activeOwner int64
	if err := s.db.WithContext(ctx).Table("tenant_members").
		Where("user_id=? AND tenant_id=? AND role='owner' AND status='active' AND deleted_at IS NULL",
			principal.ID, caller.TenantID).Count(&activeOwner).Error; err != nil {
		return nil, access.ErrForbidden
	}
	if activeOwner != 1 {
		return nil, personalKBRecycleForbidden(assetlifecycle.KBReasonNotSolePersonalOwner)
	}
	base := s.db.WithContext(ctx).Table("knowledge_base_trash_records r").
		Joins("JOIN knowledge_bases kb ON kb.id=r.knowledge_base_id AND kb.tenant_id=r.tenant_id").
		Where("r.restored_at IS NULL AND kb.deleted_at IS NOT NULL AND kb.tenant_id=? AND r.actor_id=?",
			caller.TenantID, principal.ID)
	var total int64
	if err := base.Count(&total).Error; err != nil {
		return nil, err
	}
	var rows []struct {
		ID              string
		KnowledgeBaseID string
		TenantID        uint64
		Name            string
		Reason          string
		TrashedAt       time.Time
		RestoredAt      *time.Time
		DocumentCount   int
		Status          string
	}
	if err := base.Select("r.id,r.knowledge_base_id,r.tenant_id,kb.name,r.reason," +
		"r.trashed_at,r.restored_at,r.document_count,r.status").
		Order("r.trashed_at DESC,r.id").Offset((page - 1) * pageSize).Limit(pageSize).
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	items := make([]PersonalKBRecoveryEntry, 0, len(rows))
	for _, row := range rows {
		items = append(items, PersonalKBRecoveryEntry{
			ID: row.ID, KnowledgeBaseID: row.KnowledgeBaseID, TenantID: row.TenantID,
			Name: row.Name, Reason: row.Reason, TrashedAt: row.TrashedAt,
			RestoredAt: row.RestoredAt, DocumentCount: row.DocumentCount,
			Status: row.Status, CanRestore: row.Status == "trashed" || row.Status == "restoring",
		})
	}
	return &PersonalKBRecoveryPage{Items: items, Total: total, Page: page, PageSize: pageSize}, nil
}

// PersonalKBRecycleHint reports whether a visible personal KB currently
// qualifies for the dedicated recoverable container deletion. The result is a
// UI hint only; the mutation re-evaluates live authority server-side.
func (s *AssetLifecycleService) PersonalKBRecycleHint(
	ctx context.Context, kbID string,
) (bool, int, error) {
	q, err := s.qualifyPersonalKB(ctx, s.db.WithContext(ctx), kbID, false, false)
	if err != nil {
		if reason, ok := assetlifecycle.PersonalKBQualificationReason(err); ok {
			switch reason {
			case assetlifecycle.KBReasonNotPersonalHome, assetlifecycle.KBReasonNotSolePersonalOwner,
				assetlifecycle.KBReasonAmbiguousHomeOwnership, assetlifecycle.KBReasonNotKBCreator,
				assetlifecycle.KBReasonOtherPrivateOwner, assetlifecycle.KBReasonUnsupportedKBType,
				assetlifecycle.KBReasonOrganizationWorkspace, assetlifecycle.KBReasonSharedKBOrAgent,
				assetlifecycle.KBReasonPublishedOrPolicyBound, assetlifecycle.KBReasonManagedOrProtectedSource,
				assetlifecycle.KBReasonCoreProtectedOrOtherOwner, assetlifecycle.KBReasonDocumentLimitExceeded,
				assetlifecycle.KBReasonDeletingInProgress, assetlifecycle.KBReasonLifecycleConflict,
				assetlifecycle.KBReasonDocumentNotRecoverable, assetlifecycle.KBReasonEmbeddingModelUnavailable:
				return false, 0, nil
			}
		}
		if errors.Is(err, access.ErrUnauthorized) || errors.Is(err, access.ErrForbidden) ||
			errors.Is(err, gorm.ErrRecordNotFound) {
			return false, 0, nil
		}
		return false, 0, err
	}
	return true, len(q.Documents), nil
}

// PersonalKBRestore restores a qualified personal knowledge-base container.
// The durable restoring state is committed before file verification; the KB
// remains deleted/invisible until final publication commits atomically.
func (s *AssetLifecycleService) PersonalKBRestore(
	ctx context.Context, request PersonalKBRestoreRequest,
) (*PersonalKBOperationResult, error) {
	if s == nil || s.db == nil || request.RecordID == "" || len(request.RecordID) > 64 {
		return nil, ErrInvalidAssetRequest
	}
	operation, err := assetOperationID(request.OperationID)
	if err != nil {
		return nil, err
	}
	ctx = types.WithLegacyReadScope(ctx)
	principal, ok := types.PrincipalFromContext(ctx)
	caller := types.CallerFromContext(ctx)
	if !ok || principal.Type != types.PrincipalWebUser || principal.ID == "" ||
		principal.ID != caller.UserID || caller.TenantID == 0 || types.IsSyntheticUserID(principal.ID) {
		return nil, access.ErrUnauthorized
	}
	if _, keyed := types.TenantAPIKeyScopeFromContext(ctx); keyed {
		return nil, access.ErrForbidden
	}
	var pre personalKBRestoreRecord
	if err := s.db.WithContext(ctx).Table("knowledge_base_trash_records").
		Select("id,tenant_id,knowledge_base_id,actor_id,status,document_count,snapshot,manifest,"+
			"manifest_digest,grant_id,kb_updated_at,trashed_at,restored_at").
		Where("id=?", request.RecordID).Take(&pre).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, access.ErrForbidden
		}
		return nil, err
	}
	if pre.TenantID == 0 || pre.RestoredAt != nil {
		if pre.RestoredAt != nil {
			if pre.ActorID != principal.ID || caller.TenantID != pre.TenantID {
				return nil, access.ErrForbidden
			}
			if _, err := s.qualifyPersonalKBOwner(
				ctx, s.db.WithContext(ctx), principal.ID, pre.KnowledgeBaseID, false, false); err != nil {
				return nil, err
			}
			return &PersonalKBOperationResult{
				KnowledgeBaseID: pre.KnowledgeBaseID, RecordID: pre.ID,
				Status: "restored", DocumentCount: pre.DocumentCount,
			}, nil
		}
		return nil, access.ErrForbidden
	}
	window, err := personalKBPolicyWindow(s.db.WithContext(ctx), pre.TenantID, pre.KnowledgeBaseID, pre.TrashedAt)
	if err != nil {
		return nil, err
	}
	if err := s.personalKRRestoreReplayCheck(
		ctx, pre.TenantID, pre.KnowledgeBaseID, pre.ActorID, pre.TrashedAt, principal.ID); err != nil {
		return nil, err
	}
	var manifest []personalKBDocManifest
	if err := json.Unmarshal([]byte(pre.Manifest), &manifest); err != nil {
		return nil, recycle.ErrIncomplete
	}
	var snapshot struct {
		Base      personalKBBase       `json:"base"`
		Documents []personalKBDocument `json:"documents"`
		KBUpdated time.Time            `json:"kb_updated_at"`
	}
	if err := json.Unmarshal([]byte(pre.Snapshot), &snapshot); err != nil {
		return nil, recycle.ErrIncomplete
	}
	if snapshot.Base.TenantID != pre.TenantID || snapshot.Base.KnowledgeBaseID != pre.KnowledgeBaseID ||
		snapshot.Base.OwnerID != pre.ActorID || len(snapshot.Documents) != len(manifest) ||
		len(manifest) != pre.DocumentCount ||
		(!pre.KBUpdatedAt.IsZero() && !snapshot.KBUpdated.Equal(pre.KBUpdatedAt)) {
		return nil, recycle.ErrIncomplete
	}
	for i := range manifest {
		if manifest[i].DocumentID != snapshot.Documents[i].ID {
			return nil, recycle.ErrIncomplete
		}
	}
	if err := verifyPersonalContainerEvidence(s.db.WithContext(ctx), &pre, snapshot.Documents, manifest); err != nil {
		return nil, err
	}

	// Phase A: durably enter restoring (KB remains deleted/invisible) and move
	// each bound document lifecycle to restoring through the existing journal
	// primitive. A later retry re-enters idempotently without any intermediate
	// visibility before Phase C publishes atomically.
	restoreActor := principal.ID
	restoreAdmin := false
	if adminID, ok, adminErr := livePersonalKBRestoreAdmin(
		ctx, s.db.WithContext(ctx), false); adminErr == nil && ok && adminID == principal.ID {
		restoreAdmin = true
	}
	alreadyRestored := false
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockPersonalKBTenant(tx, pre.TenantID); err != nil {
			return err
		}
		var record struct {
			Status     string
			RestoredAt *time.Time
		}
		if err := tx.Table("knowledge_base_trash_records").Select("status,restored_at").
			Where("id=? AND tenant_id=?", pre.ID, pre.TenantID).Take(&record).Error; err != nil {
			return err
		}
		if record.RestoredAt != nil {
			alreadyRestored = true
			return nil
		}
		currentWindow, err := personalKBPolicyWindow(tx, pre.TenantID, pre.KnowledgeBaseID, pre.TrashedAt)
		if err != nil {
			return err
		}
		if err := personalKBRestoreAuthority(ctx, tx, pre.TenantID, pre.KnowledgeBaseID,
			pre.ActorID, principal.ID, currentWindow); err != nil {
			return err
		}
		restoreAdmin = restoreAdmin || currentWindow == assetlifecycle.AdminWindow
		window = currentWindow
		var kbDeleted *time.Time
		if err := tx.Table("knowledge_bases").Select("deleted_at").
			Where("id=? AND tenant_id=?", pre.KnowledgeBaseID, pre.TenantID).Scan(&kbDeleted).Error; err != nil {
			return err
		}
		if kbDeleted == nil {
			return fmt.Errorf("%w: restore requires deleted KB container", journal.ErrConflict)
		}
		enteredRestoring := false
		if record.Status == "trashed" {
			if err := tx.Table("knowledge_base_trash_records").
				Where("id=? AND tenant_id=? AND status='trashed' AND restored_at IS NULL", pre.ID, pre.TenantID).
				Updates(map[string]any{
					"status":       "restoring",
					"restoring_at": time.Now().UTC().Truncate(time.Microsecond),
				}).Error; err != nil {
				return err
			}
			enteredRestoring = true
		} else if record.Status != "restoring" {
			return journal.ErrConflict
		}
		var links []struct {
			KnowledgeID      string
			KnowledgeTrashID string
		}
		if err := tx.Table("knowledge_base_trash_documents").
			Select("knowledge_id,knowledge_trash_record_id AS knowledge_trash_id").
			Where("base_trash_record_id=? AND tenant_id=?", pre.ID, pre.TenantID).Find(&links).Error; err != nil {
			return err
		}
		proofCtx := personalContainerRestoreProofContext(ctx, pre.TenantID, pre.KnowledgeBaseID, pre.ActorID, pre.ID)
		store := recycle.New(tx)
		for _, link := range links {
			var life journal.Record
			lifeErr := tx.Where("tenant_id=? AND knowledge_id=?", pre.TenantID, link.KnowledgeID).Take(&life).Error
			if lifeErr != nil {
				return lifeErr
			}
			if life.State == assetlifecycle.Restoring {
				continue
			}
			if life.State != assetlifecycle.Trashed {
				return journal.ErrConflict
			}
			command := recycle.RestoreCommand{
				TenantID: pre.TenantID, KBID: pre.KnowledgeBaseID,
				ActorID: principal.ID, RecordID: link.KnowledgeTrashID, OperationID: operation,
				ExpectedVersion: life.Version, ContainerRecordID: pre.ID,
				EnterpriseRestoreAdministrator: restoreAdmin || window == assetlifecycle.AdminWindow,
			}
			if _, err := store.BeginRestore(proofCtx, command); err != nil {
				return fmt.Errorf("begin restore doc=%s version=%d state=%s: %w",
					link.KnowledgeID, life.Version, life.State, err)
			}
		}
		if enteredRestoring {
			if err := s.writePersonalKBAudit(ctx, tx, pre.TenantID, pre.KnowledgeBaseID,
				principal.ID, personalKBContainerRestoring, pre.ID, pre.DocumentCount, operation); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		s.recordPersonalRestoreFailure(ctx, pre.TenantID, pre.ID, operation, restoreActor, err)
		return nil, err
	}
	if alreadyRestored {
		return &PersonalKBOperationResult{
			KnowledgeBaseID: pre.KnowledgeBaseID, RecordID: pre.ID,
			Status: "restored", DocumentCount: pre.DocumentCount,
		}, nil
	}
	// Phase B: bounded preflight verification outside final DB lock. This reads
	// the exact persisted snapshot/manifest and rechecks provider bytes and
	// recovery model/chunk evidence. It requires a live resource restore grant.
	// Once durable restoring state commits, fence background work from serving
	// this hidden container during the bounded preflight. Dispatch is best-effort
	// and the DB guards remain authoritative.
	_ = drainAssetTaskCancellations(ctx, s.db, s.inspector, nil)
	dispatchAssetWikiRepairs(ctx, s.db, s.task)
	preRoute, err := s.collectPersonalRestorePreflight(ctx, &pre, manifest, snapshot.Documents, window)
	if err != nil {
		s.recordPersonalRestoreFailure(ctx, pre.TenantID, pre.ID, operation, restoreActor, err)
		return nil, s.personalRestoreFailure(err)
	}
	// Phase C: final atomic transaction.
	result := &PersonalKBOperationResult{
		KnowledgeBaseID: pre.KnowledgeBaseID, RecordID: pre.ID,
		Status: "restoring", DocumentCount: pre.DocumentCount,
	}
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockPersonalKBTenant(tx, pre.TenantID); err != nil {
			return err
		}
		currentWindow, windowErr := personalKBPolicyWindow(tx, pre.TenantID, pre.KnowledgeBaseID, pre.TrashedAt)
		if windowErr != nil {
			return windowErr
		}
		if windowErr := personalKBRestoreAuthority(ctx, tx, pre.TenantID, pre.KnowledgeBaseID,
			pre.ActorID, principal.ID, currentWindow); windowErr != nil {
			return windowErr
		}
		window = currentWindow
		var record struct {
			Status          string
			RestoredAt      *time.Time
			KnowledgeBaseID string
			TenantID        uint64
			ActorID         string
		}
		if err := tx.Table("knowledge_base_trash_records").
			Select("status,restored_at,knowledge_base_id,tenant_id,actor_id").
			Where("id=? AND tenant_id=?", pre.ID, pre.TenantID).Take(&record).Error; err != nil {
			return err
		}
		if record.RestoredAt != nil {
			result.Status = "restored"
			return nil
		}
		if record.Status != "restoring" || record.KnowledgeBaseID != pre.KnowledgeBaseID ||
			record.TenantID != pre.TenantID {
			return fmt.Errorf("%w: restore record state %s", journal.ErrConflict, record.Status)
		}
		// Recheck the original owner's current personal qualification. Revoking
		// owner/member/home or adding organization/share/publication blocks the
		// restore even if a stale request still holds the record ID.
		if _, err := s.qualifyPersonalKBOwner(ctx, tx, pre.ActorID, pre.KnowledgeBaseID, true, true); err != nil {
			return err
		}
		var kb struct {
			ID        string
			TenantID  uint64
			DeletedAt *time.Time
			UpdatedAt time.Time
		}
		if err := tx.Table("knowledge_bases").Select("id,tenant_id,deleted_at,updated_at").
			Where("id=? AND tenant_id=?", pre.KnowledgeBaseID, pre.TenantID).Take(&kb).Error; err != nil {
			return fmt.Errorf("%w: restore kb lookup: %v", journal.ErrConflict, err)
		}
		if kb.DeletedAt == nil || (!snapshot.KBUpdated.IsZero() && !kb.UpdatedAt.Equal(snapshot.KBUpdated)) {
			return fmt.Errorf("%w: restore kb state deleted=%v updated=%v snapshot=%v",
				journal.ErrConflict, kb.DeletedAt != nil, kb.UpdatedAt, snapshot.KBUpdated)
		}
		links := map[string]string{}
		var linkRows []struct {
			KnowledgeID      string
			KnowledgeTrashID string
		}
		if err := tx.Table("knowledge_base_trash_documents").
			Select("knowledge_id,knowledge_trash_record_id AS knowledge_trash_id").
			Where("base_trash_record_id=? AND tenant_id=?", pre.ID, pre.TenantID).
			Order("ordinal").Find(&linkRows).Error; err != nil {
			return err
		}
		if len(linkRows) != len(manifest) {
			return fmt.Errorf("%w: restore links %d != %d", journal.ErrConflict, len(linkRows), len(manifest))
		}
		for _, link := range linkRows {
			links[link.KnowledgeID] = link.KnowledgeTrashID
		}
		proofCtx := personalContainerRestoreProofContext(ctx, pre.TenantID, pre.KnowledgeBaseID, pre.ActorID, pre.ID)
		store := recycle.New(tx)
		restoredKnowledgeIDs := make([]string, 0, len(manifest))
		for i := range manifest {
			doc := snapshot.Documents[i]
			recID, ok := links[doc.ID]
			if !ok || recID != preRoute[doc.ID].RecordID {
				return fmt.Errorf("%w: restore link mismatch %s", journal.ErrConflict, doc.ID)
			}
			var trashRecord recycle.TrashRecord
			if err := tx.Where("id=? AND tenant_id=? AND knowledge_base_id=? AND knowledge_id=?",
				recID, pre.TenantID, pre.KnowledgeBaseID, doc.ID).Take(&trashRecord).Error; err != nil {
				return err
			}
			if trashRecord.RestoredAt != nil {
				continue
			}
			var original struct {
				RecoveryMetadata assetRecoveryMetadata `json:"recovery_metadata"`
				TenantID         uint64                `json:"tenantid"`
			}
			if err := json.Unmarshal([]byte(trashRecord.Snapshot), &original); err != nil {
				return recycle.ErrIncomplete
			}
			var row types.Knowledge
			lockRowSQL := "SELECT * FROM knowledges WHERE id=? AND tenant_id=? AND knowledge_base_id=?"
			if tx.Name() == "postgres" {
				lockRowSQL += " FOR UPDATE"
			}
			if err := tx.Raw(lockRowSQL,
				doc.ID, pre.TenantID, pre.KnowledgeBaseID).Scan(&row).Error; err != nil {
				return err
			}
			if row.ID == "" || row.TenantID != pre.TenantID || row.KnowledgeBaseID != pre.KnowledgeBaseID {
				return access.ErrForbidden
			}
			if !row.UpdatedAt.Equal(doc.UpdatedAt) ||
				row.FileHash != doc.FileHash || row.FilePath != doc.FilePath ||
				row.ParseStatus != doc.ParseStatus || row.EnableStatus != doc.EnableStatus ||
				!strings.EqualFold(row.Channel, doc.Channel) ||
				!samePersonalJSON(row.Metadata, doc.Metadata) {
				return fmt.Errorf("%w: restore doc drift %s row=%v doc=%v",
					journal.ErrConflict, doc.ID, row.UpdatedAt, doc.UpdatedAt)
			}
			var life journal.Record
			if err := tx.Table("knowledge_asset_lifecycles").
				Where("tenant_id=? AND knowledge_id=?", pre.TenantID, doc.ID).
				Take(&life).Error; err != nil {
				return err
			}
			if life.State != assetlifecycle.Trashed && life.State != assetlifecycle.Restoring {
				return fmt.Errorf("%w: restore life state %s", journal.ErrConflict, life.State)
			}
			ref := access.ResourceRef{TenantID: pre.TenantID, KBID: pre.KnowledgeBaseID, KnowledgeID: doc.ID}
			authorizer := access.NewResourceAuthorizer(s.transactionLoader(tx))
			grant, err := authorizer.AuthorizeBatch(proofCtx, types.ResourceRestore, []access.ResourceRef{ref})
			if err != nil {
				return err
			}
			receipts := preRoute[doc.ID].Resources
			if err := verifyPersonalRestoreLocked(
				tx, pre.TenantID, pre.KnowledgeBaseID, doc.ID, receipts, doc.ResourceFingerprint); err != nil {
				return err
			}
			if err := grant.Require(proofCtx, types.ResourceRestore, []access.ResourceRef{ref}); err != nil {
				return err
			}
			current, err := captureAssetRecovery(tx, row)
			if err != nil {
				return err
			}
			if !personalRecoveryMatches(original.RecoveryMetadata, current) {
				return recycle.ErrRebuildRequired
			}
			if err := restoreAssetTags(tx, row, original.RecoveryMetadata.Tags); err != nil {
				return err
			}
			command := recycle.RestoreCommand{
				TenantID: pre.TenantID, KBID: pre.KnowledgeBaseID,
				ActorID: principal.ID, RecordID: recID, OperationID: operation,
				ExpectedVersion: life.Version, ContainerRecordID: pre.ID,
				ManifestDigest: preRoute[doc.ID].ManifestDigest, IndexesVerified: true,
				EnterpriseRestoreAdministrator: restoreAdmin || window == assetlifecycle.AdminWindow,
			}
			if life.State == assetlifecycle.Trashed {
				if _, err := store.BeginRestore(proofCtx, command); err != nil {
					return err
				}
				command.ExpectedVersion++
			} else if life.State != assetlifecycle.Restoring {
				return journal.ErrConflict
			}
			if _, err := authorizer.AuthorizeBatch(
				proofCtx, types.ResourceRestore, []access.ResourceRef{ref}); err != nil {
				return err
			}
			if _, err := store.FinishRestore(proofCtx, command); err != nil {
				return fmt.Errorf("finish restore doc=%s version=%d state=%s: %w",
					doc.ID, life.Version, life.State, err)
			}
			restoredKnowledgeIDs = append(restoredKnowledgeIDs, doc.ID)
			if err := writeAssetLifecycleAudit(proofCtx, tx, pre.TenantID, pre.KnowledgeBaseID,
				AssetOperationResult{doc.ID, recID, assetlifecycle.Active, command.ExpectedVersion + 1},
				types.AuditActionKnowledgeRestored); err != nil {
				return err
			}
		}
		kbUpd := tx.Table("knowledge_bases").
			Where("id=? AND tenant_id=? AND deleted_at IS NOT NULL", pre.KnowledgeBaseID, pre.TenantID).
			Update("deleted_at", nil)
		if kbUpd.Error != nil || kbUpd.RowsAffected != 1 {
			return fmt.Errorf("%w: restore kb publish rows=%d err=%v",
				journal.ErrConflict, kbUpd.RowsAffected, kbUpd.Error)
		}
		// Reconcile retained Wiki pages only after the parent KB is visible to
		// the proof dependency query. The transaction keeps it invisible until
		// every verification and reconciliation step commits.
		for _, knowledgeID := range restoredKnowledgeIDs {
			if err := repository.ReconcileRestoredAssetWiki(
				proofCtx, tx, pre.TenantID, pre.KnowledgeBaseID, knowledgeID); err != nil {
				return err
			}
		}
		containerUpd := tx.Table("knowledge_base_trash_records").
			Where("id=? AND tenant_id=? AND status='restoring'", pre.ID, pre.TenantID).
			Updates(map[string]any{
				"status":      "restored",
				"restored_at": time.Now().UTC().Truncate(time.Microsecond),
			})
		if containerUpd.Error != nil || containerUpd.RowsAffected != 1 {
			return fmt.Errorf("%w: restore container publish rows=%d err=%v",
				journal.ErrConflict, containerUpd.RowsAffected, containerUpd.Error)
		}
		if err := tx.Table("knowledge_base_recovery_attempts").Create(map[string]any{
			"id": uuid.NewString(), "tenant_id": pre.TenantID, "base_trash_record_id": pre.ID,
			"operation_id": operation, "actor_id": restoreActor, "stage": "restore",
			"outcome": "succeeded", "reason_code": "restored", "created_at": time.Now().UTC(),
		}).Error; err != nil {
			return err
		}
		if err := s.writePersonalKBAudit(ctx, tx, pre.TenantID, pre.KnowledgeBaseID,
			restoreActor, personalKBContainerRestored, pre.ID, len(manifest), operation); err != nil {
			return err
		}
		result.Status = "restored"
		return nil
	})
	if err != nil {
		s.recordPersonalRestoreFailure(ctx, pre.TenantID, pre.ID, operation, restoreActor, err)
		return nil, s.personalRestoreFailure(err)
	}
	_ = drainAssetTaskCancellations(ctx, s.db, s.inspector, nil)
	dispatchAssetWikiRepairs(ctx, s.db, s.task)
	return result, nil
}

type personalKBRestoreRecord struct {
	ID              string
	TenantID        uint64
	KnowledgeBaseID string
	ActorID         string
	Status          string
	DocumentCount   int
	Snapshot        string
	Manifest        string
	ManifestDigest  string
	GrantID         string
	KBUpdatedAt     time.Time
	TrashedAt       time.Time
	RestoredAt      *time.Time
}

// verifyPersonalContainerEvidence rechecks the server-issued container grant
// and exact manifest digest before the restore may enter its restoring phase.
func verifyPersonalContainerEvidence(db *gorm.DB, pre *personalKBRestoreRecord,
	docs []personalKBDocument, manifest []personalKBDocManifest,
) error {
	if pre == nil || pre.ID == "" || pre.GrantID == "" || pre.ManifestDigest == "" ||
		pre.ActorID == "" || pre.KnowledgeBaseID == "" || pre.TenantID == 0 ||
		len(docs) != len(manifest) || len(docs) != pre.DocumentCount {
		return recycle.ErrIncomplete
	}
	var grant struct {
		ID                  string
		TenantID            uint64
		KnowledgeBaseID     string
		OwnerID             string
		KBUpdatedAt         time.Time
		QualificationDigest string
		ManifestDigest      string
		DocumentCount       int
	}
	if err := db.Table("knowledge_base_personal_recovery_grants").
		Select("id,tenant_id,knowledge_base_id,owner_id,kb_updated_at,qualification_digest,"+
			"manifest_digest,document_count").
		Where("id=? AND tenant_id=? AND knowledge_base_id=? AND owner_id=?",
			pre.GrantID, pre.TenantID, pre.KnowledgeBaseID, pre.ActorID).Take(&grant).Error; err != nil {
		return recycle.ErrIncomplete
	}
	if grant.ID != pre.GrantID || grant.TenantID != pre.TenantID || grant.KnowledgeBaseID != pre.KnowledgeBaseID ||
		grant.OwnerID != pre.ActorID || grant.DocumentCount != pre.DocumentCount ||
		grant.QualificationDigest == "" || grant.ManifestDigest != pre.ManifestDigest ||
		(!pre.KBUpdatedAt.IsZero() && !grant.KBUpdatedAt.Equal(pre.KBUpdatedAt)) {
		return recycle.ErrIncomplete
	}
	selections := make([]recycle.Selection, 0, len(docs))
	for i := range docs {
		doc := docs[i]
		if i >= len(manifest) || manifest[i].DocumentID != doc.ID {
			return recycle.ErrIncomplete
		}
		selections = append(selections, recycle.Selection{
			ID: doc.ID, Version: doc.Version, UpdatedAt: doc.UpdatedAt,
			Resources:          toRecycleReceipts(doc.Resources),
			PermissionSnapshot: clonePersonalRaw(manifest[i].PermissionSnap),
			RecoveryMetadata:   clonePersonalRaw(manifest[i].Recovery),
		})
	}
	digest, err := recycle.PersonalContainerManifestDigest(pre.TenantID, pre.KnowledgeBaseID, pre.ActorID, selections)
	if err != nil || digest != pre.ManifestDigest || digest != grant.ManifestDigest {
		return recycle.ErrIncomplete
	}
	return nil
}

type personalRestoreRoute struct {
	RecordID       string
	ManifestDigest string
	Resources      []recycle.ResourceReceipt
}

func (s *AssetLifecycleService) personalRestoreFailure(err error) error {
	if _, ok := assetlifecycle.PersonalKBQualificationReason(err); ok {
		return errors.Join(assetlifecycle.ErrPersonalKBRestoringIncomplete, err)
	}
	return errors.Join(assetlifecycle.ErrPersonalKBRestoringIncomplete, err)
}

func (s *AssetLifecycleService) recordPersonalRestoreFailure(
	ctx context.Context, tenant uint64, recordID, operation, actor string, cause error,
) {
	code := "restore_failed"
	switch {
	case errors.Is(cause, access.ErrForbidden), errors.Is(cause, access.ErrUnauthorized):
		code = "permission_denied"
	case errors.Is(cause, recycle.ErrIncomplete):
		code = "incomplete_manifest"
	case errors.Is(cause, recycle.ErrRebuildRequired):
		code = "rebuild_required"
	case errors.Is(cause, journal.ErrConflict), errors.Is(cause, access.ErrResourceAuthorizationChanged):
		code = "conflict"
	default:
		if reason, ok := assetlifecycle.PersonalKBQualificationReason(cause); ok {
			code = string(reason)
		}
	}
	_ = s.db.WithContext(context.WithoutCancel(ctx)).Table("knowledge_base_recovery_attempts").Create(map[string]any{
		"id": uuid.NewString(), "tenant_id": tenant, "base_trash_record_id": recordID,
		"operation_id": operation, "actor_id": actor, "stage": "restore",
		"outcome": "failed", "reason_code": code, "created_at": time.Now().UTC(),
	}).Error
}

func (s *AssetLifecycleService) personalKRRestoreReplayCheck(
	ctx context.Context, tenant uint64, kb, owner string, trashedAt time.Time, actorID string,
) error {
	window, err := personalKBPolicyWindow(s.db.WithContext(ctx), tenant, kb, trashedAt)
	if err != nil {
		return err
	}
	return personalKBRestoreAuthority(ctx, s.db.WithContext(ctx), tenant, kb, owner, actorID, window)
}

func (s *AssetLifecycleService) collectPersonalRestorePreflight(
	ctx context.Context, pre *personalKBRestoreRecord,
	manifest []personalKBDocManifest, docs []personalKBDocument, window assetlifecycle.RestoreWindow,
) (map[string]personalRestoreRoute, error) {
	if err := personalKBRestoreAuthority(ctx, s.db.WithContext(ctx), pre.TenantID, pre.KnowledgeBaseID,
		pre.ActorID, principalIDFromContext(ctx), window); err != nil {
		return nil, err
	}
	var linkRows []struct {
		KnowledgeID      string
		KnowledgeTrashID string
	}
	if err := s.db.WithContext(ctx).Table("knowledge_base_trash_documents").
		Select("knowledge_id,knowledge_trash_record_id AS knowledge_trash_id").
		Where("base_trash_record_id=? AND tenant_id=?", pre.ID, pre.TenantID).
		Order("ordinal").Find(&linkRows).Error; err != nil {
		return nil, err
	}
	if len(linkRows) != len(manifest) || len(docs) != len(manifest) {
		return nil, recycle.ErrIncomplete
	}
	links := map[string]string{}
	for _, link := range linkRows {
		links[link.KnowledgeID] = link.KnowledgeTrashID
	}
	proofCtx := personalContainerRestoreProofContext(ctx, pre.TenantID, pre.KnowledgeBaseID, pre.ActorID, pre.ID)
	authorizer := access.NewResourceAuthorizer(s.access)
	routes := map[string]personalRestoreRoute{}
	for i := range docs {
		doc := docs[i]
		recID := links[doc.ID]
		if recID == "" {
			return nil, recycle.ErrIncomplete
		}
		var trashRecord recycle.TrashRecord
		if err := s.db.WithContext(ctx).Where("id=? AND tenant_id=? AND knowledge_base_id=? AND knowledge_id=?",
			recID, pre.TenantID, pre.KnowledgeBaseID, doc.ID).Take(&trashRecord).Error; err != nil {
			return nil, recycle.ErrIncomplete
		}
		manifestReceipts, err := personalKBReceipts(json.RawMessage(trashRecord.Manifest))
		if err != nil {
			return nil, err
		}
		containerReceipts := toRecycleReceipts(manifest[i].Resources)
		manifestDigestExpected, err := personalKBReceiptDigest(manifestReceipts)
		if err != nil {
			return nil, err
		}
		containerDigest, err := personalKBReceiptDigest(containerReceipts)
		if err != nil || manifestDigestExpected != containerDigest {
			return nil, fmt.Errorf("%w: preflight receipt digest %s expected=%s got=%s",
				journal.ErrConflict, doc.ID, manifestDigestExpected, containerDigest)
		}
		ref := access.ResourceRef{TenantID: pre.TenantID, KBID: pre.KnowledgeBaseID, KnowledgeID: doc.ID}
		grant, err := authorizer.AuthorizeBatch(proofCtx, types.ResourceRestore, []access.ResourceRef{ref})
		if err != nil {
			return nil, fmt.Errorf("preflight authorize %s: %w", doc.ID, err)
		}
		var row types.Knowledge
		if err := s.db.WithContext(ctx).Raw(
			"SELECT * FROM knowledges WHERE id=? AND tenant_id=? AND knowledge_base_id=?",
			doc.ID, pre.TenantID, pre.KnowledgeBaseID).Scan(&row).Error; err != nil {
			return nil, err
		}
		if row.ID == "" {
			return nil, access.ErrForbidden
		}
		receipts, err := s.protectAssetManifest(
			proofCtx, s.db.WithContext(ctx), grant, types.ResourceRestore, ref, row, manifestReceipts)
		if err != nil {
			return nil, fmt.Errorf("preflight manifest %s: %w", doc.ID, err)
		}
		var preResources []types.StoredResource
		if err := s.db.WithContext(ctx).Raw(`SELECT DISTINCT r.* FROM resources r
JOIN resource_bindings b ON b.resource_id=r.id
WHERE b.tenant_id=? AND b.owner_type='knowledge' AND b.owner_id=? ORDER BY r.id`, pre.TenantID, doc.ID).
			Scan(&preResources).Error; err != nil {
			return nil, err
		}
		preFingerprint, err := personalResourceRowsFingerprint(preResources)
		if err != nil || manifest[i].ResourceFingerprint == "" || preFingerprint != manifest[i].ResourceFingerprint {
			return nil, fmt.Errorf("preflight fingerprint %s: %w", doc.ID, recycle.ErrIncomplete)
		}
		var snap struct {
			RecoveryMetadata   assetRecoveryMetadata `json:"recovery_metadata"`
			PermissionSnapshot json.RawMessage       `json:"permission_snapshot"`
		}
		if err := json.Unmarshal([]byte(trashRecord.Snapshot), &snap); err != nil {
			return nil, recycle.ErrIncomplete
		}
		if len(manifest[i].Recovery) > 0 && json.Unmarshal(manifest[i].Recovery, &assetRecoveryMetadata{}) != nil {
			return nil, recycle.ErrIncomplete
		}
		if !samePersonalJSON(manifest[i].PermissionSnap, snap.PermissionSnapshot) ||
			!samePersonalJSON(manifest[i].Recovery, mustPersonalJSON(snap.RecoveryMetadata)) {
			return nil, fmt.Errorf("preflight snapshot mismatch %s: %w", doc.ID, journal.ErrConflict)
		}
		current, err := captureAssetRecovery(s.db.WithContext(ctx), row)
		if err != nil {
			return nil, err
		}
		if !personalRecoveryMatches(snap.RecoveryMetadata, current) {
			return nil, fmt.Errorf("preflight recovery %s: %w", doc.ID, recycle.ErrRebuildRequired)
		}
		digestBytes := sha256.Sum256([]byte(trashRecord.Manifest))
		digest := hex.EncodeToString(digestBytes[:])
		routes[doc.ID] = personalRestoreRoute{RecordID: recID, ManifestDigest: digest, Resources: receipts}
	}
	return routes, nil
}

func (s *AssetLifecycleService) writePersonalKBAudit(
	ctx context.Context, tx *gorm.DB, tenant uint64, kb, actor string, action types.AuditAction,
	recordID string, count int, operation string,
) error {
	actorRole := string(types.TenantRoleOwner)
	if adminID, ok, _ := livePersonalKBRestoreAdmin(ctx, tx, false); ok && adminID == actor {
		actorRole = "system_admin"
	}
	details, _ := json.Marshal(map[string]any{
		"record_id": recordID, "document_count": count, "operation_id": operation, "scope": "personal_kb_container",
	})
	return NewAuditLogService(repository.NewAuditLogRepository(tx)).Log(ctx, &types.AuditLog{
		TenantID: tenant, ActorUserID: actor, ActorRole: actorRole,
		Action: action, ScopeType: "knowledge_base", ScopeID: kb,
		TargetType: "knowledge_base", TargetID: kb,
		Outcome: types.AuditOutcomeSuccess, Details: types.JSON(details),
	})
}

func principalIDFromContext(ctx context.Context) string {
	principal, ok := types.PrincipalFromContext(ctx)
	if !ok {
		return ""
	}
	return principal.ID
}
