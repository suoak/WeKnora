package repository

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/journal"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ReparseCleanupSnapshot contains no source contents. A changed source, status,
// accounting basis or pending counter cannot settle an older cleanup.
func ReparseCleanupSnapshot(k *types.Knowledge) string {
	if k == nil {
		return ""
	}
	b, _ := json.Marshal([]any{
		k.TenantID, k.KnowledgeBaseID, k.ID, k.FilePath, k.FileHash, k.FileSize, k.StorageSize,
		k.EmbeddingModelID, k.ParseStatus, k.EnableStatus, k.PendingSubtasksCount, k.Metadata,
	})
	d := sha256.Sum256(b)
	return hex.EncodeToString(d[:])
}

func reparseGeneration(tx *gorm.DB, kid string, attempt int) error {
	var spans []types.KnowledgeProcessingSpan
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("knowledge_id=?", kid).Order("id").
		Find(&spans).Error; err != nil {
		return err
	}
	return reparseGenerationRows(spans, attempt)
}

// Shared by locked admission and the advisory, metadata-only check.
func reparseGenerationRows(spans []types.KnowledgeProcessingSpan, attempt int) error {
	latestAttempt, roots := 0, 0
	for _, span := range spans {
		if span.Attempt == attempt {
			// Only known terminal outcomes establish a quiet generation. A
			// failed or cancelled span is a completed outcome of this attempt;
			// pending/running work and unknown strings remain unsafe.
			switch span.Status {
			case types.SpanStatusDone, types.SpanStatusSkipped,
				types.SpanStatusFailed, types.SpanStatusCancelled:
			default:
				return types.ErrReparseCleanupReview
			}
		}
		if span.Attempt > latestAttempt {
			latestAttempt = span.Attempt
		}
		if span.Attempt == attempt && span.Kind == types.SpanKindRoot && span.ParentSpanID == "" {
			roots++
		}
	}
	if attempt <= 0 || latestAttempt != attempt || roots != 1 {
		return types.ErrReparseCleanupReview
	}
	return nil
}

func reparseCleanupDocument(
	ctx context.Context,
	tx *gorm.DB,
	expected *types.Knowledge,
	attempt int,
) (*types.Knowledge, error) {
	k, err := reparseAuthorizedDocument(ctx, tx, expected)
	if err != nil {
		return nil, err
	}
	if ReparseCleanupSnapshot(k) != ReparseCleanupSnapshot(expected) {
		return nil, types.ErrReparseCleanupReview
	}
	if err := reparseGeneration(tx, k.ID, attempt); err != nil {
		return nil, err
	}
	return k, nil
}

func reparseAuthorizedDocument(ctx context.Context, tx *gorm.DB, expected *types.Knowledge) (*types.Knowledge, error) {
	if expected == nil || expected.TenantID == 0 || expected.ID == "" || expected.KnowledgeBaseID == "" {
		return nil, types.ErrReparseCleanupReview
	}
	// KB/group precedes the document, span rows and original operations.
	if tx.Name() == "postgres" {
		if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?,0))", "reparse:"+
			expected.KnowledgeBaseID).Error; err != nil {
			return nil, err
		}
	}
	var kb types.KnowledgeBase
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("id=? AND tenant_id=?", expected.KnowledgeBaseID, expected.TenantID).Take(&kb).Error; err != nil {
		return nil, err
	}
	if err := access.RequireKBWrite(ctx, &kb); err != nil {
		return nil, err
	}
	// This initial protocol supports a current ordinary web member in its
	// own tenant only. Shared/API/worker grants need their own live adapter;
	// a cached grant or role string cannot authorize destructive cleanup.
	user := types.PrivateKBReadUser(ctx)
	caller := types.CallerFromContext(ctx)
	if user == "" || caller.TenantID != kb.TenantID {
		return nil, types.ErrReparseCleanupReview
	}
	var actor types.User
	if err := tx.Select("id", "is_active").Clauses(clause.Locking{Strength: "SHARE"}).
		Where("id=? AND is_active=true", user).Take(&actor).Error; err != nil {
		return nil, err
	}
	var member types.TenantMember
	if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).
		Where("user_id=? AND tenant_id=? AND status=?", user, kb.TenantID, types.TenantMemberStatusActive).
		Take(&member).Error; err != nil {
		return nil, err
	}
	if !member.Role.HasPermission(types.TenantRoleContributor) {
		return nil, types.ErrReparseCleanupReview
	}
	var activeTenant int64
	if err := tx.Model(&types.Tenant{}).
		Where("id=? AND status='active'", kb.TenantID).Count(&activeTenant).Error; err != nil {
		return nil, err
	}
	if activeTenant != 1 {
		return nil, types.ErrReparseCleanupReview
	}
	var k types.Knowledge
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("id=? AND tenant_id=? AND knowledge_base_id=?", expected.ID, expected.TenantID, kb.ID).
		Take(&k).Error; err != nil {
		return nil, err
	}
	protocolRepo := &knowledgeRepository{db: tx}
	protocol, err := protocolRepo.LoadPersonalReparseMetadata(ctx, k.ID)
	if err != nil {
		return nil, err
	}
	if protocol == nil || protocol.ID != "" {
		return nil, types.ErrReparseCleanupReview
	}
	return &k, nil
}

// PrepareReparseCleanup never calls storage or deletes indexes. It removes only
// unclaimed, exact-generation normal ingests, retaining every original byte in
// the durable receipt in the same transaction. Missing schema fails closed.
func (r *knowledgeRepository) PrepareReparseCleanup(
	ctx context.Context,
	expected *types.Knowledge,
	attempt int,
	sourceProof string,
) (*types.KnowledgeReparseCleanup, error) {
	if decoded, err := hex.DecodeString(sourceProof); err != nil || len(decoded) != 32 {
		return nil, types.ErrReparseCleanupReview
	}
	var out types.KnowledgeReparseCleanup
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := setReparseAdmissionLockTimeout(tx); err != nil {
			return err
		}
		k, err := reparseCleanupDocument(ctx, tx, expected, attempt)
		if err != nil {
			return err
		}
		var previous int64
		if err := tx.Model(&types.KnowledgeReparseCleanup{}).
			Where("tenant_id=? AND knowledge_id=?", k.TenantID, k.ID).Count(&previous).Error; err != nil {
			return err
		}
		// No request may seize or silently resume a prior cleanup, including a
		// committed operation whose reply was lost.
		if previous != 0 {
			return types.ErrReparseCleanupReview
		}
		var rows []types.TaskPendingOp
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("scope_id=?", k.KnowledgeBaseID).Order("id").
			Find(&rows).Error; err != nil {
			return err
		}
		var originals []types.TaskPendingOp
		for _, row := range rows {
			var projected struct {
				KnowledgeID string `json:"knowledge_id"`
			}
			_ = json.Unmarshal(row.Payload, &projected)
			if row.DedupKey != k.ID && projected.KnowledgeID != k.ID {
				if (row.TaskType == types.TypeWikiIngest && row.Scope == types.TaskScopeKnowledgeBase &&
					row.DedupKey != "") || projected.KnowledgeID != "" {
					continue
				}
				// A sidecar without a provable foreign source cannot be dismissed
				// merely because it has a different dedup key.
				return types.ErrReparseCleanupReview
			}
			identity, valid := decodeReparseOriginalIdentity(row.Payload)
			if !valid || !reparseOriginalMatches(k, attempt, row, identity) {
				return types.ErrReparseCleanupReview
			}
			originals = append(originals, row)
		}
		// Aliases and unaccounted subtasks do not establish one processing right.
		if len(originals) > 1 || int64(k.PendingSubtasksCount) != int64(len(originals)) {
			return types.ErrReparseCleanupReview
		}
		for _, row := range originals {
			q := tx.Where("id=? AND tenant_id=? AND task_type=? AND scope=? AND scope_id=? AND dedup_key=?"+
				" AND op=? AND claimed_at IS NULL AND fail_count=?", row.ID, k.TenantID, row.TaskType, row.Scope,
				row.ScopeID, k.ID, row.Op, row.FailCount).Delete(&types.TaskPendingOp{})
			if q.Error != nil {
				return q.Error
			}
			if q.RowsAffected != 1 {
				return types.ErrReparseCleanupReview
			}
		}
		frozen := make([]types.ReparseOriginalOp, 0, len(originals))
		for _, original := range originals {
			payload := append([]byte(nil), original.Payload...)
			original.Payload = nil
			frozen = append(frozen, types.ReparseOriginalOp{Row: original, PayloadBytes: payload})
		}
		body, err := json.Marshal(frozen)
		if err != nil {
			return err
		}
		out = types.KnowledgeReparseCleanup{
			ID: uuid.NewString(), Owner: uuid.NewString(), ActorID: types.PrivateKBReadUser(ctx),
			TenantID: k.TenantID, KnowledgeID: k.ID, KnowledgeBaseID: k.KnowledgeBaseID,
			Attempt: attempt, Snapshot: ReparseCleanupSnapshot(k), SourceProof: sourceProof,
			StorageSize: k.StorageSize, OriginalOps: body, State: "prepared", DispatchState: "not_ready",
		}
		out.RequestKey = types.ReparseRequestKey(ctx)
		if out.RequestKey == "" {
			out.RequestKey = out.ID
		}
		out.Fingerprint = sourceProof
		original, err := json.Marshal(k)
		if err != nil {
			return err
		}
		out.OriginalKnowledge = original
		// Only the actual execution adapter requests a new native generation.
		// Repository-only compatibility tests do not invent task authority.
		if types.ReparseRequestKey(ctx) != "" {
			if !types.AssetLifecycleGuardsEnabled(tx) {
				return types.ErrReparseCleanupReview
			}
			var current journal.Record
			err := tx.Where("tenant_id=? AND knowledge_id=?", k.TenantID, k.ID).Take(&current).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				current = journal.Record{State: assetlifecycle.Active}
			}
			if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			if current.State != assetlifecycle.Active {
				return types.ErrReparseCleanupReview
			}
			if _, version, ok := types.AssetTaskFence(ctx); ok && version != current.Version {
				return types.ErrAssetTaskSuperseded
			}
			event, err := journal.New(tx).CommitReparse(ctx, journal.Command{
				TenantID: k.TenantID, KnowledgeID: k.ID,
				OperationID: out.ID, ActorID: out.ActorID, ExpectedVersion: current.Version,
				From: assetlifecycle.Active, To: assetlifecycle.Active, Cause: assetlifecycle.ReparseCleanup,
				EvidenceDigest: sourceProof,
			})
			if err != nil {
				return err
			}
			out.LifecycleVersion = event.ToVersion
			// Touch the locked parent as part of the generation change. Besides
			// default READ COMMITTED fencing, an older repeatable-read writer
			// cannot wait for our locks and then publish from its old snapshot.
			if err := tx.Exec("UPDATE knowledges SET updated_at=CURRENT_TIMESTAMP WHERE id=? AND tenant_id=? AND"+
				" knowledge_base_id=?", k.ID, k.TenantID, k.KnowledgeBaseID).Error; err != nil {
				return err
			}
		}
		return tx.Create(&out).Error
	})
	if isReparseLockTimeout(err) {
		// The transaction rolled back without persisting a cleanup receipt.
		// Report a retryable admission refusal instead of a generic fault.
		return nil, types.ErrReparseCleanupBusy
	}
	return &out, err
}

func setReparseAdmissionLockTimeout(tx *gorm.DB) error {
	if tx.Name() != "postgres" {
		return nil
	}
	// Bound only this admission transaction's lock waits, including the KB
	// FOR UPDATE row lock. The setting reverts when the transaction ends.
	return tx.Exec("SET LOCAL lock_timeout = '5s'").Error
}

func isReparseLockTimeout(err error) bool {
	var state interface{ SQLState() string }
	return errors.As(err, &state) && state.SQLState() == "55P03"
}

// reparseOriginalIdentity is the decoded contract of one original normal
// ingest pending operation. Duplicate/aliased required keys and fields that
// change worker semantics are rejected by decodeReparseOriginalIdentity.
type reparseOriginalIdentity struct {
	KnowledgeID string
	Attempt     int
	Op          string
}

func decodeReparseOriginalIdentity(payload []byte) (reparseOriginalIdentity, bool) {
	var out reparseOriginalIdentity
	dec := json.NewDecoder(bytes.NewReader(payload))
	tok, err := dec.Token()
	if err != nil {
		return out, false
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return out, false
	}
	seen := make(map[string]bool)
	present := make(map[string]bool)
	for dec.More() {
		keyToken, err := dec.Token()
		if err != nil {
			return out, false
		}
		key, ok := keyToken.(string)
		if !ok || seen[key] {
			return out, false
		}
		seen[key] = true
		folded := strings.ToLower(strings.ReplaceAll(key, "\u212A", "k"))
		switch folded {
		case "knowledge_id", "attempt", "op", "language":
			if folded != key {
				return out, false
			}
		case "derived_refresh_only", "doc_title", "doc_summary", "page_slugs", "folder_ids":
			// Semantic mode fields (even with case-folded aliases) are not
			// part of the original normal ingest contract.
			return out, false
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return out, false
		}
		switch key {
		case "op":
			var value string
			if json.Unmarshal(raw, &value) != nil || value == "" || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
				return out, false
			}
			out.Op = value
			present[key] = true
		case "knowledge_id":
			var value string
			if json.Unmarshal(raw, &value) != nil || value == "" || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
				return out, false
			}
			out.KnowledgeID = value
			present[key] = true
		case "attempt":
			if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &out.Attempt) != nil {
				return out, false
			}
			present[key] = true
		case "language":
			var language string
			if json.Unmarshal(raw, &language) != nil || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
				return out, false
			}
		default:
			// Inert historical fields stay frozen in OriginalOps.
		}
	}
	if _, err := dec.Token(); err != nil {
		return out, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return out, false
	}
	if !present["op"] || !present["knowledge_id"] || !present["attempt"] {
		return out, false
	}
	return out, true
}

func reparseOriginalMatches(
	k *types.Knowledge, attempt int, row types.TaskPendingOp, identity reparseOriginalIdentity,
) bool {
	return attempt > 0 && row.TenantID == k.TenantID && row.TaskType == types.TypeWikiIngest &&
		row.Scope == "knowledge_base" && row.ScopeID == k.KnowledgeBaseID &&
		row.DedupKey == k.ID && row.Op == "ingest" && row.ClaimedAt == nil &&
		row.FailCount >= 0 && row.FailCount <= types.WikiMaxFailRetries &&
		identity.KnowledgeID == k.ID && identity.Attempt == attempt && identity.Op == "ingest"
}

// TransitionReparseCleanup records intent before IO. There is no started->ready
// retry: a crash or error after the transition needs reconciliation, never IO.
func (r *knowledgeRepository) TransitionReparseCleanup(
	ctx context.Context,
	run *types.KnowledgeReparseCleanup,
	from,
	to string,
) error {
	allowed := (from == "prepared" && to == "external_started") ||
		(from == "external_started" && (to == "external_done" || to == "review"))
	if run == nil || run.ID == "" || run.Owner == "" || !allowed {
		return types.ErrReparseCleanupReview
	}
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockReparseGroup(tx, run.KnowledgeBaseID); err != nil {
			return err
		}
		var saved types.KnowledgeReparseCleanup
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id=?", run.ID).Take(&saved).Error; err != nil {
			return err
		}
		if saved.Owner != run.Owner || saved.ActorID != types.PrivateKBReadUser(ctx) ||
			saved.Snapshot != run.Snapshot || saved.SourceProof != run.SourceProof || saved.State != from ||
			saved.Attempt != run.Attempt || saved.KnowledgeID != run.KnowledgeID || saved.TenantID != run.TenantID ||
			saved.KnowledgeBaseID != run.KnowledgeBaseID {
			return types.ErrReparseCleanupReview
		}
		// Retaining a refusal/unknown fact does not confer business authority.
		if to != "review" {
			var k types.Knowledge
			if err := tx.
				Where("id=? AND tenant_id=? AND knowledge_base_id=?", saved.KnowledgeID, saved.TenantID,
					saved.KnowledgeBaseID).Take(&k).Error; err != nil {
				return err
			}
			if ReparseCleanupSnapshot(&k) != saved.Snapshot {
				return types.ErrReparseCleanupReview
			}
			if _, err := reparseCleanupDocument(ctx, tx, &k, saved.Attempt); err != nil {
				return err
			}
			if err := rejectUnexpectedReparseOps(tx, &k); err != nil {
				return err
			}
		}
		q := tx.Model(&types.KnowledgeReparseCleanup{}).
			Where("id=? AND owner=? AND state=?", saved.ID, saved.Owner, from).Update("state", to)
		if q.Error != nil {
			return q.Error
		}
		if q.RowsAffected != 1 {
			return types.ErrReparseCleanupReview
		}
		return nil
	})
}

func rejectUnexpectedReparseOps(tx *gorm.DB, k *types.Knowledge) error {
	var rows []types.TaskPendingOp
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("scope_id=?", k.KnowledgeBaseID).Order("id").
		Find(&rows).Error; err != nil {
		return err
	}
	for _, row := range rows {
		var payload struct {
			KnowledgeID string `json:"knowledge_id"`
		}
		_ = json.Unmarshal(row.Payload, &payload)
		if row.DedupKey == k.ID || payload.KnowledgeID == k.ID {
			return types.ErrReparseCleanupReview
		}
		foreignWiki := row.TaskType == types.TypeWikiIngest && row.Scope == types.TaskScopeKnowledgeBase &&
			row.DedupKey != ""
		if !foreignWiki && payload.KnowledgeID == "" {
			return types.ErrReparseCleanupReview
		}

	}
	return nil
}

// SettleReparseCleanup accounts once: the persisted document basis and tenant
// debit commit with the receipt, or every SQL change rolls back. Exact retries
// acknowledge only this owner's committed receipt; they do not repeat a debit.
func (r *knowledgeRepository) SettleReparseCleanup(
	ctx context.Context,
	run *types.KnowledgeReparseCleanup,
	expected *types.Knowledge,
) error {
	if run == nil || expected == nil {
		return types.ErrReparseCleanupReview
	}
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if tx.Name() == "postgres" {
			if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?,0))", "reparse:"+
				run.KnowledgeBaseID).Error; err != nil {
				return err
			}
		}
		var saved types.KnowledgeReparseCleanup
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id=?", run.ID).Take(&saved).Error; err != nil {
			return err
		}
		if saved.Owner != run.Owner || saved.ActorID != types.PrivateKBReadUser(ctx) ||
			saved.Snapshot != run.Snapshot || saved.SourceProof != run.SourceProof ||
			saved.TenantID != expected.TenantID || saved.KnowledgeID != expected.ID ||
			saved.KnowledgeBaseID != expected.KnowledgeBaseID || saved.Attempt != run.Attempt ||
			saved.StorageSize != run.StorageSize || saved.Snapshot != ReparseCleanupSnapshot(expected) {
			return types.ErrReparseCleanupReview
		}
		if saved.State == "accounted" {
			return nil
		}
		if saved.State != "external_done" {
			return types.ErrReparseCleanupReview
		}
		k, err := reparseCleanupDocument(ctx, tx, expected, saved.Attempt)
		if err != nil {
			return err
		}
		if err := rejectUnexpectedReparseOps(tx, k); err != nil {
			return err
		}
		if k.StorageSize < 0 || k.StorageSize != saved.StorageSize {
			return types.ErrReparseCleanupReview
		}
		var tenant types.Tenant
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id=?", k.TenantID).
			Take(&tenant).Error; err != nil {
			return err
		}
		if tenant.StorageUsed < k.StorageSize {
			return types.ErrReparseCleanupReview
		}
		q := tx.Model(&types.Knowledge{}).
			Where("id=? AND tenant_id=? AND storage_size=?", k.ID, k.TenantID, k.StorageSize).Update("storage_size", 0)
		if q.Error != nil {
			return q.Error
		}
		if q.RowsAffected != 1 {
			return types.ErrReparseCleanupReview
		}
		q = tx.Model(&types.Tenant{}).
			Where("id=? AND storage_used=?", tenant.ID, tenant.StorageUsed).
			Update("storage_used", tenant.StorageUsed-k.StorageSize)
		if q.Error != nil {
			return q.Error
		}
		if q.RowsAffected != 1 {
			return types.ErrReparseCleanupReview
		}
		q = tx.Model(&types.KnowledgeReparseCleanup{}).
			Where("id=? AND owner=? AND state='external_done'", saved.ID, saved.Owner).Update("state", "accounted")
		if q.Error != nil {
			return q.Error
		}
		if q.RowsAffected != 1 {
			return fmt.Errorf("%w: accounting receipt changed", types.ErrReparseCleanupReview)
		}
		return nil
	})
}
