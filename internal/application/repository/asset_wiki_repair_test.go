package repository_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/recycle"
	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestAssetWikiTargetedRepair(t *testing.T) {
	for _, failure := range []string{"", "source_changes", "source_revoked", "retrash", "write_failure", "seal_failure", "dropped_contributor", "external_context"} {
		t.Run(failure, func(t *testing.T) {
			f := documentaccess.New(t)
			db, err := types.EnableAssetLifecycleGuards(f.DB)
			require.NoError(t, err)
			ctx := types.WithExecutionTenant(context.Background(), 99)
			repo := repository.NewWikiPageRepository(db)
			generation, err := repository.BeginWikiPublishedSourceRefresh(ctx, repo, "public-kb", "public-doc", "denied-doc")
			require.NoError(t, err)
			page := &types.WikiPage{ID: "held", TenantID: 99, KnowledgeBaseID: "public-kb", Slug: "concept/held", Title: "Held", PageType: "concept", Status: "published", Version: 1, Content: "OLD_BODY_MUST_STAY_HIDDEN", SourceRefs: types.StringArray{"public-doc", "denied-doc"}}
			require.NoError(t, repo.Create(generation, page))
			sibling := &types.WikiPage{ID: "sibling", TenantID: 99, KnowledgeBaseID: "public-kb", Slug: "concept/sibling", Title: "Sibling", PageType: "concept", Status: "published", Version: 1, Content: "Healthy sibling", SourceRefs: types.StringArray{"denied-doc"}}
			traced, _ := repository.StartWikiInputTrace(generation, "denied-doc")
			require.NoError(t, repo.Create(traced, sibling))
			var source types.Knowledge
			require.NoError(t, db.First(&source, "id=?", "public-doc").Error)
			trash := func(operation string) []recycle.TrashRecord {
				t.Helper()
				var current types.Knowledge
				require.NoError(t, db.First(&current, "id=?", source.ID).Error)
				var version int64
				require.NoError(t, db.Raw("SELECT COALESCE((SELECT version FROM knowledge_asset_lifecycles WHERE tenant_id=? AND knowledge_id=?),0)", 99, source.ID).Scan(&version).Error)
				rows, err := recycle.New(db).Trash(ctx, recycle.TrashCommand{TenantID: 99, KBID: "public-kb", ActorID: "C", OperationID: operation, Items: []recycle.Selection{{ID: source.ID, Version: version, UpdatedAt: current.UpdatedAt}}})
				require.NoError(t, err)
				return rows
			}
			records := trash("repair-trash")
			var visible types.WikiPage
			require.ErrorIs(t, db.First(&visible, "id=?", page.ID).Error, gorm.ErrRecordNotFound)
			require.NoError(t, db.First(&visible, "id=?", sibling.ID).Error)
			require.Equal(t, sibling.Content, visible.Content)
			// Normal sources still obtain a guarded generation while A is absent.
			duringTrash, err := repository.BeginWikiPublishedSourceRefresh(ctx, repo, "public-kb", "denied-doc")
			require.NoError(t, err)
			require.Empty(t, repository.WikiDerivedRefreshTargets(duringTrash, "denied-doc"))
			require.NoError(t, db.Exec("UPDATE chunks SET content=? WHERE knowledge_id=?", "CURRENT_B", "denied-doc").Error)
			// B's own normal publication completes while A remains trashed. Its
			// healthy sibling is refreshed without reading the held shared page.
			currentB, err := repository.BeginWikiPublishedSourceRefresh(ctx, repo, "public-kb", "denied-doc")
			require.NoError(t, err)
			nextSibling := *sibling
			nextSibling.Content = "Healthy current B"
			require.NoError(t, repo.Create(currentB, &nextSibling))
			digest := sha256.Sum256([]byte(records[0].Manifest))
			restore := recycle.RestoreCommand{TenantID: 99, KBID: "public-kb", ActorID: "C", RecordID: records[0].ID, OperationID: "repair-restore", ExpectedVersion: 1, ManifestDigest: hex.EncodeToString(digest[:]), IndexesVerified: true}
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
			require.NoError(t, db.Table("task_pending_ops").Where("scope='wiki_asset_repair' AND op='repair'").Count(&queued).Error)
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
				require.NoError(t, db.Exec("UPDATE chunks SET content=? WHERE knowledge_id=?", "NEWER_B", "denied-doc").Error)
			case "source_revoked":
				require.NoError(t, db.Exec("UPDATE knowledges SET enable_status='disabled' WHERE id=?", "denied-doc").Error)
			case "retrash":
				trash("repair-second-trash")
			case "write_failure":
				require.NoError(t, db.Exec(`CREATE TRIGGER fail_asset_repair BEFORE UPDATE ON wiki_pages WHEN NEW.id='held' BEGIN SELECT RAISE(ABORT,'injected page write failure'); END`).Error)
			case "seal_failure":
				require.NoError(t, db.Exec(`CREATE TRIGGER fail_asset_seal BEFORE UPDATE ON wiki_mcp_provenance WHEN NEW.page_id='held' BEGIN SELECT RAISE(ABORT,'injected seal failure'); END`).Error)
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
				require.NoError(t, db.Table("knowledge_asset_wiki_holds").Where("page_id=? AND resolved_at IS NULL", page.ID).Count(&unresolved).Error)
				require.Greater(t, unresolved, int64(0))
				var retained types.WikiPage
				require.NoError(t, db.Raw("SELECT * FROM wiki_pages WHERE id=?", page.ID).Scan(&retained).Error)
				require.Equal(t, "OLD_BODY_MUST_STAY_HIDDEN", retained.Content)
				require.NoError(t, db.Table("task_pending_ops").Where("scope='wiki_asset_repair' AND op='repair'").Count(&queued).Error)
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
			require.Empty(t, repository.WikiDerivedRefreshTargets(fresh, source.ID), "a restart must not regenerate a settled page")
		})
	}
}
