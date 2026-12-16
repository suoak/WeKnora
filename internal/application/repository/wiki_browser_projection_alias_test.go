package repository

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// No network/schema or serving-proof fixture: this isolates the actual GORM
// wrapper/primary-key qualification boundary missed by raw factory SQL tests.
// The genuine guarded PostgreSQL lifecycle remains a separate required gate.
func TestWikiMetadataBrowserProjectionGORMOuterAlias(t *testing.T) {
	db, err := gorm.Open(postgres.Open("host=127.0.0.1 port=1 user=unused dbname=unused sslmode=disable"),
		&gorm.Config{DisableAutomaticPing: true, DryRun: true})
	require.NoError(t, err)
	web := types.WithPrincipal(types.WithCaller(context.Background(), types.Caller{
		TenantID: 1, UserID: "reader", Role: types.TenantRoleViewer,
	}), types.Principal{Type: types.PrincipalWebUser, ID: "reader"})
	for _, operation := range []string{"first", "count", "list"} {
		t.Run(operation, func(t *testing.T) {
			query := wikiBrowserPageDB(web, db).Model(&types.WikiPage{}).Where("knowledge_base_id=?", "kb")
			require.Equal(t, "wiki_pages", query.Statement.Table)
			require.Equal(t, types.WikiCanonicalPublishedRowsSQL(), query.Statement.TableExpr.SQL)
			require.Equal(t, []any{uint64(1)}, query.Statement.TableExpr.Vars, "retain exact tenant-bound FROM expression")
			var result *gorm.DB
			switch operation {
			case "first":
				result = query.Where("slug=?", "concept/current").First(&types.WikiPage{})
			case "count":
				var count int64
				result = query.Count(&count)
			case "list":
				var pages []*types.WikiPage
				result = query.Order("title").Limit(20).Find(&pages)
			}
			require.NoError(t, result.Error)
			sql := result.Statement.SQL.String()
			require.NotContains(t, sql, `"selected_row".`)
			require.Contains(t, sql, ") AS wiki_pages")
			if operation == "first" {
				require.Contains(t, sql, `ORDER BY "wiki_pages"."id"`)
			}
			require.Equal(t, uint64(1), result.Statement.Vars[0])
		})
	}
}
