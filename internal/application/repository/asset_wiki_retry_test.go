package repository_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/recycle"
	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestAssetWikiRepairWakeRetriesAreBoundedAndRetainHistory(t *testing.T) {
	f := documentaccess.New(t)
	db, err := types.EnableAssetLifecycleGuards(f.DB)
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&types.TaskDeadLetter{}))
	ctx := types.WithExecutionTenant(context.Background(), 99)
	repo := repository.NewWikiPageRepository(db)
	proof, err := repository.BeginWikiPublishedSourceRefresh(ctx, repo, "public-kb", "public-doc", "denied-doc")
	require.NoError(t, err)
	page := &types.WikiPage{
		ID: "wake-index", TenantID: 99, KnowledgeBaseID: "public-kb",
		Slug: "index", Title: "Index", PageType: types.WikiPageTypeIndex, Status: "published", Version: 1,
		Content: "RETAINED_PRIVATE_INDEX", SourceRefs: types.StringArray{"public-doc", "denied-doc"},
		LastEditSource: types.WikiEditSourcePipeline,
	}
	require.NoError(t, repo.Create(proof, page))
	// Known generated legacy index, not an unsigned manual body.
	require.NoError(t, db.Delete(&repository.WikiMCPProvenance{}, "page_id=?", page.ID).Error)
	var source types.Knowledge
	require.NoError(t, db.First(&source, "id=?", "public-doc").Error)
	_, err = recycle.New(db).Trash(ctx, recycle.TrashCommand{
		TenantID: 99, KBID: "public-kb",
		ActorID: "C", OperationID: "wake-trash",
		Items: []recycle.Selection{{ID: source.ID, UpdatedAt: source.UpdatedAt}},
	})
	require.NoError(t, err)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		return repository.QueueAssetWikiRepairs(ctx, tx, 99, "public-kb", source.ID)
	}))
	var receipt types.TaskPendingOp
	require.NoError(t, db.Where("scope='wiki_asset_repair' AND op='repair'").Take(&receipt).Error)
	originalPayload := string(receipt.Payload)
	parked := types.TaskPendingOp{
		TenantID: 99, TaskType: "wiki:ingest", Scope: "wiki_skipped_ops",
		ScopeID: "public-kb", Op: "ingest", DedupKey: "denied-doc", FailCount: 4,
		Payload: []byte(`{"op":"ingest","knowledge_id":"denied-doc","attempt":17,"doc_summary":"PRIVATE_QUEUE_TEXT"}`),
	}
	require.NoError(t, db.Create(&parked).Error)
	dead := types.TaskDeadLetter{
		TenantID: 99, Scope: "knowledge_base", ScopeID: "public-kb",
		TaskType: "wiki:ingest", RelatedID: "denied-doc", Payload: []byte(`{"private":"historical"}`),
		FailCount: 8, LastError: "provider unavailable", FailedAt: time.Now().UTC(),
	}
	require.NoError(t, db.Create(&dead).Error)
	now := time.Now().UTC().Add(time.Hour)
	// Simulate the live delivery exhausting retries or losing its trigger; the
	// immutable exact-page receipt, historical work and retained body survive.
	for attempt := 1; attempt <= 3; attempt++ {
		require.NoError(t, db.Where("scope='knowledge_base' AND scope_id=?", "public-kb").
			Delete(&types.TaskPendingOp{}).Error)
		wakes, err := repository.ClaimWikiAssetRepairWakes(ctx, db, now, 100)
		require.NoError(t, err)
		require.Len(t, wakes, 1)
		require.Equal(t, attempt, wakes[0].Retry)
		require.True(t, wakes[0].Ingest)
		require.True(t, wakes[0].Finalize, "lost finalize work must be recreated despite an existing receipt")
		require.Equal(t, receipt.ID, wakes[0].ReceiptID)
		again, err := repository.ClaimWikiAssetRepairWakes(ctx, db, now, 100)
		require.NoError(t, err)
		require.Empty(t, again, "restart cannot spin within the durable cooldown")
		now = now.Add(11 * time.Minute)
	}
	require.NoError(t, db.Where("scope='knowledge_base' AND scope_id=?", "public-kb").
		Delete(&types.TaskPendingOp{}).Error)
	wakes, err := repository.ClaimWikiAssetRepairWakes(ctx, db, now, 100)
	require.NoError(t, err)
	require.Empty(t, wakes, "orphan admission has a finite budget")
	var retained types.TaskPendingOp
	require.NoError(t, db.First(&retained, "id=?", receipt.ID).Error)
	require.Equal(t, "repair", retained.Op)
	require.JSONEq(t, originalPayload, string(retained.Payload))
	var archived types.TaskDeadLetter
	require.NoError(t, db.First(&archived, "id=?", dead.ID).Error)
	require.Equal(t, dead.FailCount, archived.FailCount)
	require.Equal(t, dead.LastError, archived.LastError)
	require.JSONEq(t, string(dead.Payload), string(archived.Payload))
	var original types.TaskPendingOp
	require.NoError(t, db.First(&original, "id=?", parked.ID).Error)
	require.Equal(t, parked.Scope, original.Scope)
	require.Equal(t, parked.FailCount, original.FailCount)
	require.JSONEq(t, string(parked.Payload), string(original.Payload))
	var hidden types.WikiPage
	require.ErrorIs(t, db.First(&hidden, "id=?", page.ID).Error, gorm.ErrRecordNotFound)
	var holds int64
	require.NoError(t, db.Table("knowledge_asset_wiki_holds").Where("page_id=? AND resolved_at IS NULL", page.ID).
		Count(&holds).Error)
	require.Positive(t, holds)
	// Completed receipts cannot continually rearm an unrelated normal upload.
	require.NoError(t, db.Model(&retained).Updates(map[string]any{"op": "repaired", "claimed_at": nil}).Error)
	require.NoError(t, db.Create(&types.TaskPendingOp{
		TenantID: 99, TaskType: "wiki:ingest", Scope: "knowledge_base",
		ScopeID: "public-kb", Op: "ingest", DedupKey: "ordinary-new-upload", Payload: []byte(`{}`),
	}).Error)
	wakes, err = repository.ClaimWikiAssetRepairWakes(ctx, db, now, 100)
	require.NoError(t, err)
	require.Empty(t, wakes)
}

func TestAssetWikiIndexTargetIgnoresResolvedAndDeletedHolds(t *testing.T) {
	f := documentaccess.New(t)
	db, err := types.EnableAssetLifecycleGuards(f.DB)
	require.NoError(t, err)
	ctx := types.WithExecutionTenant(context.Background(), 99)
	repo := repository.NewWikiPageRepository(db)
	proof, err := repository.BeginWikiPublishedSourceRefresh(ctx, repo, "public-kb", "public-doc")
	require.NoError(t, err)
	page := &types.WikiPage{
		ID: "filter-index", TenantID: 99, KnowledgeBaseID: "public-kb", Slug: "index",
		PageType: types.WikiPageTypeIndex, Status: "published", Version: 1, Content: "retained",
		SourceRefs: types.StringArray{"public-doc"}, LastEditSource: types.WikiEditSourcePipeline,
	}
	require.NoError(t, repo.Create(proof, page))
	var source types.Knowledge
	require.NoError(t, db.First(&source, "id=?", "public-doc").Error)
	records, err := recycle.New(db).Trash(ctx, recycle.TrashCommand{
		TenantID: 99, KBID: "public-kb", ActorID: "C",
		OperationID: "filter-trash", Items: []recycle.Selection{{ID: source.ID, UpdatedAt: source.UpdatedAt}},
	})
	require.NoError(t, err)
	target, held, err := repository.WikiAssetIndexTarget(ctx, repo, "public-kb")
	require.NoError(t, err)
	require.Nil(t, target)
	require.True(t, held)
	// An unresolved hold forbids retiring the page before reconciliation.
	require.ErrorContains(t, db.Table("wiki_pages").Where("id=?", page.ID).
		Update("deleted_at", time.Now().UTC()).Error, "Wiki contribution reconciliation required")
	_, held, err = repository.WikiAssetIndexTarget(ctx, repo, "public-kb")
	require.NoError(t, err)
	require.True(t, held, "an invalid early deletion must leave the index held")
	digest := sha256.Sum256([]byte(records[0].Manifest))
	restore := recycle.RestoreCommand{
		TenantID: 99, KBID: "public-kb", ActorID: "C", RecordID: records[0].ID,
		OperationID: "filter-restore", ExpectedVersion: 1,
		ManifestDigest: hex.EncodeToString(digest[:]), IndexesVerified: true,
	}
	_, err = recycle.New(db).BeginRestore(ctx, restore)
	require.NoError(t, err)
	restore.ExpectedVersion++
	_, err = recycle.New(db).FinishRestore(ctx, restore)
	require.NoError(t, err)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		return repository.ReconcileRestoredAssetWiki(ctx, tx, 99, "public-kb", source.ID)
	}))
	var unresolved int64
	require.NoError(t, db.Table("knowledge_asset_wiki_holds").Where("page_id=? AND resolved_at IS NULL", page.ID).
		Count(&unresolved).Error)
	require.Zero(t, unresolved, "the unchanged current proof legitimately settles the hold")
	_, held, err = repository.WikiAssetIndexTarget(ctx, repo, "public-kb")
	require.NoError(t, err)
	require.False(t, held)
	// Delete only after reconciliation, through the persisted regenerable-page
	// check. A later ordinary source trash retains lineage even for this deleted
	// page; its unresolved historical hold must not become a live index target.
	require.NoError(t, repository.WithRegenerableWikiPageDelete(ctx, repo, page,
		func(pages interfaces.WikiPageRepository) error { return pages.Delete(ctx, "public-kb", page.Slug) }))
	var restoredSource types.Knowledge
	require.NoError(t, db.First(&restoredSource, "id=?", source.ID).Error)
	var version int64
	require.NoError(t, db.Table("knowledge_asset_lifecycles").Select("version").
		Where("tenant_id=? AND knowledge_id=?", 99, source.ID).Scan(&version).Error)
	_, err = recycle.New(db).Trash(ctx, recycle.TrashCommand{
		TenantID: 99, KBID: "public-kb", ActorID: "C", OperationID: "filter-retrash",
		Items: []recycle.Selection{{ID: source.ID, Version: version, UpdatedAt: restoredSource.UpdatedAt}},
	})
	require.NoError(t, err)
	require.NoError(t, db.Table("knowledge_asset_wiki_holds").Where("page_id=? AND resolved_at IS NULL", page.ID).
		Count(&unresolved).Error)
	require.Positive(t, unresolved, "deleted-page filtering is exercised with an actual unresolved hold")
	_, held, err = repository.WikiAssetIndexTarget(ctx, repo, "public-kb")
	require.NoError(t, err)
	require.False(t, held)
	active, err := repository.WikiAssetRetentionActive(ctx, repo, "public-kb")
	require.NoError(t, err)
	require.False(t, active)
}

func TestAssetWikiDeleteRaceReturnsTypedErrorsBeforeMutation(t *testing.T) {
	f := documentaccess.New(t)
	db := f.DB
	require.NoError(t, db.AutoMigrate(&types.WikiPageRevision{}))
	repo := repository.NewWikiPageRepository(db)
	ctx := types.WithExecutionTenant(context.Background(), 99)
	proof, err := repository.BeginWikiPublishedSourceRefresh(ctx, repo, "public-kb", "public-doc")
	require.NoError(t, err)
	page := &types.WikiPage{
		ID: "delete-race", TenantID: 99, KnowledgeBaseID: "public-kb", Slug: "concept/race",
		PageType: "concept", Status: "published", Version: 1, Content: "retained",
		SourceRefs:     types.StringArray{"public-doc"},
		LastEditSource: types.WikiEditSourcePipeline,
	}
	require.NoError(t, repo.Create(proof, page))
	called := false
	remove := func(_ interfaces.WikiPageRepository) error { called = true; return nil }
	require.NoError(t, db.Table("wiki_pages").Where("id=?", page.ID).Update("version", page.Version+1).Error)
	require.ErrorIs(t,
		repository.WithRegenerableWikiPageDelete(ctx, repo, page, remove), repository.ErrWikiPageConflict)
	require.False(t, called)
	require.NoError(t, db.Table("wiki_pages").Where("id=?", page.ID).Update("deleted_at", time.Now().UTC()).Error)
	require.ErrorIs(t,
		repository.WithRegenerableWikiPageDelete(ctx, repo, page, remove), repository.ErrWikiPageNotFound)
	require.False(t, called)
}
