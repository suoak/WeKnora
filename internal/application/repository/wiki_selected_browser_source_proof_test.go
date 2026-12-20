package repository_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Actual production A+B seal, lifecycle, parsed B reconstruction and private
// fresh issuer from the existing fixture. Only adversarial negative mutations
// are raw SQL. No synthetic positive seal/hash or local-read mode is used.
func TestWikiSelectedBrowserPrivateSourceProofBeforeCount(t *testing.T) {
	for _, mode := range []string{"current", "parent", "same_epoch_content", "wrong_seal", "duplicate_closure", "oversize_closure", "revoked", "missing_receipt", "parent_wrong_seal", "source_dependency", "final_source_change", "local_refused", "existing_browser_refused"} {
		t.Run(mode, func(t *testing.T) {
			withParent := mode == "parent" || mode == "parent_wrong_seal"
			db, repo, page, _ := assetWikiRevokedBrowserFixtureParent(t, false, withParent)
			failure := errors.New("synthetic ORIGINAL selected source dependency")
			switch mode {
			case "same_epoch_content":
				var epoch struct {
					Generation  int64
					Incarnation string
				}
				require.NoError(t, db.Raw("SELECT generation,incarnation FROM document_access_epochs WHERE knowledge_id='browser-current-b'").Scan(&epoch).Error)
				require.NoError(t, db.Exec("UPDATE chunks SET content='UNSEALED_SAME_EPOCH_INPUT' WHERE id='browser-b-chunk'").Error)
				// Adversarial stale-epoch replay only. Production triggers remain
				// installed and no positive seal/receipt is synthesized.
				require.NoError(t, db.Exec("UPDATE document_access_epochs SET generation=?,incarnation=? WHERE knowledge_id='browser-current-b'", epoch.Generation, epoch.Incarnation).Error)
			case "wrong_seal":
				require.NoError(t, db.Exec("UPDATE wiki_mcp_provenance SET page_sha256='wrong' WHERE page_id=?", page.ID).Error)
			case "duplicate_closure":
				var seal repository.WikiMCPProvenance
				require.NoError(t, db.Where("page_id=?", page.ID).Take(&seal).Error)
				var versions map[string]string
				require.NoError(t, json.Unmarshal([]byte(seal.SourceVersions), &versions))
				require.Len(t, versions, 1)
				version := versions["browser-current-b"]
				require.Len(t, version, 64)
				// Same logical map/hash, adversarial duplicate physical key:
				// strict source closure must refuse before any header authority.
				duplicate := `{"browser-current-b":"` + version + `","browser-current-b":"` + version + `"}`
				require.NoError(t, db.Exec("UPDATE wiki_mcp_provenance SET source_versions=? WHERE page_id=?", duplicate, page.ID).Error)
			case "oversize_closure":
				require.NoError(t, db.Exec("UPDATE wiki_mcp_provenance SET source_versions=? WHERE page_id=?", strings.Repeat(" ", 256<<10+1), page.ID).Error)
			case "revoked":
				require.NoError(t, db.Exec("UPDATE data_sources SET legacy_access_state='revoked' WHERE id='browser-b-source'").Error)
			case "missing_receipt":
				require.NoError(t, db.Exec("DELETE FROM task_pending_ops WHERE scope=? AND scope_id=? AND json_extract(payload,'$.page_id')=?", types.WikiAssetMetadataAttestationScope, "public-two", page.ID).Error)
			case "parent_wrong_seal":
				require.NoError(t, db.Exec("UPDATE wiki_mcp_provenance SET page_sha256='wrong' WHERE page_id='browser-parent'").Error)
			case "source_dependency":
				require.NoError(t, db.Callback().Row().Before("gorm:row").Register("test:selected_source_dependency", func(work *gorm.DB) {
					if strings.Contains(work.Statement.SQL.String(), "SELECT tenant_id AS tenant FROM knowledges") {
						_ = work.AddError(failure)
					}
				}))
			}
			base := documentaccess.Web("A", 1)
			if mode == "local_refused" {
				base = types.WithLocalSourceContentRead(base)
			}
			if mode == "existing_browser_refused" {
				base = types.WithWikiVerifiedPageReadGuard(base, "public-two", []string{page.ID}, func(*gorm.DB, string, string, *types.WikiPage) error { return nil })
			}
			ctx := repository.WithWikiInteractiveRead(base)
			var buffered int64
			err := repository.WithWikiInteractiveSnapshot(ctx, repo, func(scoped context.Context, _ interfaces.WikiPageRepository, tx *gorm.DB) error {
				query := tx.WithContext(scoped).Model(&types.WikiPage{}).Where("tenant_id=? AND knowledge_base_id=? AND id=?", 1, "public-two", page.ID)
				prepared, err := repository.PrepareSelectedSQLiteWikiMetadataForTest(query, 1, "public-two", []*types.WikiPage{page})
				if err != nil {
					return err
				}
				// PRIVATE scalar only: no browser guard is installed or returned.
				// Raw uses the actual completed-set predicate under the original
				// snapshot/caller context. Public COUNT/List routing is NOT enabled.
				predicate, err := types.WikiAssetMetadataReadPredicate(prepared, "p")
				if err != nil {
					return err
				}
				if err := tx.WithContext(prepared.Statement.Context).Raw(`SELECT count(*) FROM wiki_pages p
 WHERE p.id=? AND p.tenant_id=? AND p.knowledge_base_id=? AND (?)`, page.ID, 1, "public-two", predicate).Scan(&buffered).Error; err != nil {
					return err
				}
				if mode == "final_source_change" {
					return tx.Exec("UPDATE chunks SET content='CHANGED_AFTER_BUFFER' WHERE id='browser-b-chunk'").Error
				}
				return nil
			})
			if mode == "source_dependency" {
				require.ErrorIs(t, err, failure)
				return
			}
			if mode == "local_refused" || mode == "existing_browser_refused" || mode == "final_source_change" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			if mode == "current" || mode == "parent" {
				require.EqualValues(t, 1, buffered)
			} else {
				require.Zero(t, buffered)
			}
		})
	}
}
