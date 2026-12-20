package repository_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestWikiSelectedFolderGenuineRepairAndCurrentChainRefusals(t *testing.T) {
	for _, mode := range []string{
		"current", "a_only_ancestor", "missing_ancestor", "cross_tenant", "cross_kb", "cycle",
		"wrong_depth", "over_depth", "wrong_path", "rename_at_finish", "delete_at_finish", "move_at_finish",
		"private_at_finish", "task_at_finish", "source_at_finish", "cancel", "dependency",
	} {
		t.Run(mode, func(t *testing.T) {
			// Actual A+B v1 -> Trash/restore A -> targeted parsed B-only v2.
			// Both folder levels are materialized by the production page writer.
			db, repo, page, _ := assetWikiRevokedBrowserFixtureNavigation(t, false, false, true)
			require.Equal(t, types.StringArray{"Root", "Child"}, page.CategoryPath)
			var folders []types.WikiFolder
			require.NoError(t, db.Raw("SELECT * FROM wiki_folders WHERE tenant_id=1 AND knowledge_base_id='public-two' AND deleted_at IS NULL ORDER BY depth").Scan(&folders).Error)
			require.Len(t, folders, 2)
			root, leaf := folders[0], folders[1]
			require.Equal(t, "Root", root.Path)
			require.Equal(t, root.ID, leaf.ParentID)
			require.Equal(t, page.FolderID, leaf.ID)
			var ops []types.TaskPendingOp
			require.NoError(t, db.Where("tenant_id=1 AND scope=? AND scope_id='public-two'", types.WikiAssetMetadataAttestationScope).Find(&ops).Error)
			proved := false
			for _, op := range ops {
				r, err := types.ParseWikiAssetMetadataReceipt(op.Payload)
				require.NoError(t, err)
				if r.Page != page.ID || r.Version != page.Version {
					continue
				}
				require.Len(t, r.Navigation, 2)
				for i, folder := range []types.WikiFolder{leaf, root} {
					digest, err := types.WikiAssetMetadataPhysicalDigest(db, "folder", folder.ID, 1, "public-two")
					require.NoError(t, err)
					require.Equal(t, types.WikiAssetMetadataNavigation{Kind: "folder", ID: folder.ID, SHA256: digest}, r.Navigation[i])
				}
				proved = true
			}
			require.True(t, proved, "genuine private issuer must bind both physical folder rows")
			if mode == "current" {
				ctx := repository.WithWikiInteractiveRead(types.WithLocalSourceContentRead(documentaccess.Web("A", 1)))
				require.NoError(t, repository.WithWikiInteractiveSnapshot(ctx, repo, func(scoped context.Context, pages interfaces.WikiPageRepository, _ *gorm.DB) error {
					found, err := pages.GetBySlug(scoped, "public-two", page.Slug)
					if err == nil {
						require.Equal(t, page.ID, found.ID)
						require.Equal(t, "FRESH_B_ONLY_BODY", found.Content)
					}
					return err
				}))
			}
			original, cancel := context.WithCancel(types.WithExecutionTenant(context.Background(), 1))
			defer cancel()
			producer, _, err := repository.BeginWikiDocumentRefreshGeneration(original, repo, "public-two", "browser-current-b")
			require.NoError(t, err)
			failure := errors.New("synthetic original folder dependency unavailable")
			taskAllowed := true
			if mode == "task_at_finish" {
				original, err = types.WithOrdinaryTaskDocumentRead(original, 1, "browser-current-b", "public-two", func(*gorm.DB) error {
					if !taskAllowed {
						return failure
					}
					return nil
				})
				require.NoError(t, err)
			}
			switch mode {
			case "a_only_ancestor":
				require.NoError(t, db.Exec("UPDATE wiki_folders SET name='A_ONLY_REVOKED_FOLDER',path='A_ONLY_REVOKED_FOLDER' WHERE id=?", root.ID).Error)
			case "missing_ancestor":
				require.NoError(t, db.Exec("UPDATE wiki_folders SET deleted_at=CURRENT_TIMESTAMP WHERE id=?", root.ID).Error)
			case "cross_tenant":
				require.NoError(t, db.Exec("UPDATE wiki_folders SET tenant_id=99 WHERE id=?", root.ID).Error)
			case "cross_kb":
				require.NoError(t, db.Exec("UPDATE wiki_folders SET knowledge_base_id='public-one' WHERE id=?", root.ID).Error)
			case "cycle":
				require.NoError(t, db.Exec("UPDATE wiki_folders SET parent_id=? WHERE id=?", leaf.ID, root.ID).Error)
			case "wrong_depth":
				require.NoError(t, db.Exec("UPDATE wiki_folders SET depth=7 WHERE id=?", root.ID).Error)
			case "wrong_path":
				require.NoError(t, db.Exec("UPDATE wiki_folders SET path='Root/Wrong' WHERE id=?", leaf.ID).Error)
			case "over_depth":
				// Negative storage only: extend the existing root into a valid
				// distinct 64-row chain, retaining sibling uniqueness, canonical
				// paths/depths and source-supported names at each level.
				parent, path, depth := root.ID, root.Path, root.Depth
				for i := range 62 {
					id := fmt.Sprintf("folder-over-%02d", i)
					path, depth = path+"/Root", depth+1
					require.NoError(t, db.Create(&types.WikiFolder{
						ID: id, TenantID: 1,
						KnowledgeBaseID: "public-two", ParentID: parent, Name: "Root", Path: path, Depth: depth,
					}).Error)
					parent = id
				}
				require.Equal(t, 63, depth)
				require.NoError(t, db.Exec("UPDATE wiki_folders SET parent_id=?,path=?,depth=64 WHERE id=?", parent, path+"/Child", leaf.ID).Error)
			case "dependency", "cancel":
				require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:folder_operational", func(tx *gorm.DB) {
					if tx.Statement.Table != "wiki_folders" {
						return
					}
					if mode == "cancel" {
						cancel()
						_ = tx.AddError(context.Canceled)
					} else {
						_ = tx.AddError(failure)
					}
				}))
			}
			var after func(*gorm.DB) error
			switch mode {
			case "rename_at_finish":
				after = func(tx *gorm.DB) error {
					return tx.Exec("UPDATE wiki_folders SET name='changed' WHERE id=?", root.ID).Error
				}
			case "delete_at_finish":
				after = func(tx *gorm.DB) error {
					return tx.Exec("UPDATE wiki_folders SET deleted_at=CURRENT_TIMESTAMP WHERE id=?", root.ID).Error
				}
			case "move_at_finish":
				after = func(tx *gorm.DB) error {
					return tx.Exec("UPDATE wiki_folders SET parent_id='' WHERE id=?", leaf.ID).Error
				}
			case "private_at_finish":
				after = func(tx *gorm.DB) error {
					return tx.Exec("INSERT INTO feishu_private_kbs(kb_id,owner_id) VALUES('public-two','B')").Error
				}
			case "task_at_finish":
				after = func(*gorm.DB) error { taskAllowed = false; return nil }
			case "source_at_finish":
				after = func(tx *gorm.DB) error {
					return tx.Exec("UPDATE chunks SET content='CHANGED_SOURCE' WHERE id='browser-b-chunk'").Error
				}
			}
			err = repository.VerifySelectedWikiNavigationForTest(original, producer, db, page, []string{"browser-current-b"}, after)
			if mode == "current" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				if mode == "task_at_finish" || mode == "dependency" {
					require.ErrorIs(t, err, failure)
				}
				if mode == "cancel" {
					require.ErrorIs(t, err, context.Canceled)
				}
				if strings.HasSuffix(mode, "_at_finish") {
					var unchanged types.WikiFolder
					require.NoError(t, db.Raw("SELECT * FROM wiki_folders WHERE id=?", root.ID).Scan(&unchanged).Error)
					require.Equal(t, root, unchanged, "failed end-capture changes must roll back")
				}
			}
		})
	}
}

func TestWikiSelectedFolderUnsafeAncestorHoldsOnlyAffectedPage(t *testing.T) {
	db, repo, page, _ := assetWikiRevokedBrowserFixtureNavigation(t, false, false, true)
	// Post-publication negative storage fault. An old signature and receipt
	// cannot authorize a newly unsupported ancestor label.
	require.NoError(t, db.Exec("UPDATE wiki_folders SET name='A_ONLY_REVOKED_FOLDER',path='A_ONLY_REVOKED_FOLDER' WHERE parent_id='' AND tenant_id=1 AND knowledge_base_id='public-two'").Error)
	original := types.WithExecutionTenant(context.Background(), 1)
	work, _, err := repository.BeginWikiDocumentRefreshGeneration(original, repo, "public-two", "browser-current-b")
	require.NoError(t, err, "unsupported navigation keeps only this page held")
	require.Empty(t, repository.WikiDerivedRefreshTargets(work, "browser-current-b"))
	trace, active := repository.StartWikiInputTrace(work, "browser-current-b")
	require.NotNil(t, active)
	healthy := &types.WikiPage{
		ID: "folder-healthy-b", TenantID: 1, KnowledgeBaseID: "public-two", Slug: "concept/healthy-b",
		Title: "Current B", Content: "HEALTHY_CURRENT_B", PageType: "concept", Status: "published", Version: 1,
		SourceRefs: types.StringArray{"browser-current-b"}, LastEditSource: types.WikiEditSourcePipeline,
	}
	require.NoError(t, repo.Create(trace, healthy))
	require.NoError(t, repository.CheckOrdinarySourceSealForTest(work, db, healthy))
	ctx := repository.WithWikiInteractiveRead(types.WithLocalSourceContentRead(documentaccess.Web("A", 1)))
	require.NoError(t, repository.WithWikiInteractiveSnapshot(ctx, repo, func(scoped context.Context, pages interfaces.WikiPageRepository, _ *gorm.DB) error {
		found, err := pages.GetBySlug(scoped, "public-two", healthy.Slug)
		if err != nil {
			return err
		}
		require.Equal(t, healthy.Content, found.Content)
		_, denied := pages.GetBySlug(scoped, "public-two", page.Slug)
		require.Error(t, denied, "changed folder invalidates the affected page's dependency proof")
		return nil
	}))
}
