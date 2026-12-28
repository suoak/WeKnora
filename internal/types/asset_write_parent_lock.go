package types

import (
	"context"
	"crypto/rand"
	"encoding/binary"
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
	return CheckReparseCleanupWrite(tx, tenant, kb, knowledge)
}

type assetExactParentLeaseKey struct{}

type assetExactParentLease struct {
	pool      gorm.ConnPool
	tenant    uint64
	kb        string
	knowledge string
	marker    [2]uint32
}

// HoldExactDocumentAssetParents is called only after the live source Commit
// succeeds. It retains that protocol's KB/document SHARE locks without upgrading
// them, preserving its resource/attempt/member/tenant-before-KB lock order.
// The lease is private to this exact SQL transaction, never a task capability.
func HoldExactDocumentAssetParents(tx *gorm.DB, tenant uint64, kb, knowledge string) error {
	if tx == nil || tx.Statement == nil {
		return ErrExactDocumentScope
	}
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
	if held, err := CheckAssetWriteParentsHeld(tx, tenant, kb, knowledge); err != nil || held {
		return err
	}
	if err := lockAssetWriteParents(tx.Statement.Context, tx, tenant, kb, knowledge, "SHARE"); err != nil {
		return err
	}
	// A SQL savepoint rollback releases row locks but can leave GORM's shared
	// Statement.Settings intact. A transaction advisory marker acquired AFTER
	// both parents has the same rollback lifetime as those locks. Its random
	// identity is private to this lease and never serialized or caller-supplied.
	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		return err
	}
	marker := [2]uint32{binary.BigEndian.Uint32(random[:4]), binary.BigEndian.Uint32(random[4:])}
	if err := tx.Exec("SELECT pg_advisory_xact_lock(?,?)", int32(marker[0]), int32(marker[1])).Error; err != nil {
		return err
	}
	tx.Statement.Settings.Store(assetExactParentLeaseKey{}, assetExactParentLease{
		pool: tx.Statement.ConnPool, tenant: tenant, kb: kb, knowledge: knowledge, marker: marker,
	})
	return nil
}

// AssetWriteParentsHeld accepts only the exact parent and the same live SQL
// transaction. Reusing a context or starting another transaction cannot reuse it.
func AssetWriteParentsHeld(tx *gorm.DB, tenant uint64, kb, knowledge string) bool {
	held, err := CheckAssetWriteParentsHeld(tx, tenant, kb, knowledge)
	return err == nil && held
}

// CheckAssetWriteParentsHeld additionally propagates SQL failures to mutation
// callers. A lost savepoint marker is never permission to omit lifecycle locks.
func CheckAssetWriteParentsHeld(tx *gorm.DB, tenant uint64, kb, knowledge string) (bool, error) {
	if tx == nil || tx.Statement == nil {
		return false, nil
	}
	value, exists := tx.Statement.Settings.Load(assetExactParentLeaseKey{})
	lease, valid := value.(assetExactParentLease)
	if !exists || !valid || lease.pool == nil || !reflect.TypeOf(lease.pool).Comparable() ||
		tx.Name() != "postgres" || lease.pool != tx.Statement.ConnPool ||
		lease.tenant != tenant || lease.kb != kb || lease.knowledge != knowledge {
		return false, nil
	}
	var held bool
	err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM pg_locks
WHERE locktype='advisory' AND pid=pg_backend_pid() AND granted AND mode='ExclusiveLock'
AND classid=?::oid AND objid=?::oid AND objsubid=2)`, lease.marker[0], lease.marker[1]).Scan(&held).Error
	return held, err
}
