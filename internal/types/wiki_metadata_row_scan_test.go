package types

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestWikiMetadataSingleRowDependencyCancellationAndMultiplicity(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db := assetReadFixtureBackend(t, backend)
			var value int
			require.NoError(t, wikiMetadataScanRow(db, "SELECT 1", nil, &value))
			require.Equal(t, 1, value)
			require.ErrorIs(t, wikiMetadataScanRow(db, "SELECT 1 WHERE false", nil, &value), sql.ErrNoRows)
			require.ErrorIs(t, wikiMetadataScanRow(db, "SELECT 1 UNION ALL SELECT 2", nil, &value), ErrAssetNotVisible)
			failure := errors.New("synthetic single-row dependency failure")
			require.NoError(t, db.Callback().Row().Before("gorm:row").Register("test:metadata_row_failure", func(tx *gorm.DB) {
				_ = tx.AddError(failure)
			}))
			require.NotPanics(t, func() {
				require.ErrorIs(t, wikiMetadataScanRow(db, "SELECT 1", nil, &value), failure)
			})
			require.NoError(t, db.Callback().Row().Remove("test:metadata_row_failure"))
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			require.ErrorIs(t, wikiMetadataScanRow(db.WithContext(ctx), "SELECT 1", nil, &value), context.Canceled)
		})
	}
}

// Inject at the exact later branch, not an earlier source read. The protocol
// fixture intentionally does not claim production issuer/ordinary seal proof.
func TestWikiSQLiteMetadataLaterRowFailuresNeverPanic(t *testing.T) {
	for _, branch := range []string{"physical", "epoch", "nav_size", "parent_slug", "parent_hold", "parent_transport", "folder_parent"} {
		t.Run(branch, func(t *testing.T) {
			db, page, receipt := wikiSQLiteVerifierFixture(t)
			require.NoError(t, db.AutoMigrate(&WikiFolder{}))
			parent := &WikiPage{
				ID: "parent", TenantID: 1, KnowledgeBaseID: "kb", Slug: "concept/parent",
				Title: "Parent", Version: 1, SourceRefs: StringArray{"live"},
			}
			require.NoError(t, db.Create(parent).Error)
			require.NoError(t, db.Exec(`INSERT INTO wiki_mcp_provenance VALUES('parent',1,'kb',?,?,?)`,
				receipt.SealSHA256, receipt.DependencySHA256, `{"live":"`+strings.Repeat("a", 64)+`"}`).Error)
			parentHash, err := WikiAssetMetadataParentPhysicalDigest(db, parent.ID, 1, "kb")
			require.NoError(t, err)
			page.ParentSlug = parent.Slug
			receipt.Navigation = []WikiAssetMetadataNavigation{{Kind: "page", ID: parent.ID, SHA256: parentHash}}
			if branch == "folder_parent" {
				require.NoError(t, db.Create(&WikiFolder{ID: "folder", TenantID: 1, KnowledgeBaseID: "kb", Name: "Current"}).Error)
				hash, err := WikiAssetMetadataPhysicalDigest(db, "folder", "folder", 1, "kb")
				require.NoError(t, err)
				page.ParentSlug, page.FolderID = "", "folder"
				receipt.Navigation = []WikiAssetMetadataNavigation{{Kind: "folder", ID: "folder", SHA256: hash}}
			}
			pattern := map[string]string{
				"physical": "SELECT typeof(", "epoch": "CAST(e.generation AS TEXT)",
				"nav_size": "SELECT COALESCE(length(CAST(", "parent_slug": "SELECT slug FROM wiki_pages",
				"parent_hold":      "SELECT count(*) FROM knowledge_asset_wiki_holds",
				"parent_transport": "SELECT page_sha256,dependency_sha256,source_versions FROM wiki_mcp_provenance",
				"folder_parent":    "SELECT COALESCE(parent_id,'') FROM wiki_folders",
			}[branch]
			failure := errors.New("synthetic later Wiki metadata dependency failure")
			injected := false
			require.NoError(t, db.Callback().Row().Before("gorm:row").Register("test:later_metadata_row_failure", func(tx *gorm.DB) {
				if strings.Contains(tx.Statement.SQL.String(), pattern) {
					injected = true
					_ = tx.AddError(failure)
				}
			}))
			require.NotPanics(t, func() {
				var err error
				switch branch {
				case "physical":
					_, err = WikiAssetMetadataPhysicalDigest(db, "page", page.ID, 1, "kb")
				case "epoch":
					// Restore the exact hydrated candidate; no earlier row mismatch
					// should mask the epoch-reader callback under test.
					page.ParentSlug = ""
					_, err = wikiSQLiteVerifyMetadata(db, page, &wikiMetadataProofBudget{})
				default:
					err = wikiSQLiteMetadataNavigation(db, page, &receipt, &wikiMetadataProofBudget{})
				}
				require.ErrorIs(t, err, failure)
			})
			require.True(t, injected, "the designated later branch must actually execute")
		})
	}
}
