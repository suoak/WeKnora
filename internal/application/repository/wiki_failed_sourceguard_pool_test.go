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

func sourceGuardPoolFixture(t *testing.T, n int) (*gorm.DB, []context.Context, []WikiFailedOpSettlement) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.ToSlash(filepath.Join(t.TempDir(), "pool.db"))+"?_journal_mode=WAL&_busy_timeout=500"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(n)
	sqlDB.SetMaxIdleConns(n)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.Exec(taskPendingOpsTestDDL).Error)
	require.NoError(t, db.Exec(taskDeadLettersTestDDL).Error)
	return sourceGuardPoolFixtureOnDB(t, db, n)
}

func sourceGuardPoolFixtureOnDB(t *testing.T, db *gorm.DB, n int) (*gorm.DB, []context.Context, []WikiFailedOpSettlement) {
	t.Helper()
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(n)
	pool.SetMaxIdleConns(n)
	ctx, req := failedFixture(t, db)
	contexts := []context.Context{ctx}
	requests := []WikiFailedOpSettlement{req}
	if n > 1 {
		stamp := time.Now().UTC().Truncate(time.Microsecond)
		op := makePendingOp(types.TypeWikiIngest, types.TaskScopeKnowledgeBase, "kb-1", "ingest", "doc-2", []byte(`{"knowledge_id":"doc-2","attempt":1}`))
		op.ClaimedAt = &stamp
		op.FailCount = 5
		require.NoError(t, db.Create(op).Error)
		r := req
		r.OpID = op.ID
		r.KnowledgeID = "doc-2"
		r.ReleaseSlot = false
		requests = append(requests, r)
		contexts = append(contexts, types.WithWikiClaimOwner(context.Background(), 1, "kb-1", map[int64]time.Time{op.ID: stamp}))
	}
	return db, contexts, requests
}

// The original callback chain must read through the already-held transaction,
// including when every pool connection is occupied by a guard invocation.
func sourceGuardPoolTransactionMatrix(t *testing.T, open func(*testing.T, int) (*gorm.DB, []context.Context, []WikiFailedOpSettlement)) {
	for _, n := range []int{1, 2} {
		t.Run(map[int]string{1: "single", 2: "concurrent_exhausted"}[n], func(t *testing.T) {
			db, contexts, requests := open(t, n)
			pool, err := db.DB()
			require.NoError(t, err)
			entered := make(chan struct{}, n)
			release := make(chan struct{})
			results := make(chan error, n)
			var wg sync.WaitGroup
			denied := errors.New("source permission denied after native read")
			for i := range requests {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					ctx, cancel := context.WithTimeout(contexts[i], 700*time.Millisecond)
					defer cancel()
					req := requests[i]
					req.SourceGuard = func(c context.Context) error {
						entered <- struct{}{}
						select {
						case <-release:
						case <-c.Done():
							return c.Err()
						}
						_, err := (&knowledgeRepository{db: db}).GetKnowledgeByIDOnly(c, "doc-1")
						if err != nil {
							return err
						}
						return denied
					}
					results <- runFailed(db, ctx, req)
				}(i)
			}
			for i := 0; i < n; i++ {
				select {
				case <-entered:
				case <-time.After(2 * time.Second):
					t.Fatal("guard not reached")
				}
			}
			close(release)
			wg.Wait()
			close(results)
			for err := range results {
				require.ErrorIs(t, err, denied)
			}
			require.Zero(t, pool.Stats().WaitCount, "guard must not borrow an additional connection")
			var dl int64
			require.NoError(t, db.Model(&types.TaskDeadLetter{}).Count(&dl).Error)
			require.Zero(t, dl)
			for _, req := range requests {
				var row types.TaskPendingOp
				require.NoError(t, db.First(&row, req.OpID).Error)
				require.Equal(t, 5, row.FailCount)
			}
		})
	}
}

func TestFailedWikiSourceGuardCommitReplayAndScope(t *testing.T) {
	db, contexts, requests := sourceGuardPoolFixture(t, 1)
	req := requests[0]
	var leaked context.Context
	req.SourceGuard = func(c context.Context) error {
		leaked = c
		_, err := (&knowledgeRepository{db: db}).GetKnowledgeByID(c, 1, "doc-1")
		return err
	}
	ctx, cancel := context.WithTimeout(contexts[0], 2*time.Second)
	defer cancel()
	require.NoError(t, runFailed(db, ctx, req))
	assertSettlementKnowledge(t, db, 0, "completed")
	assertFailedRows(t, db, req, 0, 0, 1)
	require.ErrorIs(t, runFailed(db, ctx, req), types.ErrWikiClaimChanged)
	var count int64
	require.ErrorIs(t, db.WithContext(leaked).Table("knowledges").Count(&count).Error, ErrWikiCheckpointUnavailable)
	require.NoError(t, db.Table("knowledges").Count(&count).Error)
	require.EqualValues(t, 1, count)
}

func TestFailedWikiSourceGuardRejectsWritesAndOtherDB(t *testing.T) {
	for _, kind := range []string{"write", "raw_write", "other_db", "no_read"} {
		t.Run(kind, func(t *testing.T) {
			db, contexts, requests := sourceGuardPoolFixture(t, 1)
			req := requests[0]
			other, _, _ := sourceGuardPoolFixture(t, 1)
			_ = NewTaskPendingOpsRepository(other)
			req.SourceGuard = func(c context.Context) error {
				switch kind {
				case "no_read":
					return nil
				case "write":
					return db.WithContext(c).Model(&types.TaskPendingOp{}).Where("id=?", req.OpID).UpdateColumn("fail_count", 99).Error
				case "raw_write":
					return db.WithContext(c).Exec("UPDATE task_pending_ops SET fail_count=99").Error
				default:
					var n int64
					return other.WithContext(c).Table("knowledges").Count(&n).Error
				}
			}
			require.ErrorIs(t, runFailed(db, contexts[0], req), ErrWikiCheckpointUnavailable)
			assertFailedRows(t, db, req, 1, 1, 0)
			var row types.TaskPendingOp
			require.NoError(t, db.First(&row, req.OpID).Error)
			require.Equal(t, 5, row.FailCount)
		})
	}
}

func TestFailedWikiSourceGuardPoolTransaction(t *testing.T) {
	sourceGuardPoolTransactionMatrix(t, sourceGuardPoolFixture)
}

func TestFailedWikiSourceGuardPostgresPoolTransaction(t *testing.T) {
	sourceGuardPoolTransactionMatrix(t, func(t *testing.T, n int) (*gorm.DB, []context.Context, []WikiFailedOpSettlement) {
		return sourceGuardPoolFixtureOnDB(t, failedPostgresDB(t), n)
	})
}
