package repository

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestAssetIntegrityBindingRequiresExactDocumentOwner(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "binding.db")), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	require.NoError(t, db.Exec(`CREATE TABLE knowledges
(id TEXT PRIMARY KEY,tenant_id BIGINT,knowledge_base_id TEXT,deleted_at TEXT)`).Error)
	require.NoError(t, db.Exec(`CREATE TABLE resource_bindings
(resource_id TEXT,tenant_id BIGINT,owner_type TEXT,owner_id TEXT)`).Error)
	require.NoError(t, db.Exec(`INSERT INTO knowledges VALUES
('doc',7,'kb','2026-12-14'),('other',7,'kb',NULL),('foreign',8,'kb',NULL)`).Error)
	require.NoError(t, db.Exec(`INSERT INTO resource_bindings VALUES
('resource',7,'knowledge','doc'),('attachment',7,'message','doc'),('foreign',8,'knowledge','foreign')`).Error)
	r := &resourceRepository{db: db}
	for _, c := range []struct {
		tenant            uint64
		kb, doc, resource string
		allowed           bool
	}{
		{7, "kb", "doc", "resource", true}, // ownership survives trash; no body permission is conveyed
		{8, "kb", "doc", "resource", false},
		{7, "other-kb", "doc", "resource", false},
		{7, "kb", "other", "resource", false},
		{7, "kb", "doc", "attachment", false},
		{7, "kb", "doc", "foreign", false},
		{0, "kb", "doc", "resource", false},
	} {
		allowed, err := r.CheckKnowledgeResourceBinding(context.Background(), c.tenant, c.kb, c.doc, c.resource)
		require.NoError(t, err)
		require.Equal(t, c.allowed, allowed, c)
	}
	require.NoError(t, db.Exec(`UPDATE resource_bindings SET owner_id='other' WHERE resource_id='resource'`).Error)
	allowed, err := r.CheckKnowledgeResourceBinding(context.Background(), 7, "kb", "doc", "resource")
	require.NoError(t, err)
	require.False(t, allowed)
}
