package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/recycle"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Uses the existing real-migration Wiki fixture. WIKI_SELECTION_NATIVE_TEST
// selects its isolated PostgreSQL variant; no production connection is used.
func TestWikiAssetRepairUsesCurrentSourcesAndAtomicPublication(t *testing.T) {
	for _, mode := range []string{"success", "provider_failure", "source_revocation"} {
		t.Run(mode, func(t *testing.T) {
			db, svc, old := wikiPublishedSourceRefreshFixture(t, true)
			db, err := types.EnableAssetLifecycleGuards(db)
			require.NoError(t, err)
			svc.wikiService.(*wikiPageService).repo = repository.NewWikiPageRepository(db)
			svc.knowledgeSvc.(*knowledgeService).repo = repository.NewKnowledgeRepository(db)
			svc.chunkRepo = repository.NewChunkRepository(db)
			ctx := types.WithExecutionTenant(context.Background(), 1)
			var source types.Knowledge
			require.NoError(t, db.First(&source, "id=?", "public-two-doc").Error)
			records, err := recycle.New(db).Trash(
				ctx,
				recycle.TrashCommand{
					TenantID:    1,
					KBID:        "public-two",
					ActorID:     "A",
					OperationID: "model-repair-trash",
					Items: []recycle.Selection{{
						ID:        source.ID,
						UpdatedAt: source.UpdatedAt,
					}},
				},
			)
			require.NoError(t, err)
			require.NoError(
				t,
				db.Exec(
					"UPDATE chunks SET content=? WHERE knowledge_id=?",
					"CURRENT_VERIFIED_B_CONTRIBUTION",
					"other-current",
				).Error,
			)
			digest := sha256.Sum256([]byte(records[0].Manifest))
			restore := recycle.RestoreCommand{
				TenantID:        1,
				KBID:            "public-two",
				ActorID:         "A",
				RecordID:        records[0].ID,
				OperationID:     "model-repair-restore",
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
				return repository.ReconcileRestoredAssetWiki(ctx, tx, 1, "public-two", source.ID)
			}))
			work, err := svc.personalWikiProofContext(ctx, "public-two", source.ID)
			require.NoError(t, err)
			updates := reconcileWikiDerivedRefresh(
				work,
				WikiPendingOp{
					KnowledgeID:        source.ID,
					Op:                 WikiOpIngest,
					DerivedRefreshOnly: true,
				},
				nil,
			)
			require.Len(t, updates, 1)
			model := &derivedRefreshModel{answer: "{\"supported\":true,\"title\":\"Current B\",\"aliases\":[]," +
				"\"summary\":\"Verified current " +
				"facts\",\"markdown\":\"# Before\\n\\nNEW_VERIFIED_BODY\"}"}
			model.fail = mode == "provider_failure"
			if mode == "source_revocation" {
				model.hook = func() {
					require.NoError(
						t,
						db.Exec(
							"UPDATE knowledges SET enable_status='disabled' WHERE id=?",
							"other-current",
						).Error,
					)
				}
			}
			var result *types.WikiPage
			changed, _, _, err := svc.refreshDerivedWikiPage(
				work,
				model,
				"public-two",
				old.Slug,
				updates,
				1,
				nil,
				&result,
			)
			require.Equal(t, 1, model.calls)
			require.NotEmpty(t, model.messages)
			for _, message := range model.messages {
				require.NotContains(t, message.Content, old.Content)
			}
			require.Contains(t, model.messages[0].Content, "CURRENT_VERIFIED_B_CONTRIBUTION")
			var visible types.WikiPage
			if mode != "success" {
				require.Error(t, err)
				require.False(t, changed)
				require.ErrorIs(t, db.First(&visible, "id=?", old.ID).Error, gorm.ErrRecordNotFound)
				return
			}
			require.NoError(t, err)
			require.True(t, changed)
			require.NoError(t, db.First(&visible, "id=?", old.ID).Error)
			require.Equal(t, types.WikiPageStatusPublished, visible.Status)
			require.Contains(t, visible.Content, "NEW_VERIFIED_BODY")
			var remaining int64
			require.NoError(
				t,
				db.Table("knowledge_asset_wiki_holds").Where(
					"page_id=? AND resolved_at IS NULL",
					old.ID,
				).Count(&remaining).Error,
			)
			require.Zero(t, remaining)
			require.NoError(
				t,
				db.Table("task_pending_ops").Where(
					"scope='wiki_asset_repair' AND op='repair'",
				).Count(&remaining).Error,
			)
			require.Zero(t, remaining)
			require.NoError(t, svc.publishDraftPages(work, "public-two", []string{old.Slug}))
		})
	}
}

func TestWikiAssetRepairReducedSourceModelInputs(t *testing.T) {
	for _, mode := range []string{
		"trashed", "trash_rejoin", "revoked", "revocation_restored", "revocation_rejoin",
		"provider_retry", "missing_seal",
		"unsafe_route", "unsafe_category", "unsafe_parent",
		"safe_category",
		"unsupported",
	} {
		t.Run(mode, func(t *testing.T) {
			db, svc, old := wikiPublishedSourceFixtureInputs(t, true, func(db *gorm.DB) {
				if mode == "revoked" || mode == "revocation_restored" || mode == "revocation_rejoin" {
					require.NoError(t, db.Exec("INSERT INTO data_sources(id,tenant_id,knowledge_base_id,name,ty"+
						"pe,config,status,legacy_access_state) "+
						"VALUES('asset-revoked-source',1,'public-two','Synthetic "+
						"source','feishu_drive','{}','active','unmanaged')").Error)
					var source types.Knowledge
					require.NoError(t, db.First(&source, "id=?", "public-two-doc").Error)
					metadata := map[string]any{}
					if len(source.Metadata) > 0 {
						require.NoError(t, json.Unmarshal(source.Metadata, &metadata))
					}
					metadata["datasource_id"] = "asset-revoked-source"
					metadata["external_id"] = "asset-revoked-resource"
					raw, err := json.Marshal(metadata)
					require.NoError(t, err)
					require.NoError(
						t,
						db.Model(&types.Knowledge{}).Where(
							"id=?",
							source.ID,
						).Update(
							"metadata",
							types.JSON(raw),
						).Error,
					)
				}
				require.NoError(
					t,
					db.Exec(
						"UPDATE chunks SET content=? WHERE knowledge_id=?",
						"PRIVATE_INVALID_SOURCE_A_MARKER",
						"public-two-doc",
					).Error,
				)
				if mode == "unsafe_route" {
					require.NoError(t, db.Exec("UPDATE chunks SET content=content || ? WHERE knowledge_id=?",
						" private invalid source a route", "public-two-doc").Error)
				}
			}, false, func(page *types.WikiPage) {
				page.Title = "PRIVATE_INVALID_SOURCE_A_TITLE"
				page.Aliases = types.StringArray{"PRIVATE_INVALID_SOURCE_A_ALIAS"}
				page.PageMetadata = types.JSON(`{"legacy_note":"PRIVATE_INVALID_SOURCE_A_METADATA"}`)
				switch mode {
				case "unsafe_route":
					page.Slug = "concept/private-invalid-source-a-route"
				case "unsafe_category":
					page.CategoryPath = types.StringArray{"PRIVATE_INVALID_SOURCE_A_CATEGORY"}
				case "safe_category":
					page.CategoryPath = types.StringArray{"Current"}
				case "unsafe_parent":
					page.ParentSlug = "concept/private-invalid-source-a-parent"
				}
			})
			db, err := types.EnableAssetLifecycleGuards(db)
			require.NoError(t, err)
			svc.wikiService.(*wikiPageService).repo = repository.NewWikiPageRepository(db)
			svc.knowledgeSvc.(*knowledgeService).repo = repository.NewKnowledgeRepository(db)
			svc.chunkRepo = repository.NewChunkRepository(db)
			ctx := types.WithExecutionTenant(context.Background(), 1)

			var source types.Knowledge
			require.NoError(t, db.First(&source, "id=?", "public-two-doc").Error)
			healthyWork, err := svc.personalWikiProofContext(ctx, "public-two", "other-current")
			require.NoError(t, err)
			healthyTrace, _ := repository.StartWikiInputTrace(healthyWork, "other-current")
			healthy := &types.WikiPage{
				ID: "healthy-b-only", TenantID: 1, KnowledgeBaseID: "public-two", Slug: "concept/healthy-b",
				Title: "Healthy B", Content: "HEALTHY_B_ONLY", PageType: "concept", Status: "published",
				Version: 1, SourceRefs: types.StringArray{"other-current"},
			}
			require.NoError(t, svc.wikiService.(*wikiPageService).repo.Create(healthyTrace, healthy))
			records, err := recycle.New(db).Trash(
				ctx,
				recycle.TrashCommand{
					TenantID:    1,
					KBID:        "public-two",
					ActorID:     "A",
					OperationID: "reduced-model-trash",
					Items: []recycle.Selection{{
						ID:        source.ID,
						UpdatedAt: source.UpdatedAt,
					}},
				},
			)
			require.NoError(t, err)
			if mode == "revoked" || mode == "revocation_restored" || mode == "revocation_rejoin" {
				require.NoError(t, db.Exec("UPDATE data_sources SET legacy_access_state='revoked' WHERE "+
					"id='asset-revoked-source'").Error)
				digest := sha256.Sum256([]byte(records[0].Manifest))
				restore := recycle.RestoreCommand{
					TenantID:        1,
					KBID:            "public-two",
					ActorID:         "A",
					RecordID:        records[0].ID,
					OperationID:     "revoked-model-restore",
					ExpectedVersion: 1,
					ManifestDigest:  hex.EncodeToString(digest[:]),
					IndexesVerified: true,
				}
				_, err = recycle.New(db).BeginRestore(ctx, restore)
				require.NoError(t, err)
				restore.ExpectedVersion++
				_, err = recycle.New(db).FinishRestore(ctx, restore)
				require.NoError(t, err)
			}
			require.NoError(
				t,
				db.Transaction(
					func(tx *gorm.DB) error {
						return repository.QueueAssetWikiRepairs(
							ctx,
							tx,
							1,
							"public-two",
							source.ID,
						)
					},
				),
			)
			if mode == "missing_seal" {
				require.NoError(t, db.Exec("DELETE FROM wiki_mcp_provenance WHERE page_id=?", old.ID).Error)
			}
			work, err := svc.personalWikiProofContext(ctx, "public-two", "other-current")
			require.NoError(t, err)
			targets := repository.WikiDerivedRefreshTargets(work, "other-current")
			if mode == "missing_seal" || mode == "unsafe_route" ||
				mode == "unsafe_category" || mode == "unsafe_parent" {
				require.Empty(t, targets, "unsigned non-index history cannot acquire repair authority")
				var hidden types.WikiPage
				require.ErrorIs(t, db.First(&hidden, "id=?", old.ID).Error, gorm.ErrRecordNotFound)
				var sibling types.WikiPage
				require.NoError(t, db.First(&sibling, "id=?", healthy.ID).Error)
				// Unrelated C obtains a normal current proof and can publish while
				// this page's routing remains unsupported; it is never used as B.
				addWikiSelectionDocumentFrom(t, db, "other-current", "healthy-c", "web", "completed", "enabled")
				c, err := svc.personalWikiProofContext(ctx, "public-two", "healthy-c")
				require.NoError(t, err)
				trace, _ := repository.StartWikiInputTrace(c, "healthy-c")
				cPage := &types.WikiPage{
					ID: "healthy-c-page", TenantID: 1, KnowledgeBaseID: "public-two", Slug: "concept/healthy-c",
					Title: "Healthy C", Content: "C_ONLY_CURRENT", PageType: "concept", Status: "published",
					Version: 1, SourceRefs: types.StringArray{"healthy-c"},
				}
				require.NoError(t, svc.wikiService.(*wikiPageService).repo.Create(trace, cPage))
				if mode == "unsafe_route" {
					digest := sha256.Sum256([]byte(records[0].Manifest))
					restore := recycle.RestoreCommand{
						TenantID: 1, KBID: "public-two", ActorID: "A", RecordID: records[0].ID,
						OperationID: "unsafe-route-rejoin", ExpectedVersion: 1,
						ManifestDigest: hex.EncodeToString(digest[:]), IndexesVerified: true,
					}
					_, err = recycle.New(db).BeginRestore(ctx, restore)
					require.NoError(t, err)
					restore.ExpectedVersion++
					_, err = recycle.New(db).FinishRestore(ctx, restore)
					require.NoError(t, err)
					rejoin, err := svc.personalWikiProofContext(ctx, "public-two", source.ID)
					require.NoError(t, err)
					require.Len(t, repository.WikiDerivedRefreshTargets(rejoin, source.ID), 1,
						"restored current A text independently supports the unchanged retained route")
				}
				return
			}
			require.Len(t, targets, 1)
			require.True(t, targets[0].FreshFromVerifiedSource)
			updates := reconcileWikiDerivedRefresh(
				work,
				WikiPendingOp{
					KnowledgeID:        "other-current",
					Op:                 WikiOpIngest,
					DerivedRefreshOnly: true,
				},
				nil,
			)
			require.Len(t, updates, 1)
			model := &derivedRefreshModel{answer: "{\"supported\":true,\"title\":\"Current B\"," +
				"\"aliases\":[\"B_CURRENT_ALIAS\"],\"summary\":\"B only\",\"markdown\":\"# " +
				"Subject\\nCURRENT_B_ONLY_BODY\"}", fail: mode == "provider_retry"}
			if mode == "unsupported" {
				model.answer = `{"supported":false,"title":"","aliases":[],"summary":"","markdown":""}`
			}
			if mode == "revocation_restored" {
				model.hook = func() {
					require.NoError(t, db.Exec("UPDATE data_sources SET legacy_access_state='unmanaged' WHERE "+
						"id='asset-revoked-source'").Error)
				}
			}
			var result *types.WikiPage
			changed, _, _, err := svc.refreshDerivedWikiPage(
				work,
				model,
				"public-two",
				old.Slug,
				updates,
				1,
				nil,
				&result,
			)
			if mode == "unsupported" {
				require.NoError(t, err)
				require.False(t, changed)
				require.Nil(t, result)
				parked, err := svc.personalWikiProofContext(ctx, "public-two", "other-current")
				require.NoError(t, err)
				require.Empty(t, repository.WikiDerivedRefreshTargets(parked, "other-current"))
				require.Equal(t, 1, model.calls)
				var pending int64
				require.NoError(t, db.Table("knowledge_asset_wiki_holds").Where(
					"page_id=? AND resolved_at IS NULL", old.ID).Count(&pending).Error)
				require.Positive(t, pending)
				require.NoError(t, db.Exec("UPDATE chunks SET content=? WHERE knowledge_id=?",
					"Subject current revised B facts B_CURRENT_ALIAS", "other-current").Error)
				work, err = svc.personalWikiProofContext(ctx, "public-two", "other-current")
				require.NoError(t, err)
				updates = reconcileWikiDerivedRefresh(work, WikiPendingOp{
					KnowledgeID: "other-current", Op: WikiOpIngest, DerivedRefreshOnly: true,
				}, nil)
				require.Len(t, updates, 1)
				model.answer = `{"supported":true,"title":"Current B","aliases":["B_CURRENT_ALIAS"],` +
					`"summary":"B only","markdown":"# Subject\nCURRENT_B_ONLY_BODY"}`
				changed, _, _, err = svc.refreshDerivedWikiPage(
					work, model, "public-two", old.Slug, updates, 1, nil, &result,
				)
			}
			if mode == "revocation_restored" {
				require.Error(t, err)
				require.False(t, changed)
				var hidden types.WikiPage
				require.ErrorIs(t, db.First(&hidden, "id=?", old.ID).Error, gorm.ErrRecordNotFound)
				return
			}
			if mode == "provider_retry" {
				require.Error(t, err)
				var hidden types.WikiPage
				require.ErrorIs(t, db.First(&hidden, "id=?", old.ID).Error, gorm.ErrRecordNotFound)
				work, err = svc.personalWikiProofContext(ctx, "public-two", "other-current")
				require.NoError(t, err)
				updates = reconcileWikiDerivedRefresh(
					work,
					WikiPendingOp{
						KnowledgeID:        "other-current",
						Op:                 WikiOpIngest,
						DerivedRefreshOnly: true,
					},
					nil,
				)
				model.fail = false
				changed, _, _, err = svc.refreshDerivedWikiPage(
					work,
					model,
					"public-two",
					old.Slug,
					updates,
					1,
					nil,
					&result,
				)
			}
			require.NoError(t, err)
			require.True(t, changed)
			for _, message := range model.messages {
				require.NotContains(t, message.Content, old.Content)
				require.NotContains(t, message.Content, "PRIVATE_INVALID_SOURCE_A_MARKER")
				require.NotContains(t, message.Content, "PRIVATE_INVALID_SOURCE_A_ALIAS")
				require.NotContains(t, message.Content, "PRIVATE_INVALID_SOURCE_A_METADATA")
				require.NotContains(t, message.Content, "PRIVATE_INVALID_SOURCE_A_TITLE")
				require.NotContains(t, message.Content, old.Slug)
			}
			if mode == "unsupported" {
				// The unsupported retry deliberately changes B. Renew this independent
				// B-only control through the actual producer path before browser proof;
				// its prior seal must continue to refuse the changed source version.
				healthyWork, proofErr := svc.personalWikiProofContext(ctx, "public-two", "other-current")
				require.NoError(t, proofErr)
				healthyTrace, _ := repository.StartWikiInputTrace(healthyWork, "other-current")
				renewed := *healthy
				current, writeErr := svc.wikiService.CreatePage(healthyTrace, &renewed)
				require.NoError(t, writeErr)
				require.Equal(t, healthy.ID, current.ID)
				require.Equal(t, healthy.Content, current.Content)
				require.Equal(t, healthy.SourceRefs, current.SourceRefs)
			}
			var page types.WikiPage
			if mode == "revoked" || mode == "revocation_rejoin" {
				require.ErrorIs(t, db.First(&page, "id=?", old.ID).Error, gorm.ErrRecordNotFound,
					"an unproved DB read must retain the KB-level legacy source restriction")
				// The browser adapter independently proves current page contributors;
				// generation authority is not an end-user body-read capability.
				t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "true")
				t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", "public-two")
				browser, readErr := svc.wikiService.(*wikiPageService).VerifiedWikiBrowserReadContext(
					types.WithLegacyReadScope(documentaccess.Web("A", 1)), "public-two")
				require.NoError(t, readErr)
				visible, readErr := svc.wikiService.GetPageBySlug(browser, "public-two", old.Slug)
				require.NoError(t, readErr)
				require.Equal(t, old.ID, visible.ID)
				page = *visible
				var invalidSource types.Knowledge
				require.Error(t, db.WithContext(browser).First(&invalidSource, "id=?", source.ID).Error,
					"verified Wiki page scope cannot return the revoked source body")
				require.NoError(t, types.CheckLegacyReadScope(db.WithContext(browser)))
			} else {
				bareErr := db.First(&page, "id=?", old.ID).Error
				if db.Name() == "sqlite" {
					require.ErrorIs(t, bareErr, gorm.ErrRecordNotFound,
						"bare ORM cannot enroll affected current metadata")
				} else {
					require.Equal(t, "postgres", db.Name())
					require.NoError(t, bareErr)
				}
				visible, readErr := svc.wikiService.GetPageBySlug(
					types.WithLocalSourceContentRead(types.WithLegacyReadScope(documentaccess.Web("A", 1))),
					"public-two", old.Slug)
				require.NoError(t, readErr)
				require.Equal(t, old.ID, visible.ID)
				page = *visible
			}
			require.Equal(t, types.StringArray{"other-current"}, page.SourceRefs)
			require.Contains(t, page.Content, "CURRENT_B_ONLY_BODY")
			require.Equal(t, "Current B", page.Title)
			require.Equal(t, types.StringArray{"B_CURRENT_ALIAS"}, page.Aliases)
			if mode == "safe_category" {
				require.Equal(t, types.StringArray{"Current"}, page.CategoryPath)
			}
			require.NotContains(t, string(page.PageMetadata), "PRIVATE_INVALID_SOURCE_A_METADATA")
			t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "true")
			t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", "public-two")
			browser, err := svc.wikiService.(*wikiPageService).VerifiedWikiBrowserReadContext(
				types.WithLegacyReadScope(documentaccess.Web("A", 1)), "public-two")
			require.NoError(t, err)
			visible, err := svc.wikiService.GetPageBySlug(browser, "public-two", old.Slug)
			require.NoError(t, err)
			response, err := json.Marshal(visible)
			require.NoError(t, err)
			require.NotContains(t, string(response), "PRIVATE_INVALID_SOURCE_A_")
			require.Contains(t, visible.Content, "CURRENT_B_ONLY_BODY")
			healthyVisible, err := svc.wikiService.GetPageBySlug(browser, "public-two", healthy.Slug)
			require.NoError(t, err)
			require.Equal(t, "HEALTHY_B_ONLY", healthyVisible.Content)
			var retained int64
			// Audit only aggregate metadata; historical bodies must remain unreadable.
			require.NoError(t, db.Raw("SELECT COUNT(*) FROM wiki_page_revisions "+
				"WHERE page_id=? AND version=? AND content=? AND CAST(aliases AS TEXT) LIKE ?",
				old.ID, old.Version, old.Content,
				"%PRIVATE_INVALID_SOURCE_A_ALIAS%",
			).Scan(&retained).Error)
			require.EqualValues(t, 1, retained, "protected original aliases remain in retained history")
			var historical types.WikiPageRevision
			require.ErrorIs(t, db.WithContext(browser).First(&historical,
				"page_id=? AND version=?", old.ID, old.Version).Error, types.ErrLegacySourceRestricted,
				"verified browser page capability keeps historical revisions closed by the blanket source restriction")
			require.Zero(t, historical.Version, "denied historical payload must not be populated")
			require.Empty(t, historical.Content, "denied historical body must not be returned")
			require.Empty(t, historical.Title, "denied historical title must not be returned")
			require.Empty(t, historical.Summary, "denied historical summary must not be returned")
			require.Empty(t, historical.Aliases, "denied historical aliases must not be returned")
			historicalJSON, marshalErr := json.Marshal(historical)
			require.NoError(t, marshalErr)
			require.NotContains(t, string(historicalJSON), "PRIVATE_INVALID_SOURCE_A_")
			var seal repository.WikiMCPProvenance
			require.NoError(t, db.First(&seal, "page_id=?", old.ID).Error)
			var versions map[string]string
			require.NoError(t, json.Unmarshal([]byte(seal.SourceVersions), &versions))
			require.Len(t, versions, 1)
			require.Contains(t, versions, "other-current")
			fresh, err := svc.personalWikiProofContext(ctx, "public-two", "other-current")
			require.NoError(t, err)
			require.Empty(
				t,
				repository.WikiDerivedRefreshTargets(
					fresh,
					"other-current",
				),
				"restart must reuse only the newly verified B contribution",
			)
			if mode == "revocation_rejoin" || mode == "trash_rejoin" {
				if mode == "revocation_rejoin" {
					require.NoError(t, db.Exec("UPDATE data_sources SET legacy_access_state='unmanaged' WHERE "+
						"id='asset-revoked-source'").Error)
				} else {
					digest := sha256.Sum256([]byte(records[0].Manifest))
					restore := recycle.RestoreCommand{
						TenantID: 1, KBID: "public-two", ActorID: "A", RecordID: records[0].ID,
						OperationID: "reduced-model-rejoin", ExpectedVersion: 1,
						ManifestDigest: hex.EncodeToString(digest[:]), IndexesVerified: true,
					}
					_, err = recycle.New(db).BeginRestore(ctx, restore)
					require.NoError(t, err)
					restore.ExpectedVersion++
					_, err = recycle.New(db).FinishRestore(ctx, restore)
					require.NoError(t, err)
					require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
						return repository.ReconcileRestoredAssetWiki(ctx, tx, 1, "public-two", source.ID)
					}))
				}
				rejoin, err := svc.personalWikiProofContext(ctx, "public-two", source.ID)
				require.NoError(t, err)
				targets := repository.WikiDerivedRefreshTargets(rejoin, source.ID)
				require.Len(t, targets, 1)
				require.ElementsMatch(t, []string{source.ID, "other-current"}, targets[0].Sources)
				var current types.WikiPage
				currentReadContext, readErr := svc.wikiService.(*wikiPageService).VerifiedWikiBrowserReadContext(
					types.WithLegacyReadScope(documentaccess.Web("A", 1)), "public-two")
				require.NoError(t, readErr)
				currentPage, readErr := svc.wikiService.GetPageBySlug(currentReadContext, "public-two", old.Slug)
				require.NoError(t, readErr)
				current = *currentPage
				require.Contains(t, current.Content, "CURRENT_B_ONLY_BODY")
				updates := reconcileWikiDerivedRefresh(
					rejoin,
					WikiPendingOp{
						KnowledgeID:        source.ID,
						Op:                 WikiOpIngest,
						DerivedRefreshOnly: true,
					},
					nil,
				)
				model := &derivedRefreshModel{answer: "{\"supported\":true,\"title\":\"Current A and B\"," +
					"\"aliases\":[\"RESTORED_CURRENT_ALIAS\"],\"summary\":\"Restored A and " +
					"B\",\"markdown\":\"# Subject\\nFRESH_A_AND_B_AFTER_REAUTHORIZAT" +
					"ION\"}"}
				changed, _, _, err := svc.refreshDerivedWikiPage(
					rejoin,
					model,
					"public-two",
					old.Slug,
					updates,
					1,
					nil,
					&result,
				)
				require.NoError(t, err)
				require.True(t, changed)
				currentReadContext, readErr = svc.wikiService.(*wikiPageService).VerifiedWikiBrowserReadContext(
					types.WithLegacyReadScope(documentaccess.Web("A", 1)), "public-two")
				require.NoError(t, readErr)
				currentPage, readErr = svc.wikiService.GetPageBySlug(currentReadContext, "public-two", old.Slug)
				require.NoError(t, readErr)
				current = *currentPage
				require.Contains(t, current.Content, "FRESH_A_AND_B_AFTER_REAUTHORIZATION")
				require.ElementsMatch(t, []string{source.ID, "other-current"}, current.SourceRefs)
				require.Equal(t, types.StringArray{"RESTORED_CURRENT_ALIAS"}, current.Aliases)
				require.NotContains(t, string(current.PageMetadata), "PRIVATE_INVALID_SOURCE_A_METADATA")
			}
		})
	}
}

func TestWikiAssetRepairNonglobalProofGapRetainsComposite(t *testing.T) {
	for _, gap := range []string{"disabled", "temporarily_unparsed"} {
		t.Run(gap, func(t *testing.T) {
			db, svc, old := wikiPublishedSourceRefreshFixture(t, true)
			db, err := types.EnableAssetLifecycleGuards(db)
			require.NoError(t, err)
			repo := repository.NewWikiPageRepository(db)
			svc.wikiService.(*wikiPageService).repo = repo
			svc.knowledgeSvc.(*knowledgeService).repo = repository.NewKnowledgeRepository(db)
			svc.chunkRepo = repository.NewChunkRepository(db)
			ctx := types.WithExecutionTenant(context.Background(), 1)
			var source types.Knowledge
			require.NoError(t, db.First(&source, "id=?", "public-two-doc").Error)
			records, err := recycle.New(db).Trash(
				ctx,
				recycle.TrashCommand{
					TenantID:    1,
					KBID:        "public-two",
					ActorID:     "A",
					OperationID: "nonglobal-gap-trash",
					Items: []recycle.Selection{{
						ID:        source.ID,
						UpdatedAt: source.UpdatedAt,
					}},
				},
			)
			require.NoError(t, err)
			digest := sha256.Sum256([]byte(records[0].Manifest))
			restore := recycle.RestoreCommand{
				TenantID:        1,
				KBID:            "public-two",
				ActorID:         "A",
				RecordID:        records[0].ID,
				OperationID:     "nonglobal-gap-restore",
				ExpectedVersion: 1,
				ManifestDigest:  hex.EncodeToString(digest[:]),
				IndexesVerified: true,
			}
			_, err = recycle.New(db).BeginRestore(ctx, restore)
			require.NoError(t, err)
			restore.ExpectedVersion++
			_, err = recycle.New(db).FinishRestore(ctx, restore)
			require.NoError(t, err)
			if gap == "disabled" {
				require.NoError(
					t,
					db.Exec(
						"UPDATE knowledges SET enable_status='disabled' WHERE id=?",
						source.ID,
					).Error,
				)
			} else {
				require.NoError(t, db.Exec("UPDATE knowledges SET parse_status='running' WHERE id=?", source.ID).Error)
			}
			work, err := svc.personalWikiProofContext(ctx, "public-two", "other-current")
			require.NoError(t, err)
			require.Empty(
				t,
				repository.WikiDerivedRefreshTargets(
					work,
					"other-current",
				),
				"missing active contributor authority cannot become global deletion",
			)
			var hidden types.WikiPage
			require.ErrorIs(t, db.First(&hidden, "id=?", old.ID).Error, gorm.ErrRecordNotFound)
			// An unrelated normal publication remains possible under exactly B's
			// live current proof, while the composite stays inaccessible.
			fresh := &types.WikiPage{
				ID:              "new-healthy-page",
				TenantID:        1,
				KnowledgeBaseID: "public-two",
				Slug:            "summary/new-healthy",
				Title:           "Healthy",
				PageType:        types.WikiPageTypeSummary,
				Status:          types.WikiPageStatusPublished,
				Version:         1,
				Content:         "NEW_HEALTHY_CURRENT_B",
				SourceRefs:      types.StringArray{"other-current"},
			}
			trace, _ := repository.StartWikiInputTrace(work, "other-current")
			require.NoError(t, repo.Create(trace, fresh))
			require.NoError(t, db.First(&hidden, "id=?", fresh.ID).Error)
			require.Equal(t, fresh.Content, hidden.Content)
		})
	}
}

type assetRepairModelService struct {
	interfaces.ModelService
	model chat.Chat
}

func (m assetRepairModelService) GetChatModel(context.Context, string) (chat.Chat, error) {
	return m.model, nil
}

func TestWikiAssetRepairHeldIndexRealFinalizeAndRetry(t *testing.T) {
	for _, origin := range []string{
		types.WikiEditSourcePipeline, "pipeline_with_empty_source", types.WikiEditSourceUser, "",
	} {
		t.Run("origin_"+origin, func(t *testing.T) {
			emptySource := origin == "pipeline_with_empty_source"
			if emptySource {
				origin = types.WikiEditSourcePipeline
			}
			db, svc, _ := wikiPublishedSourceRefreshFixture(t, true)
			db, err := types.EnableAssetLifecycleGuards(db)
			require.NoError(t, err)
			repo := repository.NewWikiPageRepository(db)
			svc.wikiService.(*wikiPageService).repo = repo
			svc.knowledgeSvc.(*knowledgeService).repo = repository.NewKnowledgeRepository(db)
			svc.chunkRepo = repository.NewChunkRepository(db)
			ctx := types.WithExecutionTenant(context.Background(), 1)
			if emptySource {
				addWikiVerifiedEmptyGitLabSource(t, db)
			}
			initial, err := repository.BeginWikiPublishedSourceRefresh(ctx, repo, "public-two", "public-two-doc")
			require.NoError(t, err)
			index := &types.WikiPage{
				ID:              "held-generated-index",
				TenantID:        1,
				KnowledgeBaseID: "public-two",
				Slug:            "index",
				Title:           "Index",
				PageType:        types.WikiPageTypeIndex,
				Status:          types.WikiPageStatusPublished,
				Version:         1,
				Content:         "OLD_INDEX_CONTAINS_PRIVATE_A",
				SourceRefs:      types.StringArray{"public-two-doc", "other-current"},
				LastEditSource:  origin,
			}
			require.NoError(t, repo.Create(initial, index))
			if origin == types.WikiEditSourcePipeline {
				// A known pipeline index may predate provenance. Its old body still
				// never enters a prompt and is not retrospectively certified.
				require.NoError(t, db.Delete(&repository.WikiMCPProvenance{}, "page_id=?", index.ID).Error)
			}
			summary := &types.WikiPage{
				ID:              "healthy-summary-b",
				TenantID:        1,
				KnowledgeBaseID: "public-two",
				Slug:            "summary/healthy-b",
				Title:           "Healthy B",
				PageType:        types.WikiPageTypeSummary,
				Status:          types.WikiPageStatusPublished,
				Version:         1,
				Content:         "CURRENT_B_BODY",
				Summary:         "CURRENT_B_INDEX_INPUT",
				SourceRefs:      types.StringArray{"other-current"},
			}
			traceB, _ := repository.StartWikiInputTrace(initial, "other-current")
			require.NoError(t, repo.Create(traceB, summary))
			var source types.Knowledge
			require.NoError(t, db.First(&source, "id=?", "public-two-doc").Error)
			_, err = recycle.New(db).Trash(
				ctx,
				recycle.TrashCommand{
					TenantID:    1,
					KBID:        "public-two",
					ActorID:     "A",
					OperationID: "index-repair-trash",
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
							1,
							"public-two",
							source.ID,
						)
					},
				),
			)
			// Human/unknown index bodies are deliberately unsupported by automatic
			// regeneration. A normal upload's existing finalize change must still drain.
			if origin != types.WikiEditSourcePipeline {
				raw, _ := json.Marshal(wikiFinalizeRow{Change: &wikiFinalizeChange{Action: wikiFinalizeAdded}})
				require.NoError(
					t,
					db.Create(
						&types.TaskPendingOp{
							TenantID: 1,
							TaskType: wikiFinalizeTaskType,
							Scope:    wikiTaskScope,
							ScopeID:  "public-two",
							Op:       wikiFinalizeOpChange,
							Payload:  raw,
						},
					).Error,
				)
			}
			svc.pendingRepo = repository.NewTaskPendingOpsRepository(db)
			svc.kbService = &wikiGuardKBService{
				kb: &types.KnowledgeBase{
					ID:             "public-two",
					TenantID:       1,
					SummaryModelID: "asset-index-model",
					IndexingStrategy: types.IndexingStrategy{
						WikiEnabled: true,
					},
				},
			}
			svc.task = &wikiGuardTaskQueue{}
			if origin == types.WikiEditSourcePipeline {
				svc.knowledgeSvc.(*knowledgeService).config.PersonalMCP.Enabled = false
			}
			model := &derivedRefreshModel{
				answer: "NEW_INDEX_FROM_CURRENT_B",
				fail:   origin == types.WikiEditSourcePipeline,
			}
			svc.modelService = assetRepairModelService{model: model}
			raw, _ := json.Marshal(WikiIngestPayload{TenantID: 1, KnowledgeBaseID: "public-two"})
			task := asynq.NewTask(types.TypeWikiFinalize, raw)
			err = svc.processWikiFinalize(ctx, task)
			if origin == types.WikiEditSourcePipeline {
				require.Error(t, err)
				var hidden types.WikiPage
				require.ErrorIs(t, db.First(&hidden, "id=?", index.ID).Error, gorm.ErrRecordNotFound)
				var rows int64
				require.NoError(
					t,
					db.Table("task_pending_ops").Where(
						"task_type=? AND scope=?",
						wikiFinalizeTaskType,
						wikiTaskScope,
					).Count(&rows).Error,
				)
				require.Greater(t, rows, int64(0))
				// New worker context after the failed delivery reuses durable work.
				model.fail = false
				err = svc.processWikiFinalize(ctx, task)
			}
			require.NoError(t, err)
			var rows int64
			require.NoError(
				t,
				db.Table("task_pending_ops").Where(
					"task_type=? AND scope=?",
					wikiFinalizeTaskType,
					wikiTaskScope,
				).Count(&rows).Error,
			)
			require.Zero(t, rows, "normal finalize must complete and drain its original lane")
			var visible types.WikiPage
			if origin != types.WikiEditSourcePipeline {
				require.Zero(t, model.calls)
				require.ErrorIs(t, db.First(&visible, "id=?", index.ID).Error, gorm.ErrRecordNotFound)
				return
			}
			bareErr := db.First(&visible, "id=?", index.ID).Error
			if db.Name() == "sqlite" {
				require.ErrorIs(t, bareErr, gorm.ErrRecordNotFound,
					"bare ORM cannot enroll affected current index metadata")
			} else {
				require.Equal(t, "postgres", db.Name())
				require.NoError(t, bareErr)
			}
			current, readErr := svc.wikiService.GetPageBySlug(
				types.WithLocalSourceContentRead(types.WithLegacyReadScope(documentaccess.Web("A", 1))),
				"public-two", index.Slug)
			require.NoError(t, readErr)
			require.Equal(t, index.ID, current.ID)
			visible = *current
			require.Equal(t, "NEW_INDEX_FROM_CURRENT_B", visible.Content)
			require.Equal(t, types.StringArray{"other-current"}, visible.SourceRefs)
			require.Equal(t, types.WikiPageStatusPublished, visible.Status)
			for _, message := range model.messages {
				require.Contains(t, message.Content, "CURRENT_B_INDEX_INPUT")
				require.NotContains(t, message.Content, "OLD_INDEX_CONTAINS_PRIVATE_A")
			}
		})
	}
}
