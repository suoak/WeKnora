package postgres

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/testutil/feishulegacy"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestWebTextDefaultCanonicalProfileDoesNotAdmitURLs(t *testing.T) {
	for _, public := range []bool{false, true} {
		for _, defaults := range []bool{false, true} {
			original := portalCanonicalPredicate(nil, "?", public, defaults)
			require.NotContains(t, original, "'url'")
			require.NotContains(t, original, "'file_url'")
			require.Equal(t, original, portalReadCanonicalPredicate(context.Background(), nil, "?", public, defaults))
			require.Equal(t, portalDimensionCanonicalPredicate(nil, "?", public, defaults),
				portalReadDimensionCanonicalPredicate(context.Background(), nil, "?", public, defaults))
			require.Equal(t, portalVectorSQL(nil, 3, "$3", "", "WHERE true", public, defaults, 7, 8, 9),
				portalReadVectorSQL(context.Background(), nil, 3, "$3", "", "WHERE true", public, defaults, 7, 8, 9))
		}
	}
}

func TestWebTextDefaultCanonicalURLExclusionPostgres(t *testing.T) {
	db, err := gorm.Open(postgres.Open(feishulegacy.PrivateDSN(t)), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	for _, ddl := range []string{
		`CREATE TABLE tenants(id bigint PRIMARY KEY,status text,deleted_at timestamp)`,
		`CREATE TABLE knowledge_bases(id text PRIMARY KEY,tenant_id bigint,is_temporary bool,deleted_at timestamp)`,
		`CREATE TABLE knowledges(id text PRIMARY KEY,tenant_id bigint,knowledge_base_id text,title text,
type text,parse_status text,enable_status text,deleted_at timestamp)`,
		`CREATE TABLE chunks(id text PRIMARY KEY,tenant_id bigint,knowledge_id text,knowledge_base_id text,
content text,context_header text,is_enabled bool,chunk_type text,deleted_at timestamp)`,
		`CREATE TABLE embeddings(id bigint PRIMARY KEY,source_id text,source_type int,chunk_id text,
knowledge_id text,knowledge_base_id text,content text)`,
		`INSERT INTO tenants VALUES(1,'active',NULL)`,
		`INSERT INTO knowledge_bases VALUES('kb',1,false,NULL)`,
		`INSERT INTO knowledges VALUES('doc',1,'kb','original','url','completed','enabled',NULL)`,
		`INSERT INTO chunks VALUES('chunk',1,'doc','kb','persisted original','',true,'text',NULL)`,
	} {
		require.NoError(t, db.Exec(ddl).Error)
	}
	require.NoError(t, db.Exec(`INSERT INTO embeddings VALUES(1,'chunk',?,'chunk','doc','kb','persisted original')`,
		types.ChunkSourceType).Error)
	for _, kind := range []string{"url", "file_url", "file", "manual"} {
		require.NoError(t, db.Exec("UPDATE knowledges SET type=?", kind).Error)
		var count int64
		require.NoError(t, db.Table("embeddings").Where(portalCanonicalPredicate(db, "?", false, false),
			1, types.ChunkSourceType).Count(&count).Error)
		if kind == "file" || kind == "manual" {
			require.EqualValues(t, 1, count)
		} else {
			require.Zero(t, count)
		}
	}
}
