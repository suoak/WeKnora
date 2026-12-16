package repository

import (
	"context"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// Revisit ONLY durable resolved asset-hold identities in normal housekeeping.
// This is called by normal repair housekeeping, never reads/boot/deployment.
// A candidate is not a grant: queueAssetWikiRepairPages independently selects
// current authorized inputs, checks navigation and parks unsupported results.
func recaptureWikiMetadataLineage(ctx context.Context, db *gorm.DB, now time.Time, limit int) error {
	if db.Name() != "postgres" || !types.AssetLifecycleGuardsEnabled(db) {
		return nil
	}
	return recaptureWikiMetadataHolds(ctx, db, now, limit)
}
