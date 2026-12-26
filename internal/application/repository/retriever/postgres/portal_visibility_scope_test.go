package postgres

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// portalVisibilityFixture builds the minimal canonical/policy/lifecycle schema
// on an isolated SQLite file. SQLite is only used to execute the shared
// relation WHERE clause; PostgreSQL execution is covered separately.
func portalVisibilityFixture(t *testing.T, guards bool) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "portal-visibility.db")), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	for _, statement := range []string{
		`CREATE TABLE tenants(id integer PRIMARY KEY,status text,deleted_at datetime)`,
		`CREATE TABLE knowledge_bases(id text PRIMARY KEY,tenant_id integer,is_temporary boolean,deleted_at datetime)`,
		`CREATE TABLE knowledges(id text PRIMARY KEY,tenant_id integer,knowledge_base_id text,
title text,type text,parse_status text,enable_status text,metadata text,channel text,deleted_at datetime)`,
		`CREATE TABLE chunks(id text PRIMARY KEY,tenant_id integer,knowledge_id text,knowledge_base_id text,
content text,context_header text,is_enabled boolean,chunk_type text,deleted_at datetime)`,
		`CREATE TABLE knowledge_asset_lifecycles(tenant_id integer,knowledge_id text,state text,version integer)`,
		`CREATE TABLE feishu_legacy_resources(knowledge_id text,knowledge_base_id text,state text)`,
		`CREATE TABLE data_sources(id text,knowledge_base_id text,legacy_access_state text)`,
		`INSERT INTO tenants VALUES(1,'active',NULL)`,
		`INSERT INTO knowledge_bases VALUES('kb',1,false,NULL)`,
		`INSERT INTO knowledges VALUES
 ('live',1,'kb','live','file','completed','enabled','{}','web',NULL),
 ('revoked-source',1,'kb','revoked','file','completed','enabled','{"datasource_id":"old-ds"}','web',NULL),
 ('trashed-lifecycle',1,'kb','trashed','file','completed','enabled','{}','web',NULL),
 ('revoked-legacy',1,'kb','legacy','file','completed','enabled','{}','web',NULL)`,
		`INSERT INTO chunks VALUES
 ('live-chunk',1,'live','kb','live text','',true,'text',NULL),
 ('revoked-source-chunk',1,'revoked-source','kb','revoked text','',true,'text',NULL),
 ('trashed-lifecycle-chunk',1,'trashed-lifecycle','kb','trashed text','',true,'text',NULL),
 ('revoked-legacy-chunk',1,'revoked-legacy','kb','legacy text','',true,'text',NULL)`,
		`INSERT INTO data_sources VALUES('old-ds','kb','revoked')`,
		`INSERT INTO feishu_legacy_resources VALUES('revoked-legacy','kb','revoked')`,
		`INSERT INTO knowledge_asset_lifecycles VALUES(1,'trashed-lifecycle','trashed',1)`,
		`INSERT INTO knowledge_asset_lifecycles VALUES(1,'live','active',1)`,
	} {
		require.NoError(t, db.Exec(statement).Error)
	}
	if guards {
		db = types.EnableLegacyReadGuards(db)
		guarded, err := types.EnableAssetLifecycleGuards(db)
		require.NoError(t, err)
		db = guarded
	}
	return db
}

func portalVisibilityIDs(t *testing.T, db *gorm.DB) []string {
	t.Helper()
	relation := portalCanonicalRelationWithSourceTypes(db, "?", false, "('file','manual')", false)
	var ids []string
	require.NoError(t, db.Raw("SELECT DISTINCT acl_k.id "+relation+" ORDER BY acl_k.id", 1).Scan(&ids).Error)
	return ids
}

// With guards disabled (partial test schemas), the historical relation is
// preserved byte for byte and still admits every enabled canonical document.
func TestPortalCanonicalRelationWithoutGuardsIsUnchanged(t *testing.T) {
	db := portalVisibilityFixture(t, false)
	require.Equal(t, []string{"live", "revoked-legacy", "revoked-source", "trashed-lifecycle"},
		portalVisibilityIDs(t, db))
	relation := portalCanonicalRelationWithSourceTypes(db, "?", false, "('file','manual')", false)
	require.NotContains(t, relation, "knowledge_asset_lifecycles")
	require.NotContains(t, relation, "feishu_legacy_resources")
	require.NotContains(t, relation, "data_sources")
}

// The PostgreSQL Raw SQL relation must apply the same asset lifecycle and
// explicit source-visibility guards as the GORM assetLifecyclePlugin. Hidden
// documents stay outside the canonical relation before BM25 or vector rank.
func TestPortalCanonicalRelationAppliesAssetVisibilityGuards(t *testing.T) {
	db := portalVisibilityFixture(t, true)
	require.Equal(t, []string{"live"}, portalVisibilityIDs(t, db))
	var gormVisible []string
	require.NoError(t, db.Table("knowledges AS acl_k").Where(
		"acl_k.tenant_id=? AND acl_k.parse_status='completed' AND acl_k.enable_status='enabled'", 1,
	).Order("acl_k.id").Pluck("acl_k.id", &gormVisible).Error)
	require.Equal(t, gormVisible, portalVisibilityIDs(t, db),
		"raw SQL guards must match the GORM assetLifecyclePlugin exactly")
	relation := portalCanonicalRelationWithSourceTypes(db, "?", false, "('file','manual')", false)
	require.Contains(t, relation, "knowledge_asset_lifecycles acl_l")
	require.Contains(t, relation, "acl_l.state<>'active'")
	require.Contains(t, relation, "feishu_legacy_resources")
	require.Contains(t, relation, "legacy_access_state='revoked'")
	require.NotContains(t, relation, "acl_k.knowledge_id=acl_k.knowledge_id")
	// The lifecycle/source guards add no bind placeholders. The tenant remains
	// the only placeholder in the relation, so outer $N numbering is unchanged.
	require.Equal(t, 1, strings.Count(relation, "?"))
	require.NotContains(t, relation, "$1")
}

// Guard fragments are reusable across every portal canonical predicate,
// including dimension probes, without shifting any positional placeholders.
func TestPortalReadPredicatesKeepPlaceholderNumberingWithGuards(t *testing.T) {
	db := portalVisibilityFixture(t, true)
	predicate := portalReadCanonicalPredicate(t.Context(), db, "$3", false, true)
	require.Contains(t, predicate, "knowledge_asset_lifecycles acl_l")
	require.Contains(t, predicate, "legacy_access_state='revoked'")
	require.Contains(t, predicate, "AND embeddings.source_type=$4")

	dimension := portalReadDimensionCanonicalPredicate(t.Context(), db, "$3", false, true)
	require.True(t, strings.HasSuffix(dimension, " OFFSET 0)"))
	require.Contains(t, dimension, "knowledge_asset_lifecycles acl_l")

	// Vector SQL binds $1..$9 only; guards must not introduce a new parameter.
	sql := portalReadVectorSQL(t.Context(), db, 3, "$3", "", "WHERE true", false, true, 7, 8, 9)
	require.Contains(t, sql, "knowledge_asset_lifecycles acl_l")
	require.NotContains(t, sql, "$10")
	require.Contains(t, sql, "AND embeddings.source_type=$4")

	// Without guard plugins the output matches the historical SQL exactly.
	plain := portalVisibilityFixture(t, false)
	guard := portalAssetVisibilityGuards(db)
	require.NotEmpty(t, guard)
	require.Equal(t,
		portalReadCanonicalPredicate(t.Context(), plain, "$3", false, true),
		strings.Replace(predicate, guard, "", 1))
}
