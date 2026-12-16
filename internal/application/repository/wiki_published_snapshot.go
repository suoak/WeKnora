package repository

import (
	"context"
	"errors"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

const wikiPublishedSnapshotScope = "wiki_published_snapshot"

// Capture the exact published row under the existing page write lock. This is
// browser presentation state, never an alternate generation input or a grant.
func retainWikiPublishedSnapshot(ctx context.Context, tx *gorm.DB, previous, next *types.WikiPage) error {
	if preservingGeneration(ctx) == nil || previous.Status != types.WikiPageStatusPublished ||
		next.Status != types.WikiPageStatusDraft {
		return nil
	}
	if tx.Name() != "postgres" {
		return errors.New("published Wiki snapshot requires PostgreSQL")
	}
	var count int64
	if err := wikiPublishedSnapshots(tx, previous.TenantID, previous.KnowledgeBaseID, previous.ID).
		Count(&count).Error; err != nil {
		return err
	}
	if count != 0 {
		return ErrWikiPageConflict
	}
	var payload []byte
	nullMetadata, err := types.WikiPublishedNullMetadataSQL("p")
	if err != nil {
		return err
	}
	if err := tx.Raw(`SELECT jsonb_build_object('page',to_jsonb(p),
 'row_digest',md5(to_jsonb(p)::text),'null_metadata',`+nullMetadata+`,
 'null_metadata_digest',encode(pg_catalog.sha256(convert_to(jsonb_build_array(to_jsonb(p),`+
		nullMetadata+`)::text,'UTF8')),'hex')) FROM wiki_pages p
 WHERE p.id=? AND p.tenant_id=? AND p.knowledge_base_id=? AND p.deleted_at IS NULL AND p.status='published'`,
		previous.ID, previous.TenantID, previous.KnowledgeBaseID).Row().Scan(&payload); err != nil {
		return err
	}
	return tx.Create(&types.TaskPendingOp{
		TenantID: previous.TenantID, TaskType: "wiki:published_snapshot", Scope: wikiPublishedSnapshotScope,
		ScopeID: previous.KnowledgeBaseID, DedupKey: previous.ID, Op: "retained",
		Payload: payload, EnqueuedAt: time.Now().UTC(),
	}).Error
}

func wikiPublishedSnapshots(db *gorm.DB, tenant uint64, kb, page string) *gorm.DB {
	return db.Model(&types.TaskPendingOp{}).Where(
		"tenant_id=? AND scope=? AND scope_id=? AND task_type=? AND dedup_key=?",
		tenant, wikiPublishedSnapshotScope, kb, "wiki:published_snapshot", page)
}

// Successful publication or an explicit archive retires the old presentation
// in the SAME transaction as the guarded output. Rollback retains both sides.
func retireWikiPublishedSnapshot(tx *gorm.DB, page *types.WikiPage) error {
	if page.Status == types.WikiPageStatusDraft || tx.Name() != "postgres" {
		return nil
	}
	return wikiPublishedSnapshots(tx, page.TenantID, page.KnowledgeBaseID, page.ID).
		Delete(&types.TaskPendingOp{}).Error
}

// Only interactive, tenant-bound readers see the retained row. SQL filtering,
// search, counts and pagination operate on that exact old row, not on the draft.
// Keep ordinary rows native: serializing complete bodies for count/list
// projections defeats PostgreSQL column pruning on every polling request.
// Explicitly filter the projected row; generic query guards do not identify
// arbitrary parameterized subqueries. The ordinary AfterFind guards still run.
// Model and background readers always use the actual candidate page and proof.
func wikiBrowserPageDB(ctx context.Context, db *gorm.DB) *gorm.DB {
	tenant := types.WorkspaceWebReadTenant(ctx)
	_, generating := WikiMCPGenerationTenant(ctx)
	if !generating && WikiInteractiveReadActive(ctx) {
		ctx = types.WithWikiMetadataOutputRead(ctx)
	}
	if !generating && WikiInteractiveReadActive(ctx) && db.Name() == "sqlite" {
		scoped, err := wikiSQLiteSnapshotDB(ctx, db)
		if err != nil {
			failed := db.WithContext(ctx)
			_ = failed.AddError(err)
			return failed
		}
		return scoped.Model(&types.WikiPage{}).Scopes(wikiSQLiteMetadataSelectionScope)
	}
	if tenant == 0 || generating || types.WikiVerifiedReadActive(ctx) || db.Name() != "postgres" {
		return db.WithContext(ctx)
	}
	projected := db.WithContext(ctx).Table(types.WikiCanonicalPublishedRowsSQL(), tenant)
	// GORM's Table alias regexp can select the INNER "AS selected_row,"
	// instead of this fixed factory's outer alias. Keep the original bound
	// TableExpr intact, but pin ORM primary-key ordering/field qualification
	// to the actual selected row. This grants no generic subquery trust.
	projected.Statement.Table = "wiki_pages"
	visible, err := types.WikiPageReadPredicate(projected, "wiki_pages")
	if err != nil {
		_ = projected.AddError(err)
		return projected
	}
	return projected.Where(visible)
}
