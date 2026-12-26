package repository

import (
	"context"
	"database/sql"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// ProbePortalManifestSize returns a bounded inventory count for path selection.
func (r *PortalPublishedManifestRepository) ProbePortalManifestSize(
	ctx context.Context,
	req types.PortalManifestRequest,
) (int64, error) {
	if r == nil || !req.Valid() {
		return 0, types.ErrPortalManifestUnavailable
	}
	if _, err := NewPortalPublishedManifestRepository(r.db); err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	var count int64
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return tx.Raw(`SELECT count(*) FROM (SELECT 1 FROM knowledges WHERE knowledge_base_id=? AND
   deleted_at IS NULL LIMIT 2049) bounded_inventory`, req.KBID).
			Scan(&count).
			Error
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	return count, err
}
