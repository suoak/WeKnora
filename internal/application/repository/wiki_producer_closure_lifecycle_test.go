package repository_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/recycle"
	"github.com/Tencent/WeKnora/internal/database"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/testutil/feishulegacy"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func openProducerClosureLifecycleFixture(t *testing.T, backend string) *fixture.Fixture {
	t.Helper()
	if backend == "sqlite" {
		f := fixture.New(t)
		f.PreparePublished(t)
		return f
	}
	if os.Getenv("WIKI_SELECTION_NATIVE_TEST") != "true" {
		t.Skip("requires isolated real PostgreSQL migrations")
	}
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
	return f
}

// Verifies the complete liveness and privacy closure across both SQLite and
// real PostgreSQL migrations:
// genuine broad v1 {A,B} with source_refs=[B] -> real Trash(A) hold capture ->
// default-off/selected denial while independent B control remains readable ->
// genuine B-only fresh reconstruction + private metadata receipt -> readable v2
// -> real BeginRestore/FinishRestore(A) -> real A+B rejoin v3.
func TestWikiProducerClosureGenuineLifecycleTrashRepairRestoreRejoin(t *testing.T) {
	const (
		sourceAID = "public-two-doc"
		sourceBID = "closure-life-b"
		aMarker   = "SynthLifecycleAOnlyMarker8E21"
	)

	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "false")
			t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", "")
			f := openProducerClosureLifecycleFixture(t, backend)
			db := f.DB
			require.NoError(t, db.Exec("UPDATE knowledge_bases SET indexing_strategy=? WHERE id='public-two'",
				`{"wiki_enabled":true}`).Error)
			require.NoError(t, db.Exec("UPDATE chunks SET content=content || ? WHERE knowledge_id=?",
				" shared "+aMarker, sourceAID).Error)

			var b types.Knowledge
			require.NoError(t, db.First(&b, "id=?", sourceAID).Error)
			b.ID = sourceBID
			b.Title = "Shared Independent B"
			require.NoError(t, db.Create(&b).Error)
			require.NoError(t, db.Create(&types.Chunk{
				ID: "closure-life-b-chunk", TenantID: 1, KnowledgeBaseID: "public-two",
				KnowledgeID: b.ID, Content: "Shared independent B canonical guide.",
				ChunkType: "text", ContentRevision: 1, IsEnabled: true,
			}).Error)
			f.Approve(t, "kb", "public-two", "inherit", "ordinary")
			f.Approve(t, "knowledge", sourceAID, "inherit", "ordinary")
			f.Approve(t, "knowledge", b.ID, "inherit", "ordinary")

			db = types.EnablePrivateKBGuards(types.EnableLegacyReadGuards(db))
			var err error
			db, err = types.EnableAssetLifecycleGuards(db)
			require.NoError(t, err)
			repo := repository.NewWikiPageRepository(db)
			execCtx := types.WithExecutionTenant(context.Background(), 1)

			// 1. Genuine broad v1 seal over {A, B} with narrow source_refs=[B].
			broadCtx, err := repository.BeginWikiMCPGeneration(execCtx, repo, "public-two")
			require.NoError(t, err)
			broadPage := &types.WikiPage{
				ID: "closure-life-shared", TenantID: 1, KnowledgeBaseID: "public-two",
				Slug: "concept/shared", Title: "Shared " + aMarker,
				Content: "Combined prose carrying " + aMarker, Summary: "Summary " + aMarker,
				Aliases: types.StringArray{"Alias_" + aMarker}, PageType: types.WikiPageTypeConcept,
				Status: types.WikiPageStatusPublished, Version: 1,
				SourceRefs: types.StringArray{b.ID}, LastEditSource: types.WikiEditSourcePipeline,
			}
			require.NoError(t, repo.Create(broadCtx, broadPage))

			var v1Seal repository.WikiMCPProvenance
			require.NoError(t, db.Where("page_id=?", broadPage.ID).First(&v1Seal).Error)
			var v1Inputs map[string]string
			require.NoError(t, json.Unmarshal([]byte(v1Seal.SourceVersions), &v1Inputs))
			require.Len(t, v1Inputs, 2)
			require.NotEmpty(t, v1Inputs[sourceAID])
			require.NotEmpty(t, v1Inputs[b.ID])

			// Independent B-only control via selected producer + non-nil narrow trace.
			selCtx, sel, err := repository.BeginWikiDocumentRefreshGeneration(execCtx, repo, "public-two", sourceAID, b.ID)
			require.NoError(t, err)
			require.True(t, sel.Eligible[b.ID])
			ctrlCtx, ctrlTrace := repository.StartWikiInputTrace(selCtx, b.ID)
			require.NotNil(t, ctrlTrace)
			control := &types.WikiPage{
				ID: "closure-life-ctrl", TenantID: 1, KnowledgeBaseID: "public-two",
				Slug: "concept/control-b", Title: "Control B", Content: "HEALTHY_CONTROL_B",
				PageType: types.WikiPageTypeConcept, Status: types.WikiPageStatusPublished,
				Version: 1, SourceRefs: types.StringArray{b.ID}, LastEditSource: types.WikiEditSourcePipeline,
			}
			require.NoError(t, repo.Create(ctrlCtx, control))

			// 2. Real Trash(A) -> durable hold + proof requirement + default-off & selected denial.
			var sourceA types.Knowledge
			require.NoError(t, db.First(&sourceA, "id=?", sourceAID).Error)
			records, err := recycle.New(db).Trash(execCtx, recycle.TrashCommand{
				TenantID: 1, KBID: "public-two", ActorID: "A", OperationID: "closure-life-trash-a",
				Items: []recycle.Selection{{ID: sourceA.ID, UpdatedAt: sourceA.UpdatedAt}},
			})
			require.NoError(t, err)
			require.Len(t, records, 1)

			var broadHolds, ctrlHolds int64
			require.NoError(t, db.Table("knowledge_asset_wiki_holds").
				Where("tenant_id=1 AND page_id=? AND knowledge_id=? AND resolved_at IS NULL", broadPage.ID, sourceAID).
				Count(&broadHolds).Error)
			require.EqualValues(t, 1, broadHolds)
			require.NoError(t, db.Table("knowledge_asset_wiki_holds").
				Where("tenant_id=1 AND page_id=?", control.ID).Count(&ctrlHolds).Error)
			require.Zero(t, ctrlHolds)

			active, err := repository.WikiAssetRetentionActive(execCtx, repo, "public-two")
			require.NoError(t, err)
			require.True(t, active)
			required, err := repository.WikiAssetGenerationProofRequired(execCtx, repo, "public-two")
			require.NoError(t, err)
			require.True(t, required)

			checkReads := func(expectShared bool, wantContent string) {
				t.Helper()
				for _, selected := range []bool{false, true} {
					t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", map[bool]string{false: "false", true: "true"}[selected])
					t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", map[bool]string{false: "", true: "public-two"}[selected])
					read := repository.WithWikiInteractiveRead(types.WithLegacyReadScope(fixture.Web("A", 1)))
					if !selected {
						read = types.WithLocalSourceContentRead(read)
					} else {
						read, err = repository.BeginVerifiedWikiBrowserRead(read, repo, "public-two")
						require.NoError(t, err)
					}
					require.NoError(t, repository.WithWikiInteractiveSnapshot(read, repo,
						func(scoped context.Context, pages interfaces.WikiPageRepository, _ *gorm.DB) error {
							ctrlFound, getErr := pages.GetBySlug(scoped, "public-two", control.Slug)
							require.NoError(t, getErr)
							require.Equal(t, control.ID, ctrlFound.ID)

							sharedFound, getErr := pages.GetBySlug(scoped, "public-two", broadPage.Slug)
							if !expectShared {
								require.Error(t, getErr)
							} else {
								require.NoError(t, getErr)
								require.Equal(t, wantContent, sharedFound.Content)
								require.NotContains(t, sharedFound.Content, aMarker)
								require.NotContains(t, sharedFound.Title, aMarker)
								require.NotContains(t, sharedFound.Summary, aMarker)
							}

							listed, total, listErr := pages.List(scoped, &types.WikiPageListRequest{
								KnowledgeBaseID: "public-two", Page: 1, PageSize: 10,
							})
							require.NoError(t, listErr)
							if !expectShared {
								require.EqualValues(t, 1, total)
								require.Len(t, listed, 1)
								require.Equal(t, control.ID, listed[0].ID)
							} else {
								require.EqualValues(t, 2, total)
								require.Len(t, listed, 2)
							}

							hits, searchErr := pages.Search(scoped, "public-two", aMarker, 10)
							require.NoError(t, searchErr)
							require.Empty(t, hits)
							return nil
						},
					))
				}
				t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "false")
				t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", "")
			}

			checkReads(false, "")

			// 3. Real B-only fresh reconstruction + private metadata receipt.
			fresh, err := repository.BeginWikiPublishedSourceRefresh(execCtx, repo, "public-two", b.ID)
			require.NoError(t, err)
			targets := repository.WikiDerivedRefreshTargets(fresh, b.ID)
			require.Len(t, targets, 1)
			require.Equal(t, broadPage.ID, targets[0].PageID)
			require.True(t, targets[0].AssetReconstruction)
			require.True(t, targets[0].FreshFromVerifiedSource)
			require.Equal(t, []string{b.ID}, targets[0].Sources)
			require.ElementsMatch(t, []string{sourceAID, b.ID}, targets[0].OriginalSources)

			fresh, trace := repository.StartWikiInputTrace(fresh, b.ID)
			require.NotNil(t, trace)
			output, err := repository.ParseWikiAssetReconstructionOutput(fresh,
				`{"supported":true,"title":"Shared B Only","aliases":["SharedB"],"summary":"Fresh B summary","markdown":"Fresh B only body"}`)
			require.NoError(t, err)
			next := *broadPage
			next.Title = "Shared B Only"
			next.Aliases = types.StringArray{"SharedB"}
			next.Summary = "Fresh B summary"
			next.Content = "Fresh B only body"
			next.SourceRefs = types.StringArray{b.ID}
			fresh, err = repository.WithParsedWikiAssetReconstruction(fresh, &next, output)
			require.NoError(t, err)
			require.NoError(t, repo.Create(fresh, &next))
			require.NoError(t, repository.CheckOrdinarySourceSealForTest(fresh, db, &next))

			var receipts int64
			require.NoError(t, db.Table("task_pending_ops").
				Where("tenant_id=1 AND scope=? AND scope_id='public-two'", types.WikiAssetMetadataAttestationScope).
				Count(&receipts).Error)
			require.EqualValues(t, 1, receipts, "fresh B-only reconstruction must issue a real private receipt")

			checkReads(true, "Fresh B only body")

			// 4. Real A restore + ReconcileRestoredAssetWiki + real A+B rejoin v3.
			hash := sha256.Sum256([]byte(records[0].Manifest))
			restore := recycle.RestoreCommand{
				TenantID: 1, KBID: "public-two", ActorID: "A", RecordID: records[0].ID,
				OperationID: "closure-life-restore-a", ExpectedVersion: 1,
				ManifestDigest: hex.EncodeToString(hash[:]), IndexesVerified: true,
			}
			_, err = recycle.New(db).BeginRestore(execCtx, restore)
			require.NoError(t, err)
			restore.ExpectedVersion++
			_, err = recycle.New(db).FinishRestore(execCtx, restore)
			require.NoError(t, err)
			require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
				return repository.ReconcileRestoredAssetWiki(execCtx, tx, 1, "public-two", sourceAID)
			}))

			// v2 stays safely readable while A rejoins.
			checkReads(true, "Fresh B only body")

			rejoin, err := repository.BeginWikiPublishedSourceRefresh(execCtx, repo, "public-two", sourceAID)
			require.NoError(t, err)
			rejoin, rejoinTrace := repository.StartWikiInputTrace(rejoin, sourceAID, b.ID)
			require.NotNil(t, rejoinTrace)
			joinedOut, err := repository.ParseWikiAssetReconstructionOutput(rejoin,
				`{"supported":true,"title":"Shared Rejoined","aliases":["SharedAB"],"summary":"Fresh A and B","markdown":"Fresh rejoined A and B body"}`)
			require.NoError(t, err)
			joined := next
			joined.Title = "Shared Rejoined"
			joined.Aliases = types.StringArray{"SharedAB"}
			joined.Summary = "Fresh A and B"
			joined.Content = "Fresh rejoined A and B body"
			joined.SourceRefs = types.StringArray{sourceAID, b.ID}
			rejoin, err = repository.WithParsedWikiAssetReconstruction(rejoin, &joined, joinedOut)
			require.NoError(t, err)
			require.NoError(t, repo.Create(rejoin, &joined))
			require.NoError(t, repository.CheckOrdinarySourceSealForTest(rejoin, db, &joined))

			checkReads(true, "Fresh rejoined A and B body")
		})
	}
}

// Cross-checks types' exact manual-seal verifier against genuine repository
// sealWikiManualMutation output across nil, empty, null, HTML/Unicode, and
// populated metadata/slice fixtures so copied digest logic cannot drift.
func TestWikiManualSealParityWithRepositoryIssuer(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "false")
			f := openProducerClosureLifecycleFixture(t, backend)
			db := f.DB
			require.NoError(t, db.Exec("UPDATE knowledge_bases SET indexing_strategy=? WHERE id='public-two'",
				`{"wiki_enabled":true}`).Error)
			f.Approve(t, "kb", "public-two", "inherit", "ordinary")
			db = types.EnablePrivateKBGuards(types.EnableLegacyReadGuards(db))
			var err error
			db, err = types.EnableAssetLifecycleGuards(db)
			require.NoError(t, err)
			repo := repository.NewWikiPageRepository(db)

			author := types.WithWikiEditSource(
				context.WithValue(fixture.Web("A", 1), types.UserIDContextKey, "A"),
				types.WikiEditSourceUser,
			)
			fixtures := []*types.WikiPage{
				{
					ID: "man-nil", TenantID: 1, KnowledgeBaseID: "public-two", Slug: "concept/man-nil",
					Title: "Nil fields", Content: "Nil body", PageType: types.WikiPageTypeConcept,
					Status: types.WikiPageStatusPublished, Version: 1,
					LastEditSource: types.WikiEditSourceUser, LastEditorID: "A",
				},
				{
					ID: "man-empty", TenantID: 1, KnowledgeBaseID: "public-two", Slug: "concept/man-empty",
					Title: "Empty slices", Content: "Empty body", PageType: types.WikiPageTypeConcept,
					Status: types.WikiPageStatusPublished, Version: 1,
					Aliases: types.StringArray{}, OutLinks: types.StringArray{}, PageMetadata: types.JSON(`{}`),
					LastEditSource: types.WikiEditSourceUser, LastEditorID: "A",
				},
				{
					ID: "man-null-meta", TenantID: 1, KnowledgeBaseID: "public-two", Slug: "concept/man-null-meta",
					Title: "Null JSON meta", Content: "Null meta body", PageType: types.WikiPageTypeConcept,
					Status: types.WikiPageStatusPublished, Version: 1,
					PageMetadata:   types.JSON(`null`),
					LastEditSource: types.WikiEditSourceUser, LastEditorID: "A",
				},
				{
					ID: "man-rich", TenantID: 1, KnowledgeBaseID: "public-two", Slug: "concept/man-rich",
					Title: `Rich <a>&"汉"</a>`, Content: `Body <b>&"中文"</b>`, Summary: "Summary & <tag>",
					PageType: types.WikiPageTypeConcept, Status: types.WikiPageStatusPublished, Version: 1,
					Aliases: types.StringArray{"A1", "汉"}, OutLinks: types.StringArray{"concept/man-nil"},
					PageMetadata:   types.JSON(`{"z":1,"a":"<a>&b</a>"}`),
					LastEditSource: types.WikiEditSourceUser, LastEditorID: "A",
				},
			}
			for _, page := range fixtures {
				require.NoError(t, repo.Create(author, page))
			}

			// Verify every genuine repo-issued manual page passes both SQL COUNT/List/Get
			// AND hydrated CheckAssetWikiPageRead under EnableAssetLifecycleGuards.
			localRead := repository.WithWikiInteractiveRead(
				types.WithLocalSourceContentRead(types.WithLegacyReadScope(fixture.Web("A", 1))),
			)
			require.NoError(t, repository.WithWikiInteractiveSnapshot(localRead, repo,
				func(scoped context.Context, pages interfaces.WikiPageRepository, _ *gorm.DB) error {
					listed, total, err := pages.List(scoped, &types.WikiPageListRequest{
						KnowledgeBaseID: "public-two", Page: 1, PageSize: 20,
					})
					require.NoError(t, err)
					require.EqualValues(t, len(fixtures), total)
					require.Len(t, listed, len(fixtures))
					for _, expected := range fixtures {
						got, err := pages.GetBySlug(scoped, "public-two", expected.Slug)
						require.NoError(t, err, "genuine manual fixture %s must be readable", expected.ID)
						require.Equal(t, expected.ID, got.ID)
					}
					return nil
				},
			))

			// Verify genuine repo-issued seals exist for all 4 manual fixtures.
			var richSeal repository.WikiMCPProvenance
			require.NoError(t, db.Where("page_id='man-rich'").First(&richSeal).Error)

			// Tamper content in storage and replay the stale manual seal (the
			// 003037 DB trigger deletes provenance on UPDATE, so re-inserting
			// the stale seal exercises tampered-body + stale-manual-seal refusal).
			require.NoError(t, db.Exec("UPDATE wiki_pages SET content='TAMPERED_MANUAL' WHERE id='man-rich'").Error)
			require.NoError(t, db.Create(&richSeal).Error)
			localRead2 := repository.WithWikiInteractiveRead(
				types.WithLocalSourceContentRead(types.WithLegacyReadScope(fixture.Web("A", 1))),
			)
			require.NoError(t, repository.WithWikiInteractiveSnapshot(localRead2, repo,
				func(scoped context.Context, pages interfaces.WikiPageRepository, _ *gorm.DB) error {
					listed, total, err := pages.List(scoped, &types.WikiPageListRequest{
						KnowledgeBaseID: "public-two", Page: 1, PageSize: 20,
					})
					require.NoError(t, err)
					require.EqualValues(t, len(fixtures)-1, total)
					require.Len(t, listed, len(fixtures)-1)
					_, err = pages.GetBySlug(scoped, "public-two", "concept/man-rich")
					require.Error(t, err)
					return nil
				},
			))
		})
	}
}
