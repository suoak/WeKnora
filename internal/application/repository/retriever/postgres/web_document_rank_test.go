package postgres

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// SQL execution checks the shared relational policy predicate. This does not
// replace the mandatory actual PostgreSQL ranking/native integration fixture.
func TestWebRankSubjectSQLFailClosedBeforeLimit(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "policy.sqlite")), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	for _, ddl := range []string{
		`CREATE TABLE embeddings(knowledge_id text)`,
		`INSERT INTO embeddings VALUES('doc')`,
		`CREATE TABLE knowledge_access_policies(knowledge_id text,state text,policy text,content_class text,
source_acl_state text,revision integer,resource_version text)`,
		`CREATE TABLE document_subject_grants(knowledge_id text,user_id text,operation text,state text,
revision integer,resource_version text)`,
	} {
		require.NoError(t, db.Exec(ddl).Error)
	}
	count := func() int64 {
		var n int64
		require.NoError(t, db.Table("embeddings").Where(webRankSubjectPredicate, "reader", "reader").Count(&n).Error)
		return n
	}
	require.EqualValues(t, 1, count())
	require.NoError(t, db.Exec(`INSERT INTO knowledge_access_policies
VALUES('doc','approved','inherit','ordinary','local',1,'version')`).Error)
	require.EqualValues(t, 1, count())
	for _, mutation := range []string{
		"state='pending_review'", "policy='future_policy'", "source_acl_state='future_acl'", "state=NULL",
	} {
		require.NoError(t, db.Exec("UPDATE knowledge_access_policies SET "+mutation).Error)
		require.Zero(t, count())
		require.NoError(t, db.Exec(`UPDATE knowledge_access_policies
SET state='approved',policy='inherit',source_acl_state='local'`).Error)
	}
	require.NoError(t, db.Exec("UPDATE knowledge_access_policies SET policy='restricted'").Error)
	require.Zero(t, count())
	require.NoError(t, db.Exec(`INSERT INTO document_subject_grants
VALUES('doc','reader','read','approved',1,'version')`).Error)
	require.Zero(t, count())
	require.NoError(t, db.Exec(`INSERT INTO document_subject_grants
VALUES('doc','reader','search','approved',1,'version')`).Error)
	require.EqualValues(t, 1, count())
	require.NoError(
		t,
		db.Exec("UPDATE document_subject_grants SET resource_version='old' WHERE operation='search'").Error,
	)
	require.Zero(t, count())
}
