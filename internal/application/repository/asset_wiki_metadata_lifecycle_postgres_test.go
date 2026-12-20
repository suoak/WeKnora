package repository_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/recycle"
	"github.com/Tencent/WeKnora/internal/database"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/testutil/feishulegacy"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// Root executes only against the existing admitted disposable PostgreSQL
// branch. Every seal below is issued by the production generation/seal code;
// no test computes or assigns a source/content seal hash.
func TestWikiMetadataGenuineLegacySealRecapturePostgres(t *testing.T) {
	for _, mode := range []string{
		"success", "receipt_failure", "missing_repaired_receipt", "reconciled_receipt",
		"transfer_rollback", "transfer_primary_key_conflict", "transfer_missing_endpoint", "concurrent_backlink_revoke",
	} {
		t.Run(mode, func(t *testing.T) { wikiMetadataGenuineLifecycle(t, mode) })
	}
}

func wikiMetadataGenuineLifecycle(t *testing.T, mode string) {
	dsn := feishulegacy.PrivateDSN(t)
	root, err := filepath.Abs("../../..")
	require.NoError(t, err)
	t.Chdir(root)
	require.NoError(t, database.RunMigrations(dsn))
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	f := fixture.Seed(t, db)
	f.PreparePublished(t)
	var b types.Knowledge
	require.NoError(t, db.First(&b, "id='public-two-doc'").Error)
	b.ID = "metadata-current-b"
	b.Title = "Current B"
	require.NoError(t, db.Create(&b).Error)
	require.NoError(t, db.Create(&types.Chunk{
		ID: "metadata-b-chunk", TenantID: 1, KnowledgeBaseID: "public-two",
		KnowledgeID: b.ID, Content: "Current B independently supports current topic.", ChunkType: "text", IsEnabled: true,
	}).Error)
	f.Approve(t, "knowledge", b.ID, "inherit", "ordinary")
	require.NoError(t, db.Exec("UPDATE chunks SET content=content || ? WHERE knowledge_id=?",
		" A_ONLY_REVOKED_ALIAS", "public-two-doc").Error)
	db = types.EnableLegacyReadGuards(db)
	db, err = types.EnableAssetLifecycleGuards(db)
	require.NoError(t, err)
	repo := repository.NewWikiPageRepository(db)
	ctx := types.WithExecutionTenant(context.Background(), 1)
	initial, err := repository.BeginWikiMCPGeneration(ctx, repo, "public-two")
	require.NoError(t, err)
	page := &types.WikiPage{
		ID: "metadata-legacy-held", TenantID: 1, KnowledgeBaseID: "public-two", Slug: "concept/current",
		Title: "Current", Content: "ORIGINAL_A_PLUS_B", Summary: "Original", Aliases: types.StringArray{"A_ONLY_REVOKED_ALIAS"},
		PageType: "concept", Status: "published", Version: 1, SourceRefs: types.StringArray{"public-two-doc", b.ID},
		LastEditSource: types.WikiEditSourcePipeline,
	}
	require.NoError(t, repo.Create(initial, page))
	require.NoError(t, repository.CheckOrdinarySourceSealForTest(initial, db, page))
	var a types.Knowledge
	require.NoError(t, db.First(&a, "id='public-two-doc'").Error)
	records, err := recycle.New(db).Trash(ctx, recycle.TrashCommand{
		TenantID: 1, KBID: "public-two", ActorID: "A",
		OperationID: "metadata-genuine-trash", Items: []recycle.Selection{{ID: a.ID, UpdatedAt: a.UpdatedAt}},
	})
	require.NoError(t, err)
	require.Len(t, records, 1)
	work, err := repository.BeginWikiPublishedSourceRefresh(ctx, repo, "public-two", b.ID)
	require.NoError(t, err)
	siblingWork, _ := repository.StartWikiInputTrace(work, b.ID)
	sibling := &types.WikiPage{
		ID: "metadata-healthy-b", TenantID: 1, KnowledgeBaseID: "public-two", Slug: "concept/current-b",
		Title: "Current B", Content: "Healthy B", PageType: "concept", Status: "published", Version: 1,
		SourceRefs: types.StringArray{b.ID}, LastEditSource: types.WikiEditSourcePipeline,
	}
	require.NoError(t, repo.Create(siblingWork, sibling))
	legacy := *page
	legacy.Content = "CURRENT_B_BODY"
	legacy.Summary = "Current B"
	legacy.SourceRefs = types.StringArray{b.ID}
	// Reproduce the precise old defect: normal fresh B body/seal plus retained
	// A alias. The test-only historical sequence omits ONLY the new issuer.
	require.NoError(t, repository.SeedPreMetadataRepairForTest(work, db, &legacy))
	require.NoError(t, repository.CheckOrdinarySourceSealForTest(work, db, &legacy))
	require.Contains(t, legacy.Aliases, "A_ONLY_REVOKED_ALIAS")
	var resolved int64
	require.NoError(t, db.Table("knowledge_asset_wiki_holds").Where("page_id=? AND resolved_at IS NOT NULL", page.ID).
		Count(&resolved).Error)
	require.Positive(t, resolved)
	var receipts int64
	require.NoError(t, db.Table("task_pending_ops").Where("scope=?", types.WikiAssetMetadataAttestationScope).
		Count(&receipts).Error)
	require.Zero(t, receipts)
	if mode == "missing_repaired_receipt" {
		cleaner := repository.NewTaskPendingOpsRepository(db).(interface {
			DeleteByScope(context.Context, string, string) error
		})
		require.NoError(t, cleaner.DeleteByScope(ctx, "wiki_asset_repair", "public-two"))
	}
	if mode == "reconciled_receipt" {
		// Representative historical scheduling state; no page, source, hold
		// or seal bytes change, and the read fence must remain in force.
		require.NoError(t, db.Model(&types.TaskPendingOp{}).Where("scope='wiki_asset_repair' AND scope_id=?",
			"public-two").Update("op", "reconciled").Error)
	}
	for _, selected := range []bool{false, true} {
		t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", map[bool]string{false: "false", true: "true"}[selected])
		t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", map[bool]string{false: "", true: "public-two"}[selected])
		require.Equal(t, selected, repository.WikiDocumentSelectionForKB("public-two"))
		read := repository.WithWikiInteractiveRead(types.WithLocalSourceContentRead(fixture.Web("A", 1)))
		if selected {
			read, err = repository.BeginVerifiedWikiBrowserRead(read, repo, "public-two")
			require.NoError(t, err)
		}
		_, err = repo.GetBySlug(read, "public-two", legacy.Slug)
		require.Error(t, err)
		pages, total, err := repo.List(read, &types.WikiPageListRequest{KnowledgeBaseID: "public-two", Page: 1, PageSize: 20})
		require.NoError(t, err)
		require.Len(t, pages, 1)
		require.Equal(t, sibling.ID, pages[0].ID)
		require.EqualValues(t, 1, total)
		pages, err = repo.Search(read, "public-two", "A_ONLY_REVOKED_ALIAS", 20)
		require.NoError(t, err)
		require.Empty(t, pages)
	}
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "false")
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", "")
	// Existing housekeeping recaptures only the completed affected identity;
	// no read-triggered enqueue or manual refresh capability is introduced.
	_, err = repository.ClaimWikiAssetRepairWakes(ctx, db, time.Now().UTC().Add(11*time.Minute), 100)
	require.NoError(t, err)
	fresh, err := repository.BeginWikiPublishedSourceRefresh(ctx, repo, "public-two", b.ID)
	require.NoError(t, err)
	targets := repository.WikiDerivedRefreshTargets(fresh, b.ID)
	require.Len(t, targets, 1)
	fresh, _ = repository.StartWikiInputTrace(fresh, b.ID)
	output, err := repository.ParseWikiAssetReconstructionOutput(fresh,
		`{"supported":true,"title":"Current B","aliases":["B current"],"summary":"Current B","markdown":"Current B only"}`)
	require.NoError(t, err)
	next := legacy
	next.Title = "Current B"
	next.Aliases = types.StringArray{"B current"}
	next.Summary = "Current B"
	next.Content = "Current B only"
	fresh, err = repository.WithParsedWikiAssetReconstruction(fresh, &next, output)
	require.NoError(t, err)
	if mode == "receipt_failure" {
		failure := errors.New("synthetic private receipt insert failure")
		require.NoError(t, db.Callback().Create().Before("gorm:create").Register("test:metadata_receipt_failure", func(tx *gorm.DB) {
			if op, ok := tx.Statement.Dest.(*types.TaskPendingOp); ok && op.Scope == types.WikiAssetMetadataAttestationScope {
				_ = tx.AddError(failure)
			}
		}))
		err = repo.Create(fresh, &next)
		require.ErrorIs(t, err, failure)
		var retained types.WikiPage
		require.NoError(t, db.Raw("SELECT * FROM wiki_pages WHERE id=?", legacy.ID).Scan(&retained).Error)
		require.Equal(t, legacy.Version, retained.Version)
		require.Equal(t, legacy.Content, retained.Content)
		require.Equal(t, legacy.Aliases, retained.Aliases)
		require.NoError(t, repository.CheckOrdinarySourceSealForTest(work, db, &retained))
		require.NoError(t, db.Table("task_pending_ops").Where("scope=?", types.WikiAssetMetadataAttestationScope).
			Count(&receipts).Error)
		require.Zero(t, receipts)
		require.NoError(t, db.Callback().Create().Remove("test:metadata_receipt_failure"))
		fresh, err = repository.BeginWikiPublishedSourceRefresh(ctx, repo, "public-two", b.ID)
		require.NoError(t, err)
		fresh, _ = repository.StartWikiInputTrace(fresh, b.ID)
		fresh, err = repository.WithParsedWikiAssetReconstruction(fresh, &next, output)
		require.NoError(t, err)
	}
	require.NoError(t, repo.Create(fresh, &next))
	require.NoError(t, repository.CheckOrdinarySourceSealForTest(fresh, db, &next))
	read := repository.WithWikiInteractiveRead(types.WithLocalSourceContentRead(fixture.Web("A", 1)))
	visible, err := repo.GetBySlug(read, "public-two", next.Slug)
	require.NoError(t, err)
	require.Equal(t, types.StringArray{b.ID}, visible.SourceRefs)
	require.NotContains(t, visible.Aliases, "A_ONLY_REVOKED_ALIAS")
	require.NoError(t, types.CheckLegacyReadScope(db.WithContext(read)))
	if mode == "transfer_rollback" || mode == "transfer_primary_key_conflict" || mode == "transfer_missing_endpoint" {
		wikiMetadataGenuineTransferBoundary(t, mode, db, repo, read, &next, sibling)
		read = types.WithLegacyReadScope(read)
	}
	if mode == "success" {
		linker := repo.(interface {
			UpdateBacklink(context.Context, string, string, string, bool) error
		})
		before, err := types.WikiAssetMetadataPhysicalDigest(db, "page", next.ID, 1, "public-two")
		require.NoError(t, err)
		foreign := types.WithExecutionTenant(read, 2)
		require.Error(t, linker.UpdateBacklink(foreign, "public-two", next.Slug, sibling.Slug, true))
		after, err := types.WikiAssetMetadataPhysicalDigest(db, "page", next.ID, 1, "public-two")
		require.NoError(t, err)
		require.Equal(t, before, after, "foreign execution tenant must not inspect then mutate the local target")
		writeRead := types.WithLegacyReadScope(read)
		require.NoError(t, linker.UpdateBacklink(writeRead, "public-two", next.Slug, sibling.Slug, true))
		require.NoError(t, types.CheckLegacyReadScope(db.WithContext(writeRead)),
			"write-internal observations must not contaminate the shared response scope")
		require.NoError(t, linker.UpdateBacklink(writeRead, "public-two", next.Slug, sibling.Slug, false))
		require.NoError(t, types.CheckLegacyReadScope(db.WithContext(writeRead)))
		read = types.WithLegacyReadScope(read) // a subsequent independent browser request
	}
	c := b
	c.ID = "metadata-current-c"
	c.Title = "Current C"
	require.NoError(t, db.Create(&c).Error)
	require.NoError(t, db.Create(&types.Chunk{
		ID: "metadata-c-chunk", TenantID: 1, KnowledgeBaseID: "public-two",
		KnowledgeID: c.ID, Content: "Unrelated Current C", ChunkType: "text", IsEnabled: true,
	}).Error)
	f.Approve(t, "knowledge", c.ID, "inherit", "ordinary")
	cWork, err := repository.BeginWikiPublishedSourceRefresh(ctx, repo, "public-two", c.ID)
	require.NoError(t, err)
	cWork, _ = repository.StartWikiInputTrace(cWork, c.ID)
	cPage := &types.WikiPage{
		ID: "metadata-healthy-c", TenantID: 1, KnowledgeBaseID: "public-two", Slug: "concept/current-c",
		Title: "Current C", Content: "Unrelated healthy C", PageType: "concept", Status: "published", Version: 1,
		SourceRefs: types.StringArray{c.ID}, LastEditSource: types.WikiEditSourcePipeline,
	}
	require.NoError(t, repo.Create(cWork, cPage))
	_, err = repo.GetBySlug(read, "public-two", cPage.Slug)
	require.NoError(t, err)
	_, err = repo.GetBySlug(read, "public-two", next.Slug)
	require.NoError(t, err)
	if mode == "concurrent_backlink_revoke" {
		wikiMetadataGenuineConcurrentRevoke(t, db, repo, read, &next, sibling, cPage, b.ID)
		return // this case withdraws B; the other genuine modes cover A rejoin
	}
	hash := sha256.Sum256([]byte(records[0].Manifest))
	restore := recycle.RestoreCommand{
		TenantID: 1, KBID: "public-two", ActorID: "A", RecordID: records[0].ID,
		OperationID: "metadata-genuine-restore", ExpectedVersion: 1, ManifestDigest: hex.EncodeToString(hash[:]), IndexesVerified: true,
	}
	_, err = recycle.New(db).BeginRestore(ctx, restore)
	require.NoError(t, err)
	restore.ExpectedVersion++
	_, err = recycle.New(db).FinishRestore(ctx, restore)
	require.NoError(t, err)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error { return repository.ReconcileRestoredAssetWiki(ctx, tx, 1, "public-two", a.ID) }))
	_, err = repo.GetBySlug(read, "public-two", next.Slug)
	require.NoError(t, err, "B-only receipt remains valid during A rejoin")
	rejoin, err := repository.BeginWikiPublishedSourceRefresh(ctx, repo, "public-two", a.ID)
	require.NoError(t, err)
	rejoin, _ = repository.StartWikiInputTrace(rejoin, a.ID, b.ID)
	joinedOutput, err := repository.ParseWikiAssetReconstructionOutput(rejoin,
		`{"supported":true,"title":"Current B","aliases":["B current"],"summary":"Fresh A and B","markdown":"Independently fresh A and B"}`)
	require.NoError(t, err)
	joined := next
	joined.Summary = "Fresh A and B"
	joined.Content = "Independently fresh A and B"
	joined.SourceRefs = types.StringArray{a.ID, b.ID}
	rejoin, err = repository.WithParsedWikiAssetReconstruction(rejoin, &joined, joinedOutput)
	require.NoError(t, err)
	require.NoError(t, repo.Create(rejoin, &joined))
	require.NoError(t, repository.CheckOrdinarySourceSealForTest(rejoin, db, &joined))
	read = types.WithLegacyReadScope(read) // fresh request after the independent rejoin publication
	current, err := repo.GetBySlug(read, "public-two", joined.Slug)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{a.ID, b.ID}, []string(current.SourceRefs))
	require.NotContains(t, current.Aliases, "A_ONLY_REVOKED_ALIAS")
	require.NoError(t, types.CheckLegacyReadScope(db.WithContext(read)))
	var guardedRevisions, physicalRevisions int64
	require.NoError(t, db.Table("wiki_page_revisions").Where("page_id=?", page.ID).Count(&guardedRevisions).Error)
	// Retention is physical storage, distinct from caller visibility. This
	// test-owned metadata-only scalar bypasses projection without releasing a
	// revision body, inventing history or changing any ordinary read guard.
	require.NoError(t, db.Raw(`SELECT count(*) FROM wiki_page_revisions
 WHERE tenant_id=? AND knowledge_base_id=? AND page_id=? AND version<?`,
		1, "public-two", page.ID, joined.Version).Scan(&physicalRevisions).Error)
	t.Logf("superseded history guarded_count=%d physical_count=%d", guardedRevisions, physicalRevisions)
	require.Positive(t, physicalRevisions, "protected superseded history must actually remain stored")
}
