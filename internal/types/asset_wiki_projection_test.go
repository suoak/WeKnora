package types

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/journal"
	"github.com/stretchr/testify/require"
)

func TestAssetWikiExplicitProjectionPredicateKeepsCallbackVisibility(t *testing.T) {
	for _, dialect := range []string{"sqlite", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			db := assetReadFixtureBackend(t, dialect)
			require.NoError(t, db.Create(&journal.Record{
				TenantID: 1, KnowledgeID: "trash", State: assetlifecycle.Trashed, Version: 1,
			}).Error)
			for _, p := range []*WikiPage{
				{ID: "healthy", Slug: "concept/healthy", SourceRefs: StringArray{"live"}},
				{ID: "held", Slug: "concept/held", SourceRefs: StringArray{"live"}},
				{ID: "inactive", Slug: "concept/inactive", SourceRefs: StringArray{"trash"}},
				{ID: "manual", Slug: "concept/manual", SourceRefs: StringArray{}},
			} {
				p.TenantID, p.KnowledgeBaseID, p.Version = 1, "kb", 1
				require.NoError(t, db.Create(p).Error)
			}
			require.NoError(t, db.Exec(`INSERT INTO knowledge_asset_wiki_holds
   (tenant_id,page_id,trash_record_id,knowledge_id,page_version) VALUES(1,'held','own-trash','live',1)`).Error)
			var ordinary []string
			require.NoError(t, db.Table("wiki_pages").Select("id").Order("id").Scan(&ordinary).Error)
			require.Equal(t, []string{"healthy", "manual"}, ordinary)
			for _, alias := range []string{"projected", "__kh0r", "mixedCase"} {
				tableAlias := `"` + alias + `"`
				visible, err := WikiPageReadPredicate(db, alias)
				require.NoError(t, err)
				// The general parser must continue to reject parameterized subqueries.
				projected := db.Table("(SELECT * FROM wiki_pages WHERE tenant_id=?) AS "+tableAlias, 1)
				base, _ := resourceQueryIdentity(projected)
				require.Empty(t, base)
				var count int64
				require.NoError(t, projected.Where(visible).Count(&count).Error)
				require.EqualValues(t, 2, count)
				var ids []string
				require.NoError(t, db.Table("(SELECT * FROM wiki_pages WHERE tenant_id=?) AS "+tableAlias, 1).
					Where(visible).Select(tableAlias+".id").Order(tableAlias+".id").Limit(1).Scan(&ids).Error)
				require.Equal(t, []string{"healthy"}, ids, "filter before LIMIT, not after hydration")
			}
			for _, alias := range []string{"", "wiki_pages.id", "p;DROP TABLE wiki_pages", "p q", "\"p\""} {
				_, err := WikiPageReadPredicate(db, alias)
				require.Error(t, err, "only a plain server-owned alias is accepted")
			}
			cancelled, cancel := context.WithCancel(context.Background())
			cancel()
			visible, err := WikiPageReadPredicate(db.WithContext(cancelled), "p")
			require.NoError(t, err)
			var count int64
			err = db.WithContext(cancelled).Table("(SELECT * FROM wiki_pages) AS p").Where(visible).Count(&count).Error
			require.ErrorIs(t, err, context.Canceled)
		})
	}
}
