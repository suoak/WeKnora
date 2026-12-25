package postgres

import (
	"testing"

	"github.com/Tencent/WeKnora/internal/testutil/feishulegacy"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// Executes the shared canonical relation against a disposable PostgreSQL/ParadeDB
// database with the real GORM guard plugins installed. It proves the Raw SQL
// predicate used by BM25, vector, dimension probes and grep matches the asset
// visibility semantics of the assetLifecyclePlugin without changing placeholders.
// The TestWebText prefix keeps it in the mcp-usage real-PostgreSQL CI job.
func TestWebTextPortalAssetVisibilityGuardsPostgres(t *testing.T) {
	dsn := feishulegacy.PrivateDSN(t)
	plain, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	plainPool, err := plain.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = plainPool.Close() })

	for _, statement := range []string{
		`CREATE TABLE tenants(id bigint PRIMARY KEY,status text,deleted_at timestamptz)`,
		`CREATE TABLE knowledge_bases(id text PRIMARY KEY,tenant_id bigint,
is_temporary boolean,deleted_at timestamptz)`,
		`CREATE TABLE knowledges(id text PRIMARY KEY,tenant_id bigint,knowledge_base_id text,
title text,type text,parse_status text,enable_status text,metadata jsonb,deleted_at timestamptz)`,
		`CREATE TABLE chunks(id text PRIMARY KEY,tenant_id bigint,knowledge_id text,knowledge_base_id text,
content text,context_header text,is_enabled boolean,chunk_type text,deleted_at timestamptz)`,
		`CREATE TABLE embeddings(id bigint PRIMARY KEY,source_id text,source_type integer,chunk_id text,
knowledge_id text,knowledge_base_id text,content text)`,
		`CREATE TABLE knowledge_asset_lifecycles(tenant_id bigint,knowledge_id text,state text,version bigint)`,
		`CREATE TABLE feishu_legacy_resources(knowledge_id text,knowledge_base_id text,state text)`,
		`CREATE TABLE data_sources(id text,knowledge_base_id text,legacy_access_state text,deleted_at timestamptz)`,
		`INSERT INTO tenants VALUES(1,'active',NULL)`,
		`INSERT INTO knowledge_bases VALUES('kb',1,false,NULL)`,
		`INSERT INTO knowledges VALUES
 ('live',1,'kb','title','file','completed','enabled','{}',NULL),
 ('revoked-source',1,'kb','title','file','completed','enabled','{"datasource_id":"old-ds"}',NULL),
 ('trashed-lifecycle',1,'kb','title','file','completed','enabled','{}',NULL),
 ('revoked-legacy',1,'kb','title','file','completed','enabled','{}',NULL),
 ('deleted-doc',1,'kb','title','file','completed','enabled','{}',CURRENT_TIMESTAMP)`,
		`INSERT INTO chunks VALUES
 ('chunk-live',1,'live','kb','live text','',true,'text',NULL),
 ('chunk-revoked-source',1,'revoked-source','kb','revoked source text','',true,'text',NULL),
 ('chunk-trashed',1,'trashed-lifecycle','kb','trashed text','',true,'text',NULL),
 ('chunk-revoked-legacy',1,'revoked-legacy','kb','legacy text','',true,'text',NULL),
 ('chunk-deleted',1,'deleted-doc','kb','deleted text','',true,'text',NULL)`,
		`INSERT INTO data_sources VALUES('old-ds','kb','revoked',CURRENT_TIMESTAMP)`,
		`INSERT INTO feishu_legacy_resources VALUES('revoked-legacy','kb','revoked')`,
		`INSERT INTO knowledge_asset_lifecycles VALUES(1,'trashed-lifecycle','trashed',1),(1,'live','active',1)`,
	} {
		require.NoError(t, plain.Exec(statement).Error)
	}
	// Bind the actual source type instead of duplicating the enum value in SQL.
	require.NoError(t, plain.Exec(`INSERT INTO embeddings
 (id,source_id,source_type,chunk_id,knowledge_id,knowledge_base_id,content) VALUES
 (1,'chunk-live',?,'chunk-live','live','kb','live text'),
 (2,'chunk-revoked-source',?,'chunk-revoked-source','revoked-source','kb','revoked source text'),
 (3,'chunk-trashed',?,'chunk-trashed','trashed-lifecycle','kb','trashed text'),
 (4,'chunk-revoked-legacy',?,'chunk-revoked-legacy','revoked-legacy','kb','legacy text'),
 (5,'chunk-deleted',?,'chunk-deleted','deleted-doc','kb','deleted text')`,
		types.ChunkSourceType, types.ChunkSourceType, types.ChunkSourceType,
		types.ChunkSourceType, types.ChunkSourceType).Error)

	ids := func(db *gorm.DB) []string {
		predicate := portalCanonicalPredicate(db, "?", false, false)
		var out []string
		require.NoError(t, db.Table("embeddings").Where(predicate, 1, types.ChunkSourceType).
			Order("embeddings.id").Pluck("knowledge_id", &out).Error)
		return out
	}
	require.Equal(t, []string{"live", "revoked-source", "trashed-lifecycle", "revoked-legacy"},
		ids(plain), "without guards the historical Raw SQL relation keeps all active rows")

	guarded := types.EnableLegacyReadGuards(plain)
	guarded, err = types.EnableAssetLifecycleGuards(guarded)
	require.NoError(t, err)
	require.Equal(t, []string{"live"}, ids(guarded),
		"guarded Portal SQL must exclude revoked source and non-active lifecycle documents")
	relation := portalCanonicalRelationWithSourceTypes(guarded, "?", false, "('file','manual')", false)
	require.Contains(t, relation, "knowledge_asset_lifecycles acl_l")
	require.Contains(t, relation, `data_sources`)
	require.NotContains(t, relation, "$")
}
