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

func wikiPreparedUnaffectedParentFixture(t *testing.T) (*gorm.DB, interfaces.WikiPageRepository, *types.WikiPage, *types.WikiPage) {
	t.Helper()
	db, original, _, parent, _ := wikiSelectedAdmissionFixture(t)
	repo := repository.NewWikiPageRepository(db)
	producer, _, err := repository.BeginWikiDocumentRefreshGeneration(original, repo, "public-two", "phase-b", "phase-c")
	require.NoError(t, err)
	trace, active := repository.StartWikiInputTrace(producer, "phase-b")
	require.NotNil(t, active)
	child := &types.WikiPage{
		ID: "prepared-child", TenantID: 1, KnowledgeBaseID: "public-two", Slug: "concept/prepared-child",
		Title: "Synthetic child", PageType: "concept", Status: "published", Version: 1,
		Content: "CURRENT_PHASE_B_CHILD", ParentSlug: parent.Slug,
		SourceRefs: types.StringArray{"phase-b"}, LastEditSource: types.WikiEditSourcePipeline,
	}
	require.NoError(t, repo.Create(trace, child))
	// Same independent B input permits a genuine narrow child seal while the
	// parent's separate row authority may later be withdrawn. Never synthesize
	// or rewrite a positive seal to manufacture this distinction.
	var seal repository.WikiMCPProvenance
	require.NoError(t, db.Where("page_id=?", child.ID).Take(&seal).Error)
	var closure map[string]string
	require.NoError(t, json.Unmarshal([]byte(seal.SourceVersions), &closure))
	require.Len(t, closure, 1)
	require.NotEmpty(t, closure["phase-b"])
	var affected int64
	require.NoError(t, db.Raw("SELECT count(*) FROM knowledge_asset_wiki_holds WHERE tenant_id=1 AND page_id IN ?", []string{child.ID, parent.ID}).Scan(&affected).Error)
	require.Zero(t, affected, "this regression specifically needs unaffected source-valid rows")
	return db, repo, child, parent
}

func TestWikiMetadataPreparedUnaffectedPageRequiresFullParentProof(t *testing.T) {
	for _, mode := range []string{"current", "parent_wrong_seal", "parent_missing", "parent_dependency", "parent_growth_before_hydration", "healthy_sibling", "final_parent_change", "final_source_change"} {
		t.Run(mode, func(t *testing.T) {
			db, repo, child, parent := wikiPreparedUnaffectedParentFixture(t)
			target := child
			switch mode {
			case "parent_wrong_seal":
				require.NoError(t, db.Exec("UPDATE wiki_mcp_provenance SET page_sha256=? WHERE page_id=?", strings.Repeat("0", 64), parent.ID).Error)
			case "parent_missing", "healthy_sibling":
				// Adversarial visibility withdrawal of the parent only. The B
				// document and independently sealed child remain unchanged.
				require.NoError(t, db.Exec("UPDATE wiki_pages SET deleted_at=CURRENT_TIMESTAMP WHERE id=?", parent.ID).Error)
				if mode == "healthy_sibling" {
					var sibling types.WikiPage
					// phase-c is independently and genuinely sealed in the fixture.
					require.NoError(t, db.Raw("SELECT * FROM wiki_pages WHERE id='phase-c-page' AND tenant_id=1").Scan(&sibling).Error)
					target = &sibling
				}
			}
			failure := errors.New("synthetic complete parent source dependency")
			fullProofs, parentProofs := 0, 0
			require.NoError(t, db.Callback().Query().After("gorm:query").Register("test:prepared_full_source", func(work *gorm.DB) {
				seal, ok := work.Statement.Dest.(*repository.WikiMCPProvenance)
				if ok && metadataNestedFullVerifier() {
					fullProofs++
					if seal.PageID == parent.ID {
						parentProofs++
						if mode == "parent_dependency" {
							_ = work.AddError(failure)
						}
					}
				}
			}))
			grew := false
			require.NoError(t, db.Callback().Row().Before("gorm:row").Register("test:prepared_parent_transport", func(work *gorm.DB) {
				if mode != "parent_growth_before_hydration" || grew || !strings.Contains(work.Statement.SQL.String(), "SELECT * FROM wiki_pages WHERE id=?") || len(work.Statement.Vars) == 0 || work.Statement.Vars[0] != parent.ID {
					return
				}
				grew = true
				clean := work.Session(&gorm.Session{NewDB: true, Initialized: true}).Session(&gorm.Session{})
				_ = work.AddError(clean.Exec("UPDATE wiki_pages SET content=? WHERE id=?", strings.Repeat("x", 1<<20), parent.ID).Error)
			}))
			ctx := repository.WithWikiInteractiveRead(documentaccess.Web("A", 1))
			err := repository.WithWikiInteractiveSnapshot(ctx, repo,
				func(scoped context.Context, _ interfaces.WikiPageRepository, tx *gorm.DB) error {
					query := tx.WithContext(scoped).Model(&types.WikiPage{}).
						Where("tenant_id=? AND knowledge_base_id=? AND id=?", 1, "public-two", target.ID)
					err := repository.VerifySelectedPreparedWikiPageForTest(query, target, func(candidate *types.WikiPage) {
						require.LessOrEqual(t, len(candidate.Content), 1<<16, "private parent must stay bounded before hydration/proof")
					})
					if err != nil {
						return err
					}
					if mode == "final_parent_change" {
						return tx.Exec("UPDATE wiki_mcp_provenance SET page_sha256=? WHERE page_id=?", strings.Repeat("0", 64), parent.ID).Error
					}
					if mode == "final_source_change" {
						return tx.Exec("UPDATE chunks SET content='UNVERIFIED_AFTER_PROOF' WHERE knowledge_id='phase-b'").Error
					}
					return nil
				})
			if mode == "current" || mode == "healthy_sibling" {
				require.NoError(t, err)
				require.Positive(t, fullProofs, "metadata-unaffected is never a full source-proof exemption")
				if mode == "current" {
					require.Positive(t, parentProofs, "the recursive parent's COMPLETE verifier must run")
				}
			} else {
				require.Error(t, err)
				if mode == "parent_dependency" {
					require.ErrorIs(t, err, failure)
				}
				if mode == "parent_growth_before_hydration" {
					require.True(t, grew, "actual parent hydration edge must be reached")
				}
			}
		})
	}
}
