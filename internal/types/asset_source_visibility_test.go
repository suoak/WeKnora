package types

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestAssetExplicitSourceRevocationOverridesLocalSnapshotAndFiltersBeforeLimit(t *testing.T) {
	db := assetReadFixture(t)
	require.NoError(t, db.Exec(`CREATE TABLE tenants (id INTEGER PRIMARY KEY,status TEXT,deleted_at DATETIME)`).Error)
	require.NoError(t, db.Exec(`INSERT INTO tenants(id,status) VALUES(1,'active')`).Error)
	require.NoError(t, db.Exec(`CREATE TABLE data_sources
(id TEXT,knowledge_base_id TEXT,type TEXT,legacy_access_state TEXT)`).Error)
	require.NoError(t, db.Exec(`CREATE TABLE feishu_legacy_resources
(knowledge_id TEXT,knowledge_base_id TEXT,state TEXT)`).Error)
	require.NoError(t, db.Exec("INSERT INTO data_sources VALUES('source','kb','gitlab','active')").Error)
	require.NoError(t, db.Exec(`UPDATE knowledges SET metadata='{"datasource_id":"source"}' WHERE id='trash'`).Error)
	db = EnableLegacyReadGuards(db)
	ctx := WithLocalSourceContentRead(WithAssetReadScope(context.Background()))
	require.NoError(t, CheckAssetDocumentRead(db.WithContext(ctx), "trash", "kb"))
	require.NoError(t, db.Exec("UPDATE data_sources SET legacy_access_state='revoked'").Error)
	require.Error(t, CheckAssetObservedVersions(db.WithContext(ctx)), "cached output cannot outlive source revocation")
	fresh := db.WithContext(WithLocalSourceContentRead(WithAssetReadScope(context.Background())))
	var row Knowledge
	require.ErrorIs(t, fresh.First(&row, "id='trash'").Error, gorm.ErrRecordNotFound)
	var visible []struct{ ID string }
	require.NoError(t, fresh.Table("knowledges AS k").Select("k.id").Order("k.id DESC").Limit(1).Scan(&visible).Error)
	require.Len(t, visible, 1)
	require.Equal(t, "live", visible[0].ID, "other knowledge in the same KB remains retrievable")
	require.NoError(t, db.Exec("UPDATE data_sources SET legacy_access_state='hold'").Error)
	require.NoError(t, fresh.First(&row, "id='trash'").Error,
		"temporary connector failure does not become permanent revocation")
}
