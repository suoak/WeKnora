package repository

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type webConfigUsers struct{}

func (webConfigUsers) GetUserByID(_ context.Context, id string) (*types.User, error) {
	return &types.User{ID: id, IsActive: true}, nil
}

func TestWebRetrievalConfigUsesExactPolicyStoreAndAllowlistedProjection(t *testing.T) {
	for _, change := range []string{
		"valid", "keyed", "foreign_store", "empty_grant", "model_during_read", "store_during_read",
	} {
		t.Run(change, func(t *testing.T) {
			f := newEnterpriseFixture(t)
			for _, ddl := range []string{
				"CREATE TABLE feishu_private_kbs(kb_id text PRIMARY KEY,owner_id text NOT NULL)",
				"ALTER TABLE knowledge_bases ADD COLUMN name text NOT NULL DEFAULT 'safe-name'",
				"ALTER TABLE knowledge_bases ADD COLUMN embedding_model_id text NOT NULL DEFAULT 'model'",
				"ALTER TABLE knowledge_bases ADD COLUMN indexing_strategy text",
				"ALTER TABLE knowledge_bases ADD COLUMN vector_store_id text",
				"ALTER TABLE knowledge_bases ADD COLUMN generated_profile text NOT NULL DEFAULT 'PRIVATE_PROFILE'",
				"ALTER TABLE tenants ADD COLUMN name text NOT NULL DEFAULT 'workspace'",
			} {
				require.NoError(t, f.db.Exec(ddl).Error)
			}
			resolver := &access.WebPortalPublicResolver{
				Enabled: true, Directory: f.repo, Store: f.repo,
				Users: webConfigUsers{}, Employees: f.employees,
			}
			ctx := types.WithExecutionTenant(enterpriseWebContext("A"), 1)
			grant, err := resolver.ResolveKnowledgeBase(ctx, "public-kb")
			require.NoError(t, err)
			target := grant.TextTarget()
			store := f.repo
			switch change {
			case "keyed":
				ctx = types.WithTenantAPIKeyScope(ctx, types.TenantAPIKeyScope{KeyID: 1})
			case "foreign_store":
				store = NewEnterpriseAccessRepository(f.db)
			case "empty_grant":
				target = &access.WebTextTarget{}
			}
			seen := false
			require.NoError(
				t,
				f.db.Callback().Query().After("gorm:query").Register("web_config_projection", func(tx *gorm.DB) {
					if tx.Statement.Schema == nil ||
						tx.Statement.Schema.ModelType != reflect.TypeFor[WebRetrievalConfig]() {
						return
					}
					sql := strings.ToLower(tx.Statement.SQL.String())
					require.NotContains(t, sql, "generated_profile")
					require.NotContains(t, sql, "description")
					if seen {
						return
					}
					seen = true
					if change == "model_during_read" {
						require.NoError(
							t,
							f.db.Exec(
								"UPDATE knowledge_bases SET embedding_model_id='changed' WHERE id='public-kb'",
							).Error,
						)
					}
					if change == "store_during_read" {
						require.NoError(
							t,
							f.db.Exec(
								"UPDATE knowledge_bases SET vector_store_id='changed' WHERE id='public-kb'",
							).Error,
						)
					}
				}),
			)
			row, err := store.LoadWebRetrievalConfig(ctx, target)
			if change != "valid" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "model", row.EmbeddingModelID)
			data, err := json.Marshal(row)
			require.NoError(t, err)
			require.NotContains(t, string(data), "PRIVATE_PROFILE")
		})
	}
}
