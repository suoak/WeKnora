package types

import (
	"context"

	"gorm.io/gorm"
)

type (
	reparseCleanupOwnerKey  struct{}
	reparseDocumentClaimKey struct{}
	reparseDocumentClaim    struct{ id, owner string }
)

// WithReparseDocumentClaim binds the receipt and execution owner to the context.
func WithReparseDocumentClaim(ctx context.Context, id, owner string) context.Context {
	return context.WithValue(ctx, reparseDocumentClaimKey{}, reparseDocumentClaim{id, owner})
}

// ReparseDocumentClaim returns a complete context-bound document claim.
func ReparseDocumentClaim(ctx context.Context) (string, string, bool) {
	claim, ok := ctx.Value(reparseDocumentClaimKey{}).(reparseDocumentClaim)
	return claim.id, claim.owner, ok && claim.id != "" && claim.owner != ""
}

type reparseCleanupOwner struct {
	id, owner, actor, knowledge, kb string
	tenant                          uint64
	version                         int64
	proof                           string
}

// WithReparseCleanupOwner is issued only from a verified durable admission.
// The database compares the entire binding again. It is never deserialized
// from HTTP or from an ordinary task payload.
func WithReparseCleanupOwner(ctx context.Context, run *KnowledgeReparseCleanup) context.Context {
	if run == nil {
		return ctx
	}
	// This new operation owns only the single re-admitted source. Do not let
	// an older batch snapshot adopt other sources or leak into its cleanup.
	ctx = context.WithValue(ctx, assetTaskResourcesKey{},
		map[string]AssetTaskResource{run.KnowledgeID: {
			TenantID: run.TenantID, KBID: run.KnowledgeBaseID,
			Version: run.LifecycleVersion,
		}})
	ctx = WithAssetTaskFence(ctx, run.KnowledgeID, run.LifecycleVersion)
	return context.WithValue(ctx, reparseCleanupOwnerKey{}, reparseCleanupOwner{
		run.ID, run.Owner, run.ActorID,
		run.KnowledgeID, run.KnowledgeBaseID, run.TenantID, run.LifecycleVersion, run.SourceProof,
	})
}

// ReparseOriginalProof returns the receipt proof for this knowledge ID.
func ReparseOriginalProof(ctx context.Context, knowledge string) string {
	owner, ok := ctx.Value(reparseCleanupOwnerKey{}).(reparseCleanupOwner)
	if !ok || owner.knowledge != knowledge {
		return ""
	}
	return owner.proof
}

// ReparseCleanupOwner reports whether the context contains the scoped receipt owner.
func ReparseCleanupOwner(ctx context.Context, knowledge string) bool {
	owner, ok := ctx.Value(reparseCleanupOwnerKey{}).(reparseCleanupOwner)
	return ok && owner.id != "" && owner.knowledge == knowledge
}

// CheckReparseCleanupWrite runs while the caller holds the KB/document parents.
// The lifecycle version fences old consumers after release of the cleanup
// hold. During cleanup even a new UI read cannot obtain write ownership.
func CheckReparseCleanupWrite(tx *gorm.DB, tenant uint64, kb, knowledge string) error {
	var present bool
	switch tx.Name() {
	case "postgres":
		if err := tx.Raw("SELECT to_regclass('knowledge_reparse_cleanups') IS NOT NULL").
			Scan(&present).Error; err != nil {
			return err
		}
	case "sqlite":
		var count int64
		if err := tx.Raw(
			"SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='knowledge_reparse_cleanups'").
			Scan(&count).Error; err != nil {
			return err
		}
		present = count == 1
	default:
		return ErrReparseCleanupReview
	}
	if !present {
		return nil
	}
	var runs []KnowledgeReparseCleanup
	if err := tx.Where("tenant_id=? AND knowledge_base_id=? AND knowledge_id=? AND (dispatch_state <>"+
		" 'received' OR execution_state='review')", tenant, kb, knowledge).Find(&runs).Error; err != nil {
		return err
	}
	if len(runs) == 0 {
		return nil
	}
	owner, ok := tx.Statement.Context.Value(reparseCleanupOwnerKey{}).(reparseCleanupOwner)
	if !ok || len(runs) != 1 {
		return ErrReparseCleanupReview
	}
	run := runs[0]
	if run.State == "review" || run.ExecutionState == "review" {
		return ErrReparseCleanupReview
	}
	if owner.id != run.ID || owner.owner != run.Owner || owner.actor != run.ActorID || owner.tenant != tenant ||
		owner.kb != kb || owner.knowledge != knowledge || owner.version != run.LifecycleVersion ||
		owner.proof != run.SourceProof {
		return ErrReparseCleanupReview
	}
	return nil
}
