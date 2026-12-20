package repository

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/testutil/syncdb"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type ordinaryParentLockProbeKey struct{}

func TestAssetOrdinaryWriterLocksKBBeforeDocumentAgainstTrash(t *testing.T) {
	db := syncdb.Open(t, "postgres")
	for _, statement := range []string{
		`CREATE TABLE knowledge_bases(id text PRIMARY KEY,tenant_id bigint,deleted_at timestamptz)`,
		`CREATE TABLE knowledges(id text PRIMARY KEY,tenant_id bigint,knowledge_base_id text,
channel text,type text,file_path text,parse_status text,metadata text,deleted_at timestamptz)`,
		`CREATE TABLE knowledge_asset_lifecycles(tenant_id bigint,knowledge_id text,state text,version bigint)`,
		`CREATE TABLE knowledge_processing_spans(knowledge_id text,attempt integer)`,
		`CREATE TABLE feishu_legacy_resources(knowledge_id text)`,
		`CREATE TABLE feishu_personal_resources(logical_knowledge_id text)`,
		`CREATE TABLE feishu_private_kbs(kb_id text)`,
		`INSERT INTO knowledge_bases(id,tenant_id) VALUES('kb',1)`,
		`INSERT INTO knowledges VALUES('a',1,'kb','web','file','synthetic.docx','processing','{}',NULL)`,
		`INSERT INTO knowledge_processing_spans VALUES('a',1)`,
	} {
		require.NoError(t, db.Exec(statement).Error)
	}
	db, err := types.EnableAssetLifecycleGuards(db)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(types.WithExecutionTenant(context.Background(), 1), 5*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, ordinaryParentLockProbeKey{}, true)
	parentAttempted := make(chan struct{})
	var once sync.Once
	require.NoError(t, db.Callback().Row().Before("gorm:row").Register("asset_parent_lock_probe", func(tx *gorm.DB) {
		if tx.Statement.Context.Value(ordinaryParentLockProbeKey{}) == true &&
			strings.Contains(tx.Statement.SQL.String(), "FROM knowledge_bases") &&
			strings.Contains(tx.Statement.SQL.String(), "FOR UPDATE") {
			once.Do(func() { close(parentAttempted) })
		}
	}))
	t.Cleanup(func() { _ = db.Callback().Row().Remove("asset_parent_lock_probe") })
	// This is the real Trash parent lock order: KB first, then document.
	trash := db.Begin()
	require.NoError(t, trash.Error)
	require.NoError(t, trash.Exec("SELECT id FROM knowledge_bases WHERE id='kb' FOR UPDATE").Error)
	done := make(chan error, 1)
	go func() {
		done <- db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			_, _, err := ordinaryKnowledge(tx, 1, "a", 1)
			return err
		})
	}()
	t.Cleanup(func() {
		cancel()
		_ = trash.Rollback().Error
		select {
		case <-done:
		case <-time.After(6 * time.Second):
			t.Error("ordinary writer did not stop after cancellation")
		}
	})
	select {
	case <-parentAttempted:
	case err := <-done:
		done <- err
		t.Fatalf("ordinary writer returned before the parent lock: %v", err)
	case <-ctx.Done():
		t.Fatal("ordinary writer did not attempt the KB before acquiring the document")
	}
	// No document lock may already be held while the writer waits for this KB.
	require.NoError(t, trash.Exec("SELECT id FROM knowledges WHERE id='a' FOR UPDATE NOWAIT").Error)
	require.NoError(t, trash.Commit().Error)
	select {
	case err := <-done:
		require.NoError(t, err)
		// Leave one terminal result for cleanup's bounded join.
		done <- nil
	case <-ctx.Done():
		t.Fatal("ordinary and lifecycle parent locks did not complete")
	}
}
