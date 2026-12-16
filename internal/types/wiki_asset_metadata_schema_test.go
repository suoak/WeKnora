package types

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestWikiMetadataAffectedSchemaErrorsAndMissingTable(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db := assetReadFixtureBackend(t, backend)
			// This fixture has no provenance table: that is a conservative
			// missing-seal state, distinct from a failed catalog operation.
			sql, err := WikiAssetMetadataAffectedSQL(db, "p")
			require.NoError(t, err)
			require.Contains(t, sql, "OR (1=1)")
			failure := errors.New("synthetic metadata schema dependency failure")
			require.NoError(t, db.Callback().Row().Before("gorm:row").Register("test:metadata_schema_failure", func(tx *gorm.DB) {
				query := tx.Statement.SQL.String()
				if strings.Contains(query, "to_regclass") || strings.Contains(query, "sqlite_schema") {
					_ = tx.AddError(failure)
				}
			}))
			_, err = WikiAssetMetadataAffectedSQL(db, "p")
			require.ErrorIs(t, err, failure)
			predicate, err := WikiAssetMetadataReadPredicate(db, "p")
			require.NoError(t, err, "construction performs no schema read")
			var count int64
			err = db.Table("wiki_pages p").Where(predicate).Count(&count).Error
			require.ErrorIs(t, err, failure)
			require.NoError(t, db.Callback().Row().Remove("test:metadata_schema_failure"))
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			_, err = WikiAssetMetadataAffectedSQL(db.WithContext(ctx), "p")
			require.ErrorIs(t, err, context.Canceled)
			require.NoError(t, db.Exec("CREATE TABLE wiki_mcp_provenance(page_id TEXT,tenant_id BIGINT,knowledge_base_id TEXT,source_versions TEXT)").Error)
			sql, err = WikiAssetMetadataAffectedSQL(db, "p")
			require.NoError(t, err)
			if backend == "sqlite" {
				require.Contains(t, sql, "FROM wiki_mcp_provenance")
			}
		})
	}
}

func TestWikiMetadataInvalidExecutionContext(t *testing.T) {
	_, err := WikiAssetMetadataAffectedSQL(nil, "p")
	require.Error(t, err)
	_, err = WikiAssetMetadataAffectedSQL(&gorm.DB{}, "p")
	require.Error(t, err)
	statement := &gorm.Statement{}
	wikiMetadataDeferredPredicate{alias: "p"}.Build(statement)
	require.Error(t, statement.Error)
}
