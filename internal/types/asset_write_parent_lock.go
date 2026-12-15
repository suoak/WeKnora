package types

import (
	"context"
	"reflect"

	"gorm.io/gorm"
)

// LockAssetWriteParents establishes the lifecycle lock order before a source
// protocol or processing plan locks the document, resources, or chunk rows.
// It grants no read/write authority; the caller must still validate its proof.
func LockAssetWriteParents(ctx context.Context, tx *gorm.DB, tenant uint64, kb, knowledge string) error {
	return lockAssetWriteParents(ctx, tx, tenant, kb, knowledge, "UPDATE")
}

func lockAssetWriteParents(ctx context.Context, tx *gorm.DB, tenant uint64, kb, knowledge, strength string) error {
	if !AssetLifecycleGuardsEnabled(tx) {
		return nil
	}
	if tenant == 0 || kb == "" || knowledge == "" {
		return ErrAssetTaskSuperseded
	}
	suffix := ""
	if tx.Name() == "postgres" {
		suffix = " FOR " + strength
	}
	var parent struct{ ID string }
	if err := tx.WithContext(ctx).Raw(`SELECT id FROM knowledge_bases
WHERE id=? AND tenant_id=? AND deleted_at IS NULL`+suffix, kb, tenant).Scan(&parent).Error; err != nil {
		return err
	}
	if parent.ID != kb {
		return ErrAssetTaskSuperseded
	}
	var document struct{ ID string }
	if err := tx.WithContext(ctx).Raw(`SELECT id FROM knowledges
WHERE id=? AND tenant_id=? AND knowledge_base_id=? AND deleted_at IS NULL`+suffix,
		knowledge, tenant, kb).Scan(&document).Error; err != nil {
		return err
	}
	if document.ID != knowledge {
		return ErrAssetTaskSuperseded
	}
	return nil
}

type assetExactParentLeaseKey struct{}

type assetExactParentLease struct {
	pool      gorm.ConnPool
	tenant    uint64
	kb        string
	knowledge string
}

// HoldExactDocumentAssetParents is called only after the live source Commit
// succeeds. It retains that protocol's KB/document SHARE locks without upgrading
// them, preserving its resource/attempt/member/tenant-before-KB lock order.
// The lease is private to this exact SQL transaction, never a task capability.
func HoldExactDocumentAssetParents(tx *gorm.DB, tenant uint64, kb, knowledge string) error {
	if !AssetLifecycleGuardsEnabled(tx) || tx.Name() != "postgres" {
		return nil
	}
	if _, transaction := tx.Statement.ConnPool.(interface {
		Commit() error
		Rollback() error
	}); !transaction {
		return ErrExactDocumentScope
	}
	boundTenant, boundKnowledge, boundKB, exact := ExactDocumentIdentity(tx.Statement.Context)
	if !exact || tenant != boundTenant || knowledge != boundKnowledge || kb != boundKB {
		return ErrExactDocumentScope
	}
	if err := lockAssetWriteParents(tx.Statement.Context, tx, tenant, kb, knowledge, "SHARE"); err != nil {
		return err
	}
	tx.Statement.Settings.Store(assetExactParentLeaseKey{}, assetExactParentLease{
		pool: tx.Statement.ConnPool, tenant: tenant, kb: kb, knowledge: knowledge,
	})
	return nil
}

// AssetWriteParentsHeld accepts only the exact parent and the same live SQL
// transaction. Reusing a context or starting another transaction cannot reuse it.
func AssetWriteParentsHeld(tx *gorm.DB, tenant uint64, kb, knowledge string) bool {
	value, exists := tx.Statement.Settings.Load(assetExactParentLeaseKey{})
	lease, valid := value.(assetExactParentLease)
	return exists && valid && lease.pool != nil && reflect.TypeOf(lease.pool).Comparable() &&
		tx.Name() == "postgres" && lease.pool == tx.Statement.ConnPool &&
		lease.tenant == tenant && lease.kb == kb && lease.knowledge == knowledge
}
