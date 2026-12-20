package repository_test

import (
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestWikiSelectedCaptureIsolationOwnsExactlyOneEpochTick(t *testing.T) {
	for _, extra := range []bool{false, true} {
		t.Run(map[bool]string{false: "owned_tick", true: "extra_tick_rolls_back"}[extra], func(t *testing.T) {
			db, original, _, b, c := wikiSelectedAdmissionFixture(t)
			// Deliberately UNSEALED storage input; B and C retain their genuine
			// production-generated seals. No synthetic positive proof is made.
			bad := &types.WikiPage{
				ID: "zz-unverified", TenantID: 1, KnowledgeBaseID: "public-two", Slug: "concept/unverified",
				Title: "Unverified", Content: "UNVERIFIED_STORAGE_INPUT", PageType: "concept",
				Status: "published", Version: 1, SourceRefs: types.StringArray{"phase-b"},
				LastEditSource: types.WikiEditSourcePipeline,
			}
			require.NoError(t, db.Create(bad).Error)
			type epoch struct {
				Generation  int64
				Incarnation string
			}
			readEpoch := func() epoch {
				t.Helper()
				var e epoch
				require.NoError(t, db.Raw("SELECT generation,incarnation FROM wiki_mcp_kb_epochs WHERE knowledge_base_id='public-two'").Scan(&e).Error)
				return e
			}
			before := readEpoch()
			injected := false
			if extra {
				require.NoError(t, db.Callback().Update().After("gorm:update").Register("test:selected_isolation_extra_tick", func(tx *gorm.DB) {
					values, ok := tx.Statement.Dest.(map[string]any)
					slug, _ := values["slug"].(string)
					if !ok || !strings.HasPrefix(slug, "isolated/") || injected {
						return
					}
					injected = true
					clean := tx.Session(&gorm.Session{NewDB: true, Context: tx.Statement.Context, Initialized: true}).Session(&gorm.Session{})
					_ = tx.AddError(clean.Exec("UPDATE wiki_mcp_kb_epochs SET generation=generation+1 WHERE knowledge_base_id='public-two'").Error)
				}))
			}
			work, selection, err := repository.BeginWikiDocumentGeneration(original, repository.NewWikiPageRepository(db), "public-two")
			if extra {
				require.True(t, injected)
				require.ErrorIs(t, err, repository.ErrWikiMCPInputsChanged)
				require.Equal(t, before, readEpoch(), "owned write and unexpected tick both roll back")
			} else {
				require.NoError(t, err)
				require.Equal(t, 1, selection.IsolatedPages)
				after := readEpoch()
				require.Equal(t, before.Generation+1, after.Generation)
				require.Equal(t, before.Incarnation, after.Incarnation)
				for _, page := range []*types.WikiPage{b, c} {
					require.NoError(t, repository.CheckOrdinarySourceSealForTest(work, db, page))
					visible, err := repository.NewWikiPageRepository(db).GetBySlug(work, "public-two", page.Slug)
					require.NoError(t, err)
					require.Equal(t, page.ID, visible.ID)
				}
			}
			var stored types.WikiPage
			require.NoError(t, db.Raw("SELECT * FROM wiki_pages WHERE id=? AND tenant_id=1", bad.ID).Scan(&stored).Error)
			require.Equal(t, bad.Content, stored.Content)
			if extra {
				require.Equal(t, bad.Slug, stored.Slug)
				require.False(t, stored.DeletedAt.Valid)
			} else {
				require.True(t, strings.HasPrefix(stored.Slug, "isolated/"))
				require.True(t, stored.DeletedAt.Valid)
			}
		})
	}
}
