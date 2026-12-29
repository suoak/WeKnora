package postgres

import (
	"github.com/Tencent/WeKnora/internal/application/access"
	"gorm.io/gorm"
)

// webRankVectorRows keeps the full rank aggregate on an owned read-only
// transaction. Unlike portalVectorQuerySession (inline/optimization only),
// this rank-specific experiment explicitly disables JIT locally. The query,
// parameters, ordering, threshold and post-query authorization are unchanged.
// No claim about the original timeout's JIT attribution is made here.
func webRankVectorRows(db *gorm.DB, build func(*gorm.DB) *gorm.DB,
	rows *[]access.WebDocumentRankCandidate,
) error {
	if db == nil || build == nil || rows == nil {
		return access.ErrDocumentFilterDenied
	}
	*rows = nil
	var pending []access.WebDocumentRankCandidate
	err := portalReadQuerySession(db, func(tx *gorm.DB) error {
		return build(tx).Find(&pending).Error
	}, "SET LOCAL jit = off")
	if err != nil {
		return err
	}
	*rows = pending
	return nil
}
