package repository

import (
	"context"
	"errors"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"gorm.io/gorm"
)

// ErrWikiAuthoredContentRetained closes ordinary deletion until a protected
// recoverable manual-page operation exists. It confers no historical read grant.
var ErrWikiAuthoredContentRetained = errors.New(
	"this Wiki page contains retained authored content and cannot be deleted",
)

// WithRegenerableWikiPageDelete proves persisted authorship before ANY backlink,
// page, history or chunk mutation. Request fields/context edit-source labels
// cannot authorize cleanup. The page lock also fences concurrent manual edits.
func WithRegenerableWikiPageDelete(
	ctx context.Context,
	repo interfaces.WikiPageRepository,
	expected *types.WikiPage,
	remove func(interfaces.WikiPageRepository) error,
) error {
	r, ok := repo.(*wikiPageRepository)
	if !ok || expected == nil {
		return ErrWikiAuthoredContentRetained
	}
	if wikiOrdinarySQLiteDelete(ctx, r.db) {
		ctx = types.WithAssetReadScope(ctx)
	}
	admitted := false
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current types.WikiPage
		admission, err := readWikiPageForDelete(tx, expected, &current)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrWikiPageNotFound
			}
			return err
		}
		admitted = admission != nil
		if current.Version != expected.Version || current.BodyDependencyETag() != expected.BodyDependencyETag() {
			return ErrWikiPageConflict
		}
		if current.LastEditSource != types.WikiEditSourcePipeline || current.LastEditorID != "" {
			return ErrWikiAuthoredContentRetained
		}
		var authored int64
		// Private metadata check: revision bodies remain inaccessible, including
		// historical rows hidden by asset holds. No retained prose is returned.
		if err := tx.Raw(
			"SELECT COUNT(*) FROM wiki_page_revisions WHERE page_id=? AND "+
				"tenant_id=?\n"+
				"AND (COALESCE(edit_source,'')<>? OR COALESCE(editor_id,'')<>'')",
			current.ID,
			current.TenantID,
			types.WikiEditSourcePipeline,
		).Scan(&authored).Error; err != nil {
			return err
		}
		if authored != 0 {
			return ErrWikiAuthoredContentRetained
		}
		if err := remove(&wikiPageRepository{db: tx}); err != nil {
			return err
		}
		return admission.finish(tx)
	})
	if admitted && err != nil && ctx.Err() != nil {
		// Preserve an operational/commit cause alongside concurrent caller
		// cancellation; neither cause may disappear behind the other.
		return errors.Join(err, ctx.Err())
	}
	return err
}
