package repository

import (
	"context"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"gorm.io/gorm"
)

// getBySlugOwnedRead composes only the native ordinary Web slug read. It adds
// operation ownership, never source authority or a selected-browser grant.
// Already enrolled operations retain their existing completion boundary.
func (r *wikiPageRepository) getBySlugOwnedRead(ctx context.Context, kbID, slug string) (*types.WikiPage, error, bool) {
	if ctx == nil || r == nil || r.db == nil || r.db.Config == nil || r.db.Statement == nil || r.db.Dialector == nil ||
		r.db.Name() != "sqlite" || !types.AssetLifecycleGuardsEnabled(r.db) {
		return nil, nil, false
	}
	if value := ctx.Value(wikiSQLiteSnapshotKey{}); value != nil {
		owner, ok := value.(*wikiSQLiteSnapshot)
		if !ok || owner == nil || owner.tx == nil || owner.tx.Statement == nil ||
			!WikiInteractiveReadActive(ctx) || !owner.accepts(ctx, r.db) {
			return nil, ErrWikiMCPInputsChanged, true
		}
		return nil, nil, false // the exact outer owner buffers and completes
	}
	if _, generating := WikiMCPGenerationTenant(ctx); generating || types.WorkspaceWebReadTenant(ctx) == 0 ||
		types.WikiVerifiedReadActive(ctx) {
		return nil, nil, false
	}
	if _, parent := r.db.Statement.ConnPool.(gorm.TxCommitter); parent {
		// An unenrolled caller transaction still owns its commit and output.
		// Only an authentic existing snapshot above can reuse that ownership;
		// this method cannot independently promise completion of a parent tx.
		return nil, nil, false
	}
	// Deny-only profile validation prevents copying an issued, selected, staged
	// or native operation capability into a newly created ordinary snapshot.
	// Non-plain profiles continue through their original checked entrypoint.
	if err := types.CheckWikiOrdinaryReadContext(ctx); err != nil {
		return nil, nil, false
	}
	var buffered types.WikiPage
	err := WithWikiInteractiveSnapshot(WithWikiInteractiveRead(ctx), r,
		func(scoped context.Context, _ interfaces.WikiPageRepository, tx *gorm.DB) error {
			// The actual model relation is composed before the ordinary metadata
			// scope prepares candidates. Proof, output and final checks share tx.
			return wikiBrowserPageDB(scoped, tx).
				Where("knowledge_base_id = ? AND slug = ?", kbID, slug).
				First(&buffered).Error
		})
	if err != nil {
		return nil, err, true
	}
	return &buffered, nil, true
}
