package repository

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func p1NestedTransactions(t *testing.T, open func(*testing.T, int) (*gorm.DB, []context.Context, []WikiFailedOpSettlement)) {
	t.Helper()
	db, contexts, requests := open(t, 1)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(2)
	require.NoError(t, db.Exec("CREATE TABLE source_guard_p1_probe (id INTEGER)").Error)
	req := requests[0]
	denied := errors.New("outer source denied")
	innerRollback := errors.New("inner rollback")
	var queryErr error
	var unchanged bool
	req.SourceGuard = func(c context.Context) error {
		err := db.WithContext(c).Transaction(func(inner *gorm.DB) error {
			// This independent transaction's marker must be rolled back on its own
			// connection, regardless of the outer read-only guard rejecting its read.
			if err := inner.WithContext(context.Background()).Exec("INSERT INTO source_guard_p1_probe (id) VALUES (1)").Error; err != nil {
				return err
			}
			original := inner.Statement.ConnPool
			var n int64
			q := inner.WithContext(c).Table("knowledges").Count(&n)
			queryErr = q.Error
			unchanged = sameWikiSourceGuardPool(original, q.Statement.ConnPool)
			return innerRollback
		})
		if !errors.Is(err, innerRollback) {
			return err
		}
		return denied
	}
	ctx, cancel := context.WithTimeout(contexts[0], 3*time.Second)
	defer cancel()
	require.ErrorIs(t, runFailed(db, ctx, req), denied)
	require.ErrorIs(t, queryErr, ErrWikiCheckpointUnavailable, "an independent inner transaction must be rejected")
	require.True(t, unchanged, "existing inner transaction connection was overwritten")
	var n int64
	require.NoError(t, db.Table("source_guard_p1_probe").Count(&n).Error)
	require.Zero(t, n)
	assertFailedRows(t, db, req, 1, 1, 0)
	assertSettlementKnowledge(t, db, 1, "finalizing")
	var row types.TaskPendingOp
	require.NoError(t, db.First(&row, req.OpID).Error)
	require.Equal(t, 5, row.FailCount)
}

func TestFailedWikiSourceGuardP1NestedTransactions(t *testing.T) {
	p1NestedTransactions(t, sourceGuardPoolFixture)
}
func TestFailedWikiSourceGuardP1PostgresNestedTransactions(t *testing.T) {
	p1NestedTransactions(t, func(t *testing.T, n int) (*gorm.DB, []context.Context, []WikiFailedOpSettlement) {
		return sourceGuardPoolFixtureOnDB(t, failedPostgresDB(t), n)
	})
}

func p1LazyConstructorsConcurrent(t *testing.T, initialized bool) {
	// Deliberately no startup initialization: constructors must not mutate a
	// registry already being used by other requests, even on first construction.
	db, err := gorm.Open(sqlite.Open(filepath.ToSlash(filepath.Join(t.TempDir(), "lazy.db"))+"?_journal_mode=WAL&_busy_timeout=1000"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.Exec(taskPendingOpsTestDDL).Error)
	require.NoError(t, db.Exec(knowledgeFinalizingTestDDL).Error)
	require.NoError(t, db.Exec("INSERT INTO knowledges (id,tenant_id,knowledge_base_id,parse_status,pending_subtasks_count) VALUES ('doc-1',1,'kb-1','finalizing',1)").Error)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(8)
	t.Cleanup(func() { _ = pool.Close() })
	if initialized {
		require.NoError(t, InitializeWikiSourceGuardTransactions(db))
	} else {
		require.Nil(t, db.Callback().Query().Get(wikiSourceGuardCallback))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := make(chan struct{})
	stop := make(chan struct{})
	failures := make(chan error, 64)
	var readers sync.WaitGroup
	for i := 0; i < 4; i++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			<-start
			for {
				select {
				case <-stop:
					return
				case <-ctx.Done():
					failures <- ctx.Err()
					return
				default:
					var one int
					err := db.WithContext(ctx).Raw("SELECT 1").Scan(&one).Error
					if err != nil {
						failures <- err
						return
					}
				}
			}
		}()
	}
	close(start)
	for i := 0; i < 20; i++ {
		if initialized {
			require.NoError(t, InitializeWikiSourceGuardTransactions(db))
		}
		// recover_pending_wiki_tasks.go:36 constructor pattern.
		_, err := NewTaskPendingOpsRepository(db).PeekBatch(ctx, types.TypeWikiIngest, types.TaskScopeKnowledgeBase, "kb-1", 1)
		if err != nil {
			failures <- err
			break
		}
		// knowledge-delete-recover/main.go:64 constructor inside an existing tx.
		err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			_, err := NewKnowledgeRepository(tx).GetKnowledgeByID(ctx, 1, "doc-1")
			return err
		})
		if err != nil {
			failures <- err
			break
		}
	}
	close(stop)
	readers.Wait()
	close(failures)
	for err := range failures {
		require.NoError(t, err)
	}
	if initialized {
		require.NotNil(t, db.Callback().Query().Get(wikiSourceGuardCallback))
	} else {
		require.Nil(t, db.Callback().Query().Get(wikiSourceGuardCallback), "lazy constructors registered callbacks on an active shared DB")
	}
}

func TestFailedWikiSourceGuardP1LazyConstructorsConcurrent(t *testing.T) {
	t.Run("uninitialized", func(t *testing.T) { p1LazyConstructorsConcurrent(t, false) })
	t.Run("startup_initialized", func(t *testing.T) { p1LazyConstructorsConcurrent(t, true) })
}

func TestFailedWikiSourceGuardP1BoundChildrenAndSavepoint(t *testing.T) {
	db, contexts, requests := sourceGuardPoolFixture(t, 1)
	req := requests[0]
	denied := errors.New("guard rejected after child reads")
	childCalled := false
	req.SourceGuard = func(c context.Context) error {
		var count int64
		first := db.WithContext(c).Table("knowledges").Count(&count)
		if first.Error != nil {
			return first.Error
		}
		original := first.Statement.ConnPool
		second := first.Session(&gorm.Session{NewDB: true}).WithContext(c).Table("knowledges").Count(&count)
		if second.Error != nil {
			return second.Error
		}
		if !sameWikiSourceGuardPool(original, second.Statement.ConnPool) {
			return errors.New("bound child connection changed")
		}
		err := second.Transaction(func(inner *gorm.DB) error { childCalled = true; return nil })
		if !errors.Is(err, ErrWikiCheckpointUnavailable) {
			return err
		}
		return denied
	}
	ctx, cancel := context.WithTimeout(contexts[0], 3*time.Second)
	defer cancel()
	require.ErrorIs(t, runFailed(db, ctx, req), denied)
	require.False(t, childCalled, "read-only guard cannot start a savepoint")
	assertFailedRows(t, db, req, 1, 1, 0)
	assertSettlementKnowledge(t, db, 1, "finalizing")
}

type p1WrappedPool struct{ gorm.ConnPool }

func TestFailedWikiSourceGuardP1UnknownPoolNotOverwritten(t *testing.T) {
	db, contexts, requests := sourceGuardPoolFixture(t, 1)
	req := requests[0]
	denied := errors.New("unknown pool refused")
	req.SourceGuard = func(c context.Context) error {
		frame := db.WithContext(c)
		wrapped := &p1WrappedPool{ConnPool: frame.Statement.ConnPool}
		frame.Statement.ConnPool = wrapped
		var count int64
		q := frame.Table("knowledges").Count(&count)
		if !sameWikiSourceGuardPool(q.Statement.ConnPool, wrapped) {
			return errors.New("unknown pool was overwritten")
		}
		if !errors.Is(q.Error, ErrWikiCheckpointUnavailable) {
			return errors.New("unknown pool was used")
		}
		return denied
	}
	require.ErrorIs(t, runFailed(db, contexts[0], req), denied)
	assertFailedRows(t, db, req, 1, 1, 0)
}

func TestFailedWikiSourceGuardP1InitializationBoundary(t *testing.T) {
	db := setupTaskQueueTestDB(t)
	pending := NewTaskPendingOpsRepository(db)
	require.ErrorIs(t, wikiSourceGuardInitializationError(db), ErrWikiCheckpointUnavailable)
	rollback := errors.New("uninitialized transaction rolled back")
	err := db.Transaction(func(tx *gorm.DB) error {
		require.ErrorIs(t, InitializeWikiSourceGuardTransactions(tx), ErrWikiCheckpointUnavailable)
		_ = NewKnowledgeRepository(tx)
		return rollback
	})
	require.ErrorIs(t, err, rollback)
	require.Nil(t, db.Callback().Query().Get(wikiSourceGuardCallback))
	ctx, req := failedFixture(t, db) // Explicit fresh-root startup initialization.
	req.SourceGuard = func(c context.Context) error {
		_, err := (&knowledgeRepository{db: db}).GetKnowledgeByID(c, 1, "doc-1")
		return err
	}
	handled, err := RequeueFailedWikiPendingOp(ctx, pending, NewTaskDeadLetterRepository(db), &knowledgeRepository{db: db}, req)
	require.True(t, handled)
	require.NoError(t, err)
	assertFailedRows(t, db, req, 0, 0, 1)
	assertSettlementKnowledge(t, db, 0, "completed")
}
