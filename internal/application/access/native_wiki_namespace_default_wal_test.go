package access_test

import (
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestNativeWikiN1WALRevokeRefusesFreshCompletionAndKeepsHealthySibling(t *testing.T) {
	f := n1Real(t, true)
	require.NoError(t, f.db.Exec("PRAGMA journal_mode=WAL").Error)
	writer, err := gorm.Open(sqlite.Open(f.db.Dialector.(*sqlite.Dialector).DSN), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	pool, err := writer.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = pool.Close() })
	h, err := access.NewNativeWikiN1ForTest(f.db, f.ctx, "public-kb", []string{"public-doc"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.Abort(nil) })
	require.NoError(t, h.Check())
	// Real concurrent WAL writer on the same disposable migrated file. This is
	// revocation-state proof only, not a manufactured successful publication.
	require.NoError(t, writer.Exec("INSERT INTO feishu_legacy_resources(id,tenant_id,knowledge_base_id,data_source_id,external_id,knowledge_id,state) VALUES('n1-wal',99,'public-kb','n1-wal-source','n1-wal-file','public-doc','revoked')").Error)
	err = h.Complete()
	require.ErrorIs(t, err, repository.ErrKnowledgeNotFound)
	require.True(t, h.Released())
	require.Zero(t, h.OriginalObservedCount())
	require.Zero(t, h.OriginalVersion())
	// A separate current strict nonlocal round retains the actual per-document
	// policy: unrelated revoked A does not revoke healthy same-KB C.
	healthy := n1RealOnDB(t, false, f.db)
	control, err := healthy.documents.GetKnowledgeByIDOnly(healthy.ctx, "denied-doc")
	require.NoError(t, err)
	require.NotNil(t, control)
	other, err := access.NewNativeWikiN1ForTest(healthy.db, healthy.ctx, "public-kb", []string{"denied-doc"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = other.Abort(nil) })
	require.NoError(t, other.Check())
	require.NoError(t, other.Complete())
}
