package repository

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// This destructive fixture accepts only an explicitly enabled local CI service.
// No production or shared test host can be selected by a preexisting DSN.
func failedPostgresDB(t *testing.T) *gorm.DB {
	t.Helper()
	if os.Getenv("WIKI_FAILED_SETTLEMENT_ISOLATED_CI") != "1" {
		t.Skip("isolated local PostgreSQL CI only")
	}
	parsed, err := url.Parse(os.Getenv("WIKI_SETTLEMENT_POSTGRES_DSN"))
	require.NoError(t, err)
	require.Contains(t, []string{"127.0.0.1", "localhost", "::1"}, parsed.Hostname())
	require.Equal(t, "/wiki_settlement_ci", parsed.Path)
	admin, err := gorm.Open(postgres.Open(parsed.String()), &gorm.Config{})
	require.NoError(t, err)
	pool, err := admin.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	require.NoError(t, admin.Exec("CREATE EXTENSION IF NOT EXISTS pg_trgm WITH SCHEMA public").Error)
	schema := fmt.Sprintf("failed_settlement_%d", time.Now().UnixNano())
	require.NoError(t, admin.Exec("CREATE SCHEMA "+schema).Error)
	t.Cleanup(func() { require.NoError(t, admin.Exec("DROP SCHEMA "+schema+" CASCADE").Error) })
	q := parsed.Query()
	q.Set("search_path", schema+",public")
	parsed.RawQuery = q.Encode()
	db, err := gorm.Open(postgres.Open(parsed.String()), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(6)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.Exec(`CREATE TABLE knowledges (id TEXT PRIMARY KEY,tenant_id BIGINT,knowledge_base_id TEXT,parse_status TEXT,pending_subtasks_count INT,error_message TEXT,processed_at TIMESTAMPTZ,updated_at TIMESTAMPTZ,deleted_at TIMESTAMPTZ); CREATE TABLE wiki_pages (id TEXT PRIMARY KEY,source_refs JSONB,title TEXT)`).Error)
	for _, name := range []string{"000041_task_queue_and_wiki_indexes.up.sql", "000055_knowledge_processing_spans.up.sql"} {
		data, err := os.ReadFile(filepath.Join("..", "..", "..", "migrations", "versioned", name))
		require.NoError(t, err)
		require.NoError(t, db.Exec(string(data)).Error)
	}
	return db
}

func TestFailedWikiSettlementPostgresRollback(t *testing.T) {
	failedRollbackMatrix(t, failedPostgresDB)
}

func TestFailedWikiSettlementPostgresConcurrentReplay(t *testing.T) {
	db := failedPostgresDB(t)
	ctx, req := failedFixture(t, db)
	results := make(chan error, 2)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			c, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			results <- runFailed(db.Session(&gorm.Session{NewDB: true}), c, req)
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	success, rejected := 0, 0
	for err := range results {
		if err == nil {
			success++
		} else {
			require.ErrorIs(t, err, types.ErrWikiClaimChanged)
			rejected++
		}
	}
	require.Equal(t, 1, success)
	require.Equal(t, 1, rejected)
	assertFailedRows(t, db, req, 0, 0, 1)
	assertSettlementKnowledge(t, db, 0, "completed")
	// A successful commit with its response discarded must remain exactly once.
	require.ErrorIs(t, runFailed(db.Session(&gorm.Session{NewDB: true}), ctx, req), types.ErrWikiClaimChanged)
	assertFailedRows(t, db, req, 0, 0, 1)
}

func TestFailedWikiSettlementPostgresReparseWins(t *testing.T) {
	db := failedPostgresDB(t)
	ctx, req := failedFixture(t, db)
	before, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	require.NoError(t, db.Callback().Update().Before("gorm:update").Register("failed:reparse", func(tx *gorm.DB) {
		if tx.Statement.Table == "knowledges" {
			once.Do(func() { close(before); <-resume })
		}
	}))
	defer db.Callback().Update().Remove("failed:reparse")
	done := make(chan error, 1)
	go func() {
		c, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		done <- runFailed(db, c, req)
	}()
	select {
	case <-before:
	case <-time.After(10 * time.Second):
		close(resume)
		t.Fatal("lock not reached")
	}
	err := db.Session(&gorm.Session{NewDB: true}).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("UPDATE knowledges SET pending_subtasks_count=2 WHERE id='doc-1'").Error; err != nil {
			return err
		}
		return tx.Exec("INSERT INTO knowledge_processing_spans (knowledge_id,attempt,span_id,name,kind,status) VALUES ('doc-1',2,'root-2','parse','root','running')").Error
	})
	close(resume)
	require.NoError(t, err)
	require.NoError(t, <-done)
	assertSettlementKnowledge(t, db, 2, "finalizing")
	assertFailedRows(t, db, req, 0, 0, 1)
}

func TestFailedWikiSettlementPostgresClaimPrecision(t *testing.T) {
	for _, stamp := range []time.Time{time.Now().UTC().Truncate(time.Microsecond), time.Now().UTC()} {
		t.Run(stamp.Format("150405.000000000"), func(t *testing.T) {
			db := failedPostgresDB(t)
			_, req := failedFixture(t, db)
			require.NoError(t, db.Model(&types.TaskPendingOp{}).Where("id=?", req.OpID).UpdateColumn("claimed_at", stamp).Error)
			var stored types.TaskPendingOp
			require.NoError(t, db.First(&stored, req.OpID).Error)
			require.NotNil(t, stored.ClaimedAt)
			require.Zero(t, stored.ClaimedAt.Nanosecond()%1000, "TIMESTAMPTZ round-trip must use persisted microsecond precision")
			queue := NewTaskPendingOpsRepository(db).(*taskPendingOpsRepository)
			released, err := queue.ReleaseWikiClaimsIfOwned(context.Background(), 1, "kb-1", map[int64]time.Time{req.OpID: *stored.ClaimedAt})
			require.NoError(t, err)
			require.EqualValues(t, 1, released)
			rows, err := NewTaskPendingOpsRepository(db).ClaimBatch(context.Background(), types.TypeWikiIngest, types.TaskScopeKnowledgeBase, "kb-1", 1, stamp.Add(-time.Hour))
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.NotNil(t, rows[0].ClaimedAt)
			require.Zero(t, rows[0].ClaimedAt.Nanosecond()%1000)
			ctx := types.WithWikiClaimOwner(context.Background(), 1, "kb-1", map[int64]time.Time{req.OpID: *rows[0].ClaimedAt})
			require.NoError(t, runFailed(db, ctx, req))
			var dl types.TaskDeadLetter
			require.NoError(t, db.First(&dl).Error)
			require.False(t, dl.FailedAt.IsZero())
		})
	}
}

func TestFailedWikiSettlementPostgresCountsAndSidecars(t *testing.T) {
	failedCountsAndSidecars(t, failedPostgresDB)
}

func TestFailedWikiSettlementPostgresClaimsAndIdentity(t *testing.T) {
	failedClaimsAndIdentity(t, failedPostgresDB)
}

func TestFailedWikiSettlementPostgresTypedNilAndSameDB(t *testing.T) {
	failedTypedNilAndSameDB(t, failedPostgresDB)
}

func TestFailedWikiSettlementPostgresBudgetAndSourceGuardRollback(t *testing.T) {
	failedBudgetAndSourceGuardRollback(t, failedPostgresDB)
}
