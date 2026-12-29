package postgres

import "gorm.io/gorm"

// webRankProbeExists executes the original complete EXISTS relation. The
// established dimension-query session bounds expression compilation inside a
// read-only transaction; it does not cache, rewrite or shorten any proof.
// Actual JIT attribution and the speedup remain measurements, not authority.
func webRankProbeExists(db *gorm.DB, probe *gorm.DB) (bool, error) {
	var exists bool
	err := portalDimensionQuerySession(db, func(tx *gorm.DB) error {
		return tx.Raw("SELECT EXISTS (?)", probe).Scan(&exists).Error
	})
	return exists, err
}
