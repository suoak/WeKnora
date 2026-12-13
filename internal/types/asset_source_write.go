package types

import (
	"errors"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ErrAssetSourceSuppressed stops sync tasks from recreating user trash.
var ErrAssetSourceSuppressed = errors.New("source identity is suppressed by asset trash")

// CheckAssetSourceWrite runs in the source publication/create transaction.
// It serializes with trash on the exact KB and rechecks durable suppression.
func CheckAssetSourceWrite(db *gorm.DB, tenant uint64, kb, source, external string) error {
	if !AssetLifecycleGuardsEnabled(db) || source == "" || external == "" {
		return nil
	}
	check := db.Session(&gorm.Session{NewDB: true})
	var owner struct{ ID string }
	if err := check.Table("knowledge_bases").Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("id=? AND tenant_id=? AND deleted_at IS NULL", kb, tenant).Take(&owner).Error; err != nil {
		return err
	}
	var suppressed bool
	err := check.Raw(`SELECT EXISTS(SELECT 1 FROM knowledge_sync_suppressions
WHERE tenant_id=? AND data_source_id=? AND external_id=? AND released_at IS NULL)`,
		tenant, source, external).Scan(&suppressed).Error
	if err != nil {
		return err
	}
	if suppressed {
		return ErrAssetSourceSuppressed
	}
	return nil
}
