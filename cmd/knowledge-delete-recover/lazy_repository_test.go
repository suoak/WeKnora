package main

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestRecoveryLazyConstructorConcurrent(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.ToSlash(filepath.Join(t.TempDir(), "recovery.db"))+"?_journal_mode=WAL"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.Exec("CREATE TABLE knowledges (id TEXT PRIMARY KEY,tenant_id BIGINT,knowledge_base_id TEXT,deleted_at DATETIME); INSERT INTO knowledges (id,tenant_id,knowledge_base_id) VALUES ('doc-1',1,'kb-1')").Error)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(8)
	t.Cleanup(func() { _ = pool.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stop := make(chan struct{})
	failures := make(chan error, 8)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				case <-ctx.Done():
					failures <- ctx.Err()
					return
				default:
					var one int
					if err := db.WithContext(ctx).Raw("SELECT 1").Scan(&one).Error; err != nil {
						failures <- err
						return
					}
				}
			}
		}()
	}
	rollback := errors.New("preview rollback")
	for i := 0; i < 20; i++ {
		err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			before := tx.Statement.ConnPool
			row, err := repository.NewKnowledgeRepository(tx).GetKnowledgeByID(ctx, 1, "doc-1")
			if err != nil {
				return err
			}
			if row.ID != "doc-1" || tx.Statement.ConnPool != before {
				return errors.New("recovery transaction identity changed")
			}
			return rollback
		})
		if !errors.Is(err, rollback) {
			if err == nil {
				err = errors.New("preview transaction unexpectedly committed")
			}
			failures <- err
			break
		}
	}
	close(stop)
	wg.Wait()
	close(failures)
	for err := range failures {
		require.NoError(t, err)
	}
	require.Nil(t, db.Callback().Query().Get("wiki:source_guard_transaction"), "CLI transaction constructors must not register on an active root")
}
