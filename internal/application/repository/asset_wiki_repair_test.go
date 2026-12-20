package repository_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/recycle"
	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestAssetWikiTargetedRepair(t *testing.T) {
	for _, failure := range []string{
		"",
		"source_changes",
		"source_revoked",
		"retrash",
		"write_failure",
		"seal_failure",
		"dropped_contributor",
		"external_context",
	} {
		t.Run(failure, func(t *testing.T) {
			f := documentaccess.New(t)
			db, err := types.EnableAssetLifecycleGuards(f.DB)
			require.NoError(t, err)
			ctx := types.WithExecutionTenant(context.Background(), 99)
			require.NoError(t, db.Exec("UPDATE chunks SET content=content || ? WHERE knowledge_id=?",
				" held", "denied-doc").Error)
			repo := repository.NewWikiPageRepository(db)
			generation, err := repository.BeginWikiPublishedSourceRefresh(
				ctx,
				repo,
				"public-kb",
				"public-doc",
				"denied-doc",
			)
			require.NoError(t, err)
			page := &types.WikiPage{
				ID:              "held",
				TenantID:        99,
				KnowledgeBaseID: "public-kb",
				Slug:            "concept/held",
				Title:           "Held",
				PageType:        "concept",
				Status:          "published",
				Version:         1,
				Content:         "OLD_BODY_MUST_STAY_HIDDEN",
				SourceRefs:      types.StringArray{"public-doc", "denied-doc"},
			}
			require.NoError(t, repo.Create(generation, page))
			sibling := &types.WikiPage{
				ID:              "sibling",
				TenantID:        99,
				KnowledgeBaseID: "public-kb",
				Slug:            "concept/sibling",
				Title:           "Sibling",
				PageType:        "concept",
				Status:          "published",
				Version:         1,
				Content:         "Healthy sibling",
				SourceRefs:      types.StringArray{"denied-doc"},
			}
			traced, _ := repository.StartWikiInputTrace(generation, "denied-doc")
			require.NoError(t, repo.Create(traced, sibling))
			var source types.Knowledge
			require.NoError(t, db.First(&source, "id=?", "public-doc").Error)
			trash := func(operation string) []recycle.TrashRecord {
				t.Helper()
				var current types.Knowledge
				require.NoError(t, db.First(&current, "id=?", source.ID).Error)
				var version int64
				require.NoError(t, db.Raw("SELECT COALESCE((SELECT version FROM "+
					"knowledge_asset_lifecycles WHERE tenant_id=? AND "+
					"knowledge_id=?),0)", 99, source.ID).Scan(&version).Error)
				rows, err := recycle.New(db).Trash(
					ctx,
					recycle.TrashCommand{
						TenantID:    99,
						KBID:        "public-kb",
						ActorID:     "C",
						OperationID: operation,
						Items: []recycle.Selection{{
							ID:        source.ID,
							Version:   version,
							UpdatedAt: current.UpdatedAt,
						}},
					},
				)
				require.NoError(t, err)
				return rows
			}
			records := trash("repair-trash")
			var visible types.WikiPage
			require.ErrorIs(t, db.First(&visible, "id=?", page.ID).Error, gorm.ErrRecordNotFound)
			var readableSibling types.WikiPage
			require.NoError(t, db.First(&readableSibling, "id=?", sibling.ID).Error)
			require.Equal(t, sibling.Content, readableSibling.Content)
			// Normal sources still obtain a guarded generation while A is absent.
			duringTrash, err := repository.BeginWikiPublishedSourceRefresh(ctx, repo, "public-kb", "denied-doc")
			require.NoError(t, err)
			require.Len(
				t,
				repository.WikiDerivedRefreshTargets(
					duringTrash,
					"denied-doc",
				),
				1,
				"a surviving contributor now has a fresh reduced-source repair route",
			)
			require.NoError(
				t,
				db.Exec(
					"UPDATE chunks SET content=? WHERE knowledge_id=?",
					"CURRENT_B held",
					"denied-doc",
				).Error,
			)
			// B's own normal publication completes while A remains trashed. Its
			// healthy sibling is refreshed without reading the held shared page.
			currentB, err := repository.BeginWikiPublishedSourceRefresh(ctx, repo, "public-kb", "denied-doc")
			require.NoError(t, err)
			nextSibling := *sibling
			nextSibling.Content = "Healthy current B"
			require.NoError(t, repo.Create(currentB, &nextSibling))
			digest := sha256.Sum256([]byte(records[0].Manifest))
			restore := recycle.RestoreCommand{
				TenantID:        99,
				KBID:            "public-kb",
				ActorID:         "C",
				RecordID:        records[0].ID,
				OperationID:     "repair-restore",
				ExpectedVersion: 1,
				ManifestDigest:  hex.EncodeToString(digest[:]),
				IndexesVerified: true,
			}
			_, err = recycle.New(db).BeginRestore(ctx, restore)
			require.NoError(t, err)
			restore.ExpectedVersion++
			_, err = recycle.New(db).FinishRestore(ctx, restore)
			require.NoError(t, err)
			require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
				return repository.ReconcileRestoredAssetWiki(ctx, tx, 99, "public-kb", source.ID)
			}))
			require.ErrorIs(t, db.First(&visible, "id=?", page.ID).Error, gorm.ErrRecordNotFound)
			var queued int64
			require.NoError(
				t,
				db.Table("task_pending_ops").Where(
					"scope='wiki_asset_repair' AND op='repair'",
				).Count(&queued).Error,
			)
			require.EqualValues(t, 1, queued)
			work, err := repository.BeginWikiPublishedSourceRefresh(ctx, repo, "public-kb", source.ID)
			require.NoError(t, err)
			targets := repository.WikiDerivedRefreshTargets(work, source.ID)
			require.Len(t, targets, 1)
			require.Equal(t, page.ID, targets[0].PageID)
			require.ElementsMatch(t, []string{"public-doc", "denied-doc"}, targets[0].Sources)
			_, err = repo.GetBySlug(work, "public-kb", page.Slug)
			require.Error(t, err, "old body must never become generation input")
			next := *page
			next.Content, next.Summary = "NEW_CURRENT_BODY", "Current source summary"
			switch failure {
			case "source_changes":
				require.NoError(
					t,
					db.Exec(
						"UPDATE chunks SET content=? WHERE knowledge_id=?",
						"NEWER_B",
						"denied-doc",
					).Error,
				)
			case "source_revoked":
				require.NoError(
					t,
					db.Exec(
						"UPDATE knowledges SET enable_status='disabled' WHERE id=?",
						"denied-doc",
					).Error,
				)
			case "retrash":
				trash("repair-second-trash")
			case "write_failure":
				require.NoError(t, db.Exec("CREATE TRIGGER fail_asset_repair BEFORE UPDATE ON wiki_pages "+
					"WHEN NEW.id='held' BEGIN SELECT RAISE(ABORT,'injected page "+
					"write failure'); END").Error)
			case "seal_failure":
				require.NoError(t, db.Exec("CREATE TRIGGER fail_asset_seal BEFORE INSERT ON "+
					"wiki_mcp_provenance WHEN NEW.page_id='held' BEGIN SELECT "+
					"RAISE(ABORT,'injected seal failure'); END").Error)
			case "dropped_contributor":
				next.SourceRefs = types.StringArray{"public-doc"}
			case "external_context":
				work = ctx // matching page IDs and payload metadata confer no repair authority
			}
			err = repo.Create(work, &next)
			if failure != "" {
				require.Error(t, err)
				require.ErrorIs(t, db.First(&visible, "id=?", page.ID).Error, gorm.ErrRecordNotFound)
				var unresolved int64
				require.NoError(
					t,
					db.Table("knowledge_asset_wiki_holds").Where(
						"page_id=? AND resolved_at IS NULL",
						page.ID,
					).Count(&unresolved).Error,
				)
				require.Greater(t, unresolved, int64(0))
				var retained types.WikiPage
				require.NoError(t, db.Raw("SELECT * FROM wiki_pages WHERE id=?", page.ID).Scan(&retained).Error)
				require.Equal(t, "OLD_BODY_MUST_STAY_HIDDEN", retained.Content)
				require.NoError(
					t,
					db.Table("task_pending_ops").Where(
						"scope='wiki_asset_repair' AND op='repair'",
					).Count(&queued).Error,
				)
				require.EqualValues(t, 1, queued, "failed repair must retain its durable exact-page work")
				if failure == "write_failure" || failure == "seal_failure" {
					trigger := "fail_asset_repair"
					if failure == "seal_failure" {
						trigger = "fail_asset_seal"
					}
					require.NoError(t, db.Exec("DROP TRIGGER "+trigger).Error)
					retry, err := repository.BeginWikiPublishedSourceRefresh(ctx, repo, "public-kb", source.ID)
					require.NoError(t, err)
					require.NoError(t, repo.Create(retry, &next))
					require.NoError(t, db.First(&visible, "id=?", page.ID).Error)
					require.Equal(t, "NEW_CURRENT_BODY", visible.Content)
				}
				return
			}
			require.NoError(t, err)
			require.NoError(t, db.First(&visible, "id=?", page.ID).Error)
			require.Equal(t, "NEW_CURRENT_BODY", visible.Content)
			require.Equal(t, 2, visible.Version)
			fresh, err := repository.BeginWikiPublishedSourceRefresh(ctx, repo, "public-kb", source.ID)
			require.NoError(t, err)
			require.Empty(
				t,
				repository.WikiDerivedRefreshTargets(
					fresh,
					source.ID,
				),
				"a restart must not regenerate a settled page",
			)
		})
	}
}

func TestAssetWikiTrashAdmissionIgnoresUnrelatedLargeInventory(t *testing.T) {
	for _, affected := range []bool{false, true} {
		t.Run(fmt.Sprint(affected), func(t *testing.T) {
			fixture := documentaccess.New(t)
			db, err := types.EnableAssetLifecycleGuards(fixture.DB)
			require.NoError(t, err)
			ctx := types.WithExecutionTenant(context.Background(), 99)
			if affected {
				// Independently support this fixture's retained routing label in
				// the surviving source before sealing the initial composite.
				// The bounded inventory assertion must not rely on an unproved
				// route being admitted by metadata reconstruction.
				require.NoError(t, db.Exec("UPDATE chunks SET content=content || ? WHERE knowledge_id=?",
					" bounded", "denied-doc").Error)
				repo := repository.NewWikiPageRepository(db)
				proof, err := repository.BeginWikiPublishedSourceRefresh(ctx, repo, "public-kb", "public-doc")
				require.NoError(t, err)
				require.NoError(t, repo.Create(proof, &types.WikiPage{
					ID: "bounded-page", TenantID: 99, KnowledgeBaseID: "public-kb", Slug: "concept/bounded",
					Title: "Bounded", Content: "Original combined body", PageType: "concept", Status: "published",
					Version: 1, SourceRefs: types.StringArray{"public-doc", "denied-doc"},
				}))
			}
			var unrelated []types.Knowledge
			for i := 0; i < 2050; i++ {
				unrelated = append(unrelated, types.Knowledge{
					ID: fmt.Sprintf("unrelated-%04d", i), TenantID: 99, KnowledgeBaseID: "public-kb",
					Type: "file", Title: "Unrelated", ParseStatus: "pending", EnableStatus: "enabled", Channel: "web",
				})
			}
			require.NoError(t, db.CreateInBatches(unrelated, 100).Error)
			var source types.Knowledge
			require.NoError(t, db.First(&source, "id='public-doc'").Error)
			require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
				_, err := recycle.New(tx).Trash(ctx, recycle.TrashCommand{
					TenantID: 99, KBID: "public-kb", ActorID: "C", OperationID: "large-inventory-trash",
					Items: []recycle.Selection{{ID: source.ID, UpdatedAt: source.UpdatedAt}},
				})
				if err != nil {
					return err
				}
				return repository.QueueAssetWikiRepairs(ctx, tx, 99, "public-kb", source.ID)
			}))
			var receipts int64
			require.NoError(t, db.Table("task_pending_ops").Where("scope='wiki_asset_repair'").Count(&receipts).Error)
			if affected {
				require.EqualValues(t, 1, receipts, "prove only affected contributors, not 2050 unrelated documents")
			} else {
				require.Zero(t, receipts, "ordinary no-hold trash must not enter Wiki admission")
			}
			canceled, cancel := context.WithCancel(ctx)
			cancel()
			require.ErrorIs(t, repository.QueueAssetWikiRepairs(canceled, db, 99, "public-kb", source.ID),
				context.Canceled)
		})
	}
}

func TestAssetWikiReducedContributorsAndRestoredSource(t *testing.T) {
	f := documentaccess.New(t)
	db, err := types.EnableAssetLifecycleGuards(f.DB)
	require.NoError(t, err)
	ctx := types.WithExecutionTenant(context.Background(), 99)
	repo := repository.NewWikiPageRepository(db)
	require.NoError(t, db.Exec("UPDATE chunks SET content=content || ? WHERE knowledge_id=?",
		" reduced", "denied-doc").Error)
	initial, err := repository.BeginWikiPublishedSourceRefresh(ctx, repo, "public-kb", "public-doc", "denied-doc")
	require.NoError(t, err)
	shared := &types.WikiPage{
		ID:              "reduced-shared",
		TenantID:        99,
		KnowledgeBaseID: "public-kb",
		Slug:            "concept/reduced",
		Title:           "Subject",
		PageType:        "concept",
		Status:          "published",
		Version:         1,
		Content:         "OLD_COMBINED_A_PRIVATE_TEXT",
		SourceRefs:      types.StringArray{"public-doc", "denied-doc"},
	}
	require.NoError(t, repo.Create(initial, shared))
	onlyA := &types.WikiPage{
		ID:              "a-only",
		TenantID:        99,
		KnowledgeBaseID: "public-kb",
		Slug:            "summary/a-only",
		Title:           "A",
		PageType:        "summary",
		Status:          "published",
		Version:         1,
		Content:         "A_ONLY_PRIVATE_BODY",
		SourceRefs:      types.StringArray{"public-doc"},
	}
	traceA, _ := repository.StartWikiInputTrace(initial, "public-doc")
	require.NoError(t, repo.Create(traceA, onlyA))
	var source types.Knowledge
	require.NoError(t, db.First(&source, "id=?", "public-doc").Error)
	records, err := recycle.New(db).Trash(
		ctx,
		recycle.TrashCommand{
			TenantID:    99,
			KBID:        "public-kb",
			ActorID:     "C",
			OperationID: "reduced-trash",
			Items: []recycle.Selection{{
				ID:        source.ID,
				UpdatedAt: source.UpdatedAt,
			}},
		},
	)
	require.NoError(t, err)
	require.NoError(
		t,
		db.Transaction(
			func(tx *gorm.DB) error {
				return repository.QueueAssetWikiRepairs(
					ctx,
					tx,
					99,
					"public-kb",
					source.ID,
				)
			},
		),
	)
	work, _, err := repository.BeginWikiDocumentRefreshGeneration(ctx, repo, "public-kb", "denied-doc")
	require.NoError(t, err)
	targets := repository.WikiDerivedRefreshTargets(work, "denied-doc")
	require.Len(t, targets, 1)
	require.Equal(t, []string{"denied-doc"}, targets[0].Sources)
	var hidden types.WikiPage
	require.ErrorIs(t, db.First(&hidden, "id=?", onlyA.ID).Error, gorm.ErrRecordNotFound)
	next := *shared
	next.SourceRefs = targets[0].SourceRefs
	next.Content = "FRESH_B_ONLY_BODY"
	traceB, _ := repository.StartWikiInputTrace(work, "denied-doc")
	traceB = parsedAssetRepairFixture(t, traceB, &next,
		`{"supported":true,"title":"Reduced","aliases":[],"summary":"Current reduced source","markdown":"FRESH_B_ONLY_BODY"}`)
	require.NoError(t, repo.Create(traceB, &next))
	var page types.WikiPage
	require.ErrorIs(t, db.First(&page, "id=?", shared.ID).Error, gorm.ErrRecordNotFound,
		"unowned ORM must still refuse affected current metadata")
	observed, err := repo.GetBySlug(types.WithLocalSourceContentRead(types.WithLegacyReadScope(documentaccess.Web("C", 99))), "public-kb", shared.Slug)
	require.NoError(t, err)
	require.Equal(t, shared.ID, observed.ID)
	page = *observed
	require.Equal(t, "FRESH_B_ONLY_BODY", page.Content)
	var seal repository.WikiMCPProvenance
	require.NoError(t, db.First(&seal, "page_id=?", shared.ID).Error)
	var versions map[string]string
	require.NoError(t, json.Unmarshal([]byte(seal.SourceVersions), &versions))
	require.Len(t, versions, 1)
	require.Contains(t, versions, "denied-doc")
	var audit struct {
		PageVersion int
		KnowledgeID string
	}
	require.NoError(t, db.Raw("SELECT page_version,knowledge_id FROM "+
		"knowledge_asset_wiki_holds WHERE page_id=?", shared.ID).Scan(&audit).Error)
	require.Equal(t, 1, audit.PageVersion)
	require.Equal(t, "public-doc", audit.KnowledgeID)
	var revision types.WikiPageRevision
	require.NoError(
		t,
		db.Raw(
			"SELECT * FROM wiki_page_revisions WHERE page_id=? AND version=1",
			shared.ID,
		).Scan(&revision).Error,
	)
	require.Equal(t, "OLD_COMBINED_A_PRIVATE_TEXT", revision.Content)
	digest := sha256.Sum256([]byte(records[0].Manifest))
	restore := recycle.RestoreCommand{
		TenantID:        99,
		KBID:            "public-kb",
		ActorID:         "C",
		RecordID:        records[0].ID,
		OperationID:     "reduced-restore",
		ExpectedVersion: 1,
		ManifestDigest:  hex.EncodeToString(digest[:]),
		IndexesVerified: true,
	}
	_, err = recycle.New(db).BeginRestore(ctx, restore)
	require.NoError(t, err)
	restore.ExpectedVersion++
	_, err = recycle.New(db).FinishRestore(ctx, restore)
	require.NoError(t, err)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		return repository.ReconcileRestoredAssetWiki(ctx, tx, 99, "public-kb", source.ID)
	}))
	var bareAfterRestore types.WikiPage
	require.ErrorIs(t, db.First(&bareAfterRestore, "id=?", shared.ID).Error, gorm.ErrRecordNotFound,
		"restore alone must not grant unowned affected-row inspection")
	observed, err = repo.GetBySlug(types.WithLocalSourceContentRead(types.WithLegacyReadScope(documentaccess.Web("C", 99))), "public-kb", shared.Slug)
	require.NoError(t, err)
	require.Equal(t, shared.ID, observed.ID)
	page = *observed
	require.Equal(t, "FRESH_B_ONLY_BODY", page.Content, "the current B-only page stays readable until fresh A+B "+
		"reconstruction commits")
	fresh, _, err := repository.BeginWikiDocumentRefreshGeneration(ctx, repo, "public-kb", source.ID)
	require.NoError(t, err)
	restored := repository.WikiDerivedRefreshTargets(fresh, source.ID)
	require.Len(t, restored, 1)
	require.ElementsMatch(t, []string{"public-doc", "denied-doc"}, restored[0].Sources)
	final := next
	final.SourceRefs = restored[0].SourceRefs
	final.Content = "FRESH_RECONSTRUCTED_A_AND_B"
	traceBoth, _ := repository.StartWikiInputTrace(fresh, restored[0].Sources...)
	require.NoError(t, repo.Create(traceBoth, &final))
	affected, err := types.WikiAssetMetadataAffected(db, &final)
	require.NoError(t, err)
	if affected {
		var bareAfterRejoin types.WikiPage
		require.ErrorIs(t, db.First(&bareAfterRejoin, "id=?", shared.ID).Error, gorm.ErrRecordNotFound)
	}
	observed, err = repo.GetBySlug(types.WithLocalSourceContentRead(types.WithLegacyReadScope(documentaccess.Web("C", 99))), "public-kb", shared.Slug)
	require.NoError(t, err)
	require.Equal(t, shared.ID, observed.ID)
	page = *observed
	require.Equal(t, 3, page.Version)
	require.Equal(t, "FRESH_RECONSTRUCTED_A_AND_B", page.Content)
}

func TestAssetWikiUnchangedReleaseRetiresRepairReceipt(t *testing.T) {
	f := documentaccess.New(t)
	db, err := types.EnableAssetLifecycleGuards(f.DB)
	require.NoError(t, err)
	ctx := types.WithExecutionTenant(context.Background(), 99)
	repo := repository.NewWikiPageRepository(db)
	require.NoError(t, db.Exec("UPDATE chunks SET content=content || ? WHERE knowledge_id=?",
		" receipt", "denied-doc").Error)
	generation, err := repository.BeginWikiPublishedSourceRefresh(ctx, repo, "public-kb", "public-doc", "denied-doc")
	require.NoError(t, err)
	page := &types.WikiPage{
		ID:              "receipt-page",
		TenantID:        99,
		KnowledgeBaseID: "public-kb",
		Slug:            "concept/receipt",
		Title:           "Subject",
		PageType:        "concept",
		Status:          "published",
		Version:         1,
		Content:         "UNCHANGED_VERIFIED_BODY",
		SourceRefs:      types.StringArray{"public-doc", "denied-doc"},
	}
	require.NoError(t, repo.Create(generation, page))
	var source types.Knowledge
	require.NoError(t, db.First(&source, "id=?", "public-doc").Error)
	records, err := recycle.New(db).Trash(
		ctx,
		recycle.TrashCommand{
			TenantID:    99,
			KBID:        "public-kb",
			ActorID:     "C",
			OperationID: "receipt-trash",
			Items: []recycle.Selection{{
				ID:        source.ID,
				UpdatedAt: source.UpdatedAt,
			}},
		},
	)
	require.NoError(t, err)
	require.NoError(
		t,
		db.Transaction(
			func(tx *gorm.DB) error {
				return repository.QueueAssetWikiRepairs(
					ctx,
					tx,
					99,
					"public-kb",
					source.ID,
				)
			},
		),
	)
	var n int64
	require.NoError(t, db.Table("task_pending_ops").Where("scope='wiki_asset_repair' AND op='repair'").Count(&n).Error)
	require.EqualValues(t, 1, n)
	digest := sha256.Sum256([]byte(records[0].Manifest))
	restore := recycle.RestoreCommand{
		TenantID:        99,
		KBID:            "public-kb",
		ActorID:         "C",
		RecordID:        records[0].ID,
		OperationID:     "receipt-restore",
		ExpectedVersion: 1,
		ManifestDigest:  hex.EncodeToString(digest[:]),
		IndexesVerified: true,
	}
	_, err = recycle.New(db).BeginRestore(ctx, restore)
	require.NoError(t, err)
	restore.ExpectedVersion++
	_, err = recycle.New(db).FinishRestore(ctx, restore)
	require.NoError(t, err)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		return repository.ReconcileRestoredAssetWiki(ctx, tx, 99, "public-kb", source.ID)
	}))
	require.NoError(t, db.Table("task_pending_ops").Where("scope='wiki_asset_repair' AND op='repair'").Count(&n).Error)
	require.Zero(t, n)
	var visible types.WikiPage
	require.NoError(t, db.First(&visible, "id=?", page.ID).Error)
	require.Equal(t, page.Content, visible.Content)
}
