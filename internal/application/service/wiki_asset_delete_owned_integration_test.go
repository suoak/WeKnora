package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/recycle"
	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	ifaces "github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Exercise the actual service, native backlink store, retained revisions and
// chunk repository. Only the model response is the existing offline producer
// fixture; all generation, parsing, publication and receipt work is real.
// WikiAssetDeleteOwnedTestFixture contains isolated real services and plain
// fixture identities only. No generation proof or authority context escapes.
type WikiAssetDeleteOwnedTestFixture struct {
	DB                                         *gorm.DB
	Wiki                                       ifaces.WikiPageService
	KB                                         ifaces.KnowledgeBaseService
	TargetID, NeighborID, OriginalID, SourceID string
	Holds, Revisions                           int64
}

// NewWikiAssetDeleteOwnedTestFixture is compiled only into this package's test
// binary so external service_test can compose the real handler without cycles.
func NewWikiAssetDeleteOwnedTestFixture(t *testing.T) WikiAssetDeleteOwnedTestFixture {
	t.Helper()
	t.Setenv("WIKI_SELECTION_NATIVE_TEST", "false") // isolated real SQLite only
	db, ingest, original := wikiPublishedSourceFixtureSchema(t, true, func(db *gorm.DB) {
		// Explicit isolated fixture configuration, before producer/seal capture.
		// Preserve real handler validation and the production default.
		require.NoError(t, db.Model(&types.KnowledgeBase{}).Where("id=? AND tenant_id=?", "public-two", 1).
			Update("indexing_strategy", types.IndexingStrategy{WikiEnabled: true}).Error)
		kb, err := repository.NewKnowledgeBaseRepository(db).GetKnowledgeBaseByID(types.WithExecutionTenant(context.Background(), 1), "public-two")
		require.NoError(t, err)
		require.True(t, kb.IsWikiEnabled())
	}, false, true)
	assertWikiAssetDeleteNativeSchema(t, db, "fixture_complete")
	db = types.EnablePrivateKBGuards(types.EnableLegacyReadGuards(db))
	db, err := types.EnableAssetLifecycleGuards(db)
	require.NoError(t, err)
	require.Equal(t, "sqlite", db.Name())
	pages := ingest.wikiService.(*wikiPageService)
	pages.repo = repository.NewWikiPageRepository(db)
	pages.chunkRepo = repository.NewChunkRepository(db)
	ingest.chunkRepo = pages.chunkRepo
	ingest.knowledgeSvc.(*knowledgeService).repo = repository.NewKnowledgeRepository(db)
	ctx := types.WithExecutionTenant(context.Background(), 1)
	const kb, targetID, targetSlug, neighborSlug = "public-two", "service-owned-delete", "index", "summary/healthy-b"
	// Seed a real persisted retrieval chunk through the actual repository.
	// Wiki chunks are excluded from producer source text. Create it before
	// capturing any source generation/epochs; no receipt is patched later.
	require.NoError(t, pages.chunkRepo.CreateChunks(ctx, []*types.Chunk{{
		ID: "wp-" + targetID, TenantID: 1, KnowledgeBaseID: kb, KnowledgeID: "other-current",
		ChunkType: types.ChunkTypeWikiPage, Content: "SYNCED_WIKI_DELETE_CONTROL", IsEnabled: true,
	}}))
	neighborWork, err := ingest.personalWikiProofContext(ctx, kb, "other-current")
	require.NoError(t, err)
	neighborTrace, _ := repository.StartWikiInputTrace(neighborWork, "other-current")
	neighbor, err := pages.CreatePage(neighborTrace, &types.WikiPage{
		ID: "service-delete-neighbor", TenantID: 1, KnowledgeBaseID: kb, Slug: neighborSlug,
		Title: "Healthy B", PageType: types.WikiPageTypeSummary, Content: "CURRENT_B_NEIGHBOR", Summary: "CURRENT_B_INDEX_INPUT",
		SourceRefs: types.StringArray{"other-current"},
	})
	require.NoError(t, err)
	initial, err := ingest.personalWikiProofContext(ctx, kb, "public-two-doc", "other-current")
	require.NoError(t, err)
	trace, _ := repository.StartWikiInputTrace(initial, "public-two-doc", "other-current")
	target, err := pages.CreatePage(trace, &types.WikiPage{
		ID: targetID, TenantID: 1, KnowledgeBaseID: kb, Slug: targetSlug, Title: "Index",
		PageType: types.WikiPageTypeIndex, Content: "INITIAL_PIPELINE_DELETE_BODY [[" + neighborSlug + "]]",
		SourceRefs: types.StringArray{"public-two-doc", "other-current"},
	})
	require.NoError(t, err)
	require.Equal(t, types.WikiEditSourcePipeline, target.LastEditSource)
	require.Empty(t, target.LastEditorID)
	var source types.Knowledge
	require.NoError(t, db.WithContext(ctx).First(&source, "id=?", "public-two-doc").Error)
	_, err = recycle.New(db).Trash(ctx, recycle.TrashCommand{
		TenantID: 1, KBID: kb, ActorID: "A", OperationID: "service-delete-trash",
		Items: []recycle.Selection{{ID: source.ID, UpdatedAt: source.UpdatedAt}},
	})
	require.NoError(t, err)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		return repository.QueueAssetWikiRepairs(ctx, tx, 1, kb, source.ID)
	}))
	work, err := ingest.personalWikiProofContext(ctx, kb, "other-current")
	require.NoError(t, err)
	indexTarget, held, err := repository.WikiAssetIndexTarget(work, pages.repo, kb)
	require.NoError(t, err)
	require.True(t, held)
	require.NotNil(t, indexTarget)
	require.Equal(t, targetID, indexTarget.ID)
	inputs, sources, err := repository.WikiAssetIndexInputs(work, pages.repo, kb)
	require.NoError(t, err)
	require.Len(t, inputs, 1)
	require.Equal(t, neighbor.ID, inputs[0].ID)
	require.Equal(t, types.StringArray{"other-current"}, sources)
	// Use the real separate index protocol. Fresh concept output correctly
	// forbids internal links; no concept parser/receipt is weakened here.
	model := &derivedRefreshModel{answer: "CURRENT_B_ONLY_INDEX [[" + neighborSlug + "]]"}
	handled, err := ingest.rebuildAssetWikiIndex(work, model, WikiIngestPayload{TenantID: 1, KnowledgeBaseID: kb}, "en", "")
	require.NoError(t, err)
	require.True(t, handled)
	require.Equal(t, 1, model.calls)
	for _, message := range model.messages {
		require.NotContains(t, message.Content, "INITIAL_PIPELINE_DELETE_BODY")
		require.NotContains(t, message.Content, "SYNCED_WIKI_DELETE_CONTROL")
	}
	web := func() context.Context {
		return types.WithLocalSourceContentRead(types.WithLegacyReadScope(documentaccess.Web("A", 1)))
	}
	require.False(t, repository.WikiDocumentSelectionForKB(kb))
	visible, err := pages.GetPageBySlug(web(), kb, targetSlug)
	require.NoError(t, err)
	require.Equal(t, targetID, visible.ID)
	require.Equal(t, 2, visible.Version)
	require.Equal(t, types.WikiPageTypeIndex, visible.PageType)
	require.Equal(t, types.WikiPageStatusPublished, visible.Status)
	require.Contains(t, visible.OutLinks, neighborSlug)
	require.Equal(t, types.StringArray{"other-current"}, visible.SourceRefs)
	require.Equal(t, types.WikiEditSourcePipeline, visible.LastEditSource)
	require.Empty(t, visible.LastEditorID)
	affected, err := types.WikiAssetMetadataAffected(db, visible)
	require.NoError(t, err)
	require.True(t, affected, "healthy service case must reach a genuinely affected current receipt")
	linked, err := pages.GetPageBySlug(web(), kb, neighborSlug)
	require.NoError(t, err)
	require.Equal(t, neighbor.ID, linked.ID)
	require.Contains(t, linked.InLinks, targetSlug, "actual CreatePage/updateInLinks must establish backlink")
	count := func(table, predicate string, args ...any) int64 {
		t.Helper()
		var n int64
		require.NoError(t, db.Table(table).Where(predicate, args...).Count(&n).Error)
		return n
	}
	holdsBefore := count("knowledge_asset_wiki_holds", "page_id=?", targetID)
	require.Positive(t, holdsBefore)
	chunkCount := func() int64 {
		t.Helper()
		var n int64
		require.NoError(t, db.Raw("SELECT count(*) FROM chunks WHERE id=? AND deleted_at IS NULL", "wp-"+targetID).Scan(&n).Error)
		return n
	}
	require.EqualValues(t, 1, chunkCount(), "actual retrieval chunk must exist before deletion")
	var revisionsBefore int64
	require.NoError(t, db.Raw("SELECT count(*) FROM wiki_page_revisions WHERE page_id=?", targetID).Scan(&revisionsBefore).Error)
	require.Positive(t, revisionsBefore)
	assertWikiAssetDeleteNativeSchema(t, db, "before_delete")
	return WikiAssetDeleteOwnedTestFixture{DB: db, Wiki: pages,
		KB:       &knowledgeBaseService{repo: repository.NewKnowledgeBaseRepository(db)},
		TargetID: targetID, NeighborID: neighbor.ID, OriginalID: original.ID, SourceID: source.ID,
		Holds: holdsBefore, Revisions: revisionsBefore}
}

func TestWikiAssetDeleteOwnedServiceIntegration(t *testing.T) {
	t.Run("healthy", func(t *testing.T) {
		data := NewWikiAssetDeleteOwnedTestFixture(t)
		db, pages := data.DB, data.Wiki
		const kb, targetID, targetSlug, neighborSlug = "public-two", "service-owned-delete", "index", "summary/healthy-b"
		web := func() context.Context {
			return types.WithLocalSourceContentRead(types.WithLegacyReadScope(documentaccess.Web("A", 1)))
		}
		count := func(table, predicate string, args ...any) int64 {
			t.Helper()
			var n int64
			require.NoError(t, db.Table(table).Where(predicate, args...).Count(&n).Error)
			return n
		}
		chunkCount := func() int64 {
			t.Helper()
			var n int64
			require.NoError(t, db.Raw("SELECT count(*) FROM chunks WHERE id=? AND deleted_at IS NULL", "wp-"+targetID).Scan(&n).Error)
			return n
		}
		holdsBefore, revisionsBefore := data.Holds, data.Revisions
		var linked *types.WikiPage
		var err error
		t.Log("SERVICE_DELETE_GENUINE_STAGE affected_read_backlink_history_hold_ready")
		deleteErr := pages.DeletePage(web(), kb, targetSlug)
		if deleteErr != nil {
			// Preserve evidence of atomic rollback at the actual first service
			// failure; this does not turn the healthy acceptance into success.
			var live, history int64
			require.NoError(t, db.Raw("SELECT count(*) FROM wiki_pages WHERE id=? AND deleted_at IS NULL", targetID).Scan(&live).Error)
			require.EqualValues(t, 1, live)
			require.NoError(t, db.Raw("SELECT count(*) FROM wiki_page_revisions WHERE page_id=?", targetID).Scan(&history).Error)
			require.Equal(t, revisionsBefore, history)
			require.EqualValues(t, 1, chunkCount())
			linked, readErr := pages.GetPageBySlug(web(), kb, neighborSlug)
			require.NoError(t, readErr)
			require.Contains(t, linked.InLinks, targetSlug)
		}
		require.NoError(t, deleteErr, "actual healthy affected DeletePage must complete all native callbacks")
		_, err = pages.GetPageBySlug(web(), kb, targetSlug)
		require.ErrorIs(t, err, repository.ErrWikiPageNotFound)
		linked, err = pages.GetPageBySlug(web(), kb, neighborSlug)
		require.NoError(t, err)
		require.NotContains(t, linked.InLinks, targetSlug)
		require.Zero(t, chunkCount(), "real chunk repository must remove synced retrieval chunk")
		var softDeleted int64
		require.NoError(t, db.Raw("SELECT count(*) FROM chunks WHERE id=? AND deleted_at IS NOT NULL", "wp-"+targetID).Scan(&softDeleted).Error)
		require.EqualValues(t, 1, softDeleted, "normal chunk deletion retains the soft-deleted physical row")
		require.Equal(t, holdsBefore, count("knowledge_asset_wiki_holds", "page_id=?", targetID))
		var retained int64
		require.NoError(t, db.Raw("SELECT count(*) FROM wiki_page_revisions WHERE page_id=?", targetID).Scan(&retained).Error)
		require.Equal(t, revisionsBefore, retained, "held historical snapshots remain protected")
		var untouched int64
		require.NoError(t, db.Raw("SELECT count(*) FROM wiki_pages WHERE id=? AND deleted_at IS NULL", data.OriginalID).Scan(&untouched).Error)
		require.EqualValues(t, 1, untouched)
		currentSource, err := repository.NewKnowledgeRepository(db).GetKnowledgeByID(web(), 1, "other-current")
		require.NoError(t, err)
		require.Equal(t, "other-current", currentSource.ID)
		var denied types.Knowledge
		require.Error(t, db.WithContext(web()).First(&denied, "id=?", data.SourceID).Error)
		require.Empty(t, denied.ID)
		require.Empty(t, denied.Title)
	})
}

// Bounded schema metadata only. Never restore triggers or repair schema here:
// these definitions must be supplied by the real formal migrations.
func assertWikiAssetDeleteNativeSchema(t *testing.T, db *gorm.DB, phase string) {
	t.Helper()
	root, err := os.Getwd()
	require.NoError(t, err)
	for {
		if _, err := os.Stat(filepath.Join(root, "go.mod")); err == nil {
			break
		}
		parent := filepath.Dir(root)
		require.NotEqual(t, root, parent)
		root = parent
	}
	formal, err := os.ReadFile(filepath.Join(root, "migrations", "sqlite", "003071_knowledge_asset_wiki_guard.up.sql"))
	require.NoError(t, err)
	canonical := func(sql string) string {
		return strings.Join(strings.Fields(strings.TrimSuffix(strings.TrimSpace(sql), ";")), " ")
	}
	matches := regexp.MustCompile(`(?s)CREATE TRIGGER ([a-z_]+)\b.*?END;`).FindAllStringSubmatch(string(formal), -1)
	require.Len(t, matches, 8)
	expected := map[string]string{}
	var names []string
	for _, match := range matches {
		expected[match[1]] = canonical(match[0])
		names = append(names, match[1])
	}
	sort.Strings(names)
	var guards []struct{ Name, SQL string }
	require.NoError(t, db.Raw("SELECT name,sql FROM sqlite_master WHERE type='trigger' AND name IN ? AND length(sql)<=32768 ORDER BY name LIMIT 9", names).Scan(&guards).Error)
	require.Len(t, guards, len(names), "all formal native page/revision/hold guards must exist")
	for _, guard := range guards {
		actual := canonical(guard.SQL)
		require.Equal(t, expected[guard.Name], actual, "native trigger definition must match formal migration")
		t.Logf("SERVICE_DELETE_NATIVE_SCHEMA phase=%s trigger=%s sha256=%x", phase, guard.Name, sha256.Sum256([]byte(actual)))
	}
	var version int
	var dirty bool
	require.NoError(t, db.Raw("SELECT version,dirty FROM schema_migrations").Row().Scan(&version, &dirty))
	require.Equal(t, 3073, version)
	require.False(t, dirty)
	var tables []struct{ Name, SQL string }
	require.NoError(t, db.Raw("SELECT name,sql FROM sqlite_master WHERE type='table' AND name IN ('wiki_pages','wiki_page_revisions','knowledge_asset_wiki_holds') AND length(sql)<=65536 ORDER BY name LIMIT 4").Scan(&tables).Error)
	require.Len(t, tables, 3)
	for _, table := range tables {
		t.Logf("SERVICE_DELETE_NATIVE_SCHEMA phase=%s table=%s sha256=%x", phase, table.Name, sha256.Sum256([]byte(canonical(table.SQL))))
	}
	t.Logf("SERVICE_DELETE_NATIVE_SCHEMA phase=%s version=%d dirty=%t formal_sha256=%x", phase, version, dirty, sha256.Sum256(formal))
}

// This is a storage-policy test, not a serving grant: adversarial revision
// attribution is deliberately inserted through normal GORM writes. Holds and
// their resolution come from the real lifecycle service and native schema.
func TestWikiDeleteRevisionsNativeRetention(t *testing.T) {
	t.Setenv("WIKI_SELECTION_NATIVE_TEST", "false")
	db, ingest, held := wikiPublishedSourceFixtureSchema(t, true, nil, false, true)
	// Reconciliation intentionally does no work without installed lifecycle guards.
	db, guardErr := types.EnableAssetLifecycleGuards(db)
	require.NoError(t, guardErr)
	repo := repository.NewWikiPageRepository(db)
	ingest.wikiService.(*wikiPageService).repo = repo
	ctx := types.WithExecutionTenant(context.Background(), 1)
	add := func(id, page string, tenant uint64, version int, source, editor string) {
		t.Helper()
		require.NoError(t, db.Create(&types.WikiPageRevision{ID: id, TenantID: tenant,
			KnowledgeBaseID: "public-two", PageID: page, Slug: "concept/storage-control",
			Version: version, EditSource: source, EditorID: editor, EditedAt: time.Now(), CreatedAt: time.Now()}).Error)
	}
	exists := func(id string, want int64) {
		t.Helper()
		var count int64
		require.NoError(t, db.Raw("SELECT count(*) FROM wiki_page_revisions WHERE id=?", id).Scan(&count).Error)
		require.Equal(t, want, count, id)
	}
	add("held-generated", held.ID, 1, 10, types.WikiEditSourcePipeline, "")
	add("held-authored", held.ID, 1, 11, types.WikiEditSourceUser, "A")
	// A foreign-tenant row with the same pageID must not inherit tenant1's hold.
	add("foreign-generated", held.ID, 99, 12, types.WikiEditSourcePipeline, "")
	var source types.Knowledge
	require.NoError(t, db.WithContext(ctx).First(&source, "id=?", "public-two-doc").Error)
	records, err := recycle.New(db).Trash(ctx, recycle.TrashCommand{TenantID: 1, KBID: "public-two", ActorID: "A",
		OperationID: "revision-retention-trash", Items: []recycle.Selection{{ID: source.ID, UpdatedAt: source.UpdatedAt}}})
	require.NoError(t, err)
	var hold struct {
		PageVersion int
		ResolvedAt  *time.Time
	}
	require.NoError(t, db.Table("knowledge_asset_wiki_holds").Select("page_version,resolved_at").Where("tenant_id=? AND page_id=?", 1, held.ID).Take(&hold).Error)
	require.Equal(t, held.Version, hold.PageVersion)
	require.NotEqual(t, 10, hold.PageVersion, "old-version revision is retained by a page hold")
	require.Nil(t, hold.ResolvedAt)
	require.NoError(t, repo.DeleteRevisionsByPage(ctx, held.ID))
	exists("held-generated", 1)
	exists("held-authored", 1)
	exists("foreign-generated", 0)
	digest := sha256.Sum256([]byte(records[0].Manifest))
	restore := recycle.RestoreCommand{TenantID: 1, KBID: "public-two", ActorID: "A", RecordID: records[0].ID,
		OperationID: "revision-retention-restore", ExpectedVersion: 1, ManifestDigest: hex.EncodeToString(digest[:]), IndexesVerified: true}
	_, err = recycle.New(db).BeginRestore(ctx, restore)
	require.NoError(t, err)
	restore.ExpectedVersion++
	_, err = recycle.New(db).FinishRestore(ctx, restore)
	require.NoError(t, err)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		return repository.ReconcileRestoredAssetWiki(ctx, tx, 1, "public-two", source.ID)
	}))
	require.NoError(t, db.Table("knowledge_asset_wiki_holds").Select("page_version,resolved_at").Where("tenant_id=? AND page_id=?", 1, held.ID).Take(&hold).Error)
	require.NotNil(t, hold.ResolvedAt)
	require.NoError(t, repo.DeleteRevisionsByPage(ctx, held.ID))
	exists("held-generated", 1)
	exists("held-authored", 1)
	work, err := ingest.personalWikiProofContext(ctx, "public-two", "other-current")
	require.NoError(t, err)
	trace, _ := repository.StartWikiInputTrace(work, "other-current")
	unheld, err := ingest.wikiService.CreatePage(trace, &types.WikiPage{ID: "unheld-retention-control", TenantID: 1,
		KnowledgeBaseID: "public-two", Slug: "summary/retention", Title: "Retention", PageType: types.WikiPageTypeSummary,
		Content: "CURRENT_B_RETENTION", SourceRefs: types.StringArray{"other-current"}})
	require.NoError(t, err)
	add("unheld-generated", unheld.ID, 1, 10, types.WikiEditSourcePipeline, "")
	add("unheld-authored", unheld.ID, 1, 11, types.WikiEditSourceUser, "A")
	add("unheld-unknown", unheld.ID, 1, 12, "", "")
	add("unheld-editor", unheld.ID, 1, 13, types.WikiEditSourcePipeline, "A")
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, repo.DeleteRevisionsByPage(canceled, unheld.ID), context.Canceled)
	exists("unheld-generated", 1)
	operational := errors.New("native revision delete operational control")
	require.NoError(t, db.Callback().Delete().Before("gorm:delete").Register("test:revision_operational", func(tx *gorm.DB) {
		if tx.Statement.Table == "wiki_page_revisions" {
			tx.AddError(operational)
		}
	}))
	require.ErrorIs(t, repo.DeleteRevisionsByPage(ctx, unheld.ID), operational)
	exists("unheld-generated", 1)
	require.NoError(t, db.Callback().Delete().Remove("test:revision_operational"))
	require.NoError(t, repo.DeleteRevisionsByPage(ctx, unheld.ID))
	exists("unheld-generated", 0)
	exists("unheld-authored", 1)
	exists("unheld-unknown", 1)
	exists("unheld-editor", 1)
	exists("held-generated", 1)
	exists("held-authored", 1)
	assertWikiAssetDeleteNativeSchema(t, db, "retention_controls_complete")
}
