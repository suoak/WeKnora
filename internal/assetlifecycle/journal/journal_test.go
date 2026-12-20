package journal

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func fixture(t *testing.T, backend string) *gorm.DB {
	t.Helper()
	var dialector gorm.Dialector
	if backend == "postgres" {
		dsn := os.Getenv("KNOWHUB_ASSET_JOURNAL_TEST_DSN")
		if dsn == "" {
			t.Skip("requires disposable asset_journal_test PostgreSQL")
		}
		u, err := url.Parse(dsn)
		if err != nil || u.Path != "/asset_journal_test" {
			t.Fatal("only dedicated asset_journal_test database is permitted")
		}
		admin, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
		if err != nil {
			t.Fatal(err)
		}
		namespace := "asset_journal_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		if err := admin.Exec("CREATE SCHEMA " + namespace).Error; err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := admin.Exec("DROP SCHEMA " + namespace + " CASCADE").Error; err != nil {
				t.Error(err)
			}
			sqlDB, _ := admin.DB()
			_ = sqlDB.Close()
		})
		q := u.Query()
		q.Set("search_path", namespace)
		u.RawQuery = q.Encode()
		dialector = postgres.Open(u.String())
	} else {
		dialector = sqlite.Open(filepath.Join(t.TempDir(), "journal.db") + "?_foreign_keys=on")
	}
	db, err := gorm.Open(dialector, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	if backend == "postgres" {
		sqlDB.SetMaxOpenConns(8)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := db.Exec(migration(t, backend, "up")).Error; err != nil {
		t.Fatal(err)
	}
	return db
}

func migration(t *testing.T, backend, direction string) string {
	t.Helper()
	directory := "versioned"
	if backend == "sqlite" {
		directory = "sqlite"
	}
	path := filepath.Join("../../..", "migrations", directory, "003068_knowledge_asset_journal."+direction+".sql")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func command() Command {
	return Command{
		TenantID: 7, KnowledgeID: "synthetic-doc", OperationID: "op-1", ActorID: "verified-employee",
		From: assetlifecycle.Active, To: assetlifecycle.Trashed, Cause: assetlifecycle.UserTrash,
		EvidenceDigest: strings.Repeat("a", 64),
	}
}

func checkCount(t *testing.T, db *gorm.DB, model any, want int64) {
	t.Helper()
	var count int64
	if err := db.Model(model).Count(&count).Error; err != nil || count != want {
		t.Fatalf("count=%d want=%d error=%v", count, want, err)
	}
}

func TestJournalAtomicCASReplayAndTenantIsolation(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db := fixture(t, backend)
			repo := New(db)
			ctx := context.Background()
			c := command()
			first, err := repo.Commit(ctx, c)
			if err != nil || first.ToVersion != 1 {
				t.Fatalf("event=%+v err=%v", first, err)
			}
			replayed, err := repo.Commit(ctx, c)
			if err != nil || replayed.RequestHash != first.RequestHash ||
				replayed.ToVersion != first.ToVersion || !replayed.CreatedAt.Equal(first.CreatedAt) {
				t.Fatalf("replay=%+v err=%v", replayed, err)
			}
			altered := c
			altered.ActorID = "another-employee"
			if _, err := repo.Commit(ctx, altered); !errors.Is(err, ErrReplayMismatch) {
				t.Fatal(err)
			}
			altered = c
			altered.EvidenceDigest = strings.Repeat("b", 64)
			if _, err := repo.Commit(ctx, altered); !errors.Is(err, ErrReplayMismatch) {
				t.Fatal(err)
			}
			stale := c
			stale.OperationID = "stale"
			if _, err := repo.Commit(ctx, stale); !errors.Is(err, ErrConflict) {
				t.Fatal(err)
			}
			other := c
			other.TenantID = 8
			if _, err := repo.Commit(ctx, other); err != nil {
				t.Fatal(err)
			}
			checkCount(t, db, &Record{}, 2)
			checkCount(t, db, &Event{}, 2)
		})
	}
}

func TestJournalRollsBackOnLostEventAndOuterFailure(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db := fixture(t, backend)
			ctx := context.Background()
			callback := "asset-test:event-failure"
			if err := db.Callback().Create().Before("gorm:create").Register(callback, func(tx *gorm.DB) {
				if tx.Statement.Table == "knowledge_asset_events" {
					_ = tx.AddError(errors.New("event unavailable"))
				}
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := New(db).Commit(ctx, command()); err == nil {
				t.Fatal("lost event accepted")
			}
			checkCount(t, db, &Record{}, 0)
			checkCount(t, db, &Event{}, 0)
			if err := db.Callback().Create().Remove(callback); err != nil {
				t.Fatal(err)
			}
			err := db.Transaction(func(tx *gorm.DB) error {
				if _, err := New(tx).Commit(ctx, command()); err != nil {
					return err
				}
				return errors.New("retention transaction failed")
			})
			if err == nil {
				t.Fatal("outer failure lost")
			}
			checkCount(t, db, &Record{}, 0)
			checkCount(t, db, &Event{}, 0)
		})
	}
}

func TestJournalCompetingOperationsHaveOneWinner(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db := fixture(t, backend)
			results := make(chan error, 8)
			var wg sync.WaitGroup
			for n := 0; n < 8; n++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					c := command()
					c.OperationID = uuid.NewString()
					_, err := New(db).Commit(context.Background(), c)
					results <- err
				}()
			}
			wg.Wait()
			close(results)
			wins := 0
			for err := range results {
				if err == nil {
					wins++
				} else if !errors.Is(err, ErrConflict) {
					t.Fatal(err)
				}
			}
			if wins != 1 {
				t.Fatalf("winners=%d", wins)
			}
			checkCount(t, db, &Record{}, 1)
			checkCount(t, db, &Event{}, 1)
		})
	}
}

func TestJournalMigrationRollbackPreservesNonemptyHistory(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db := fixture(t, backend)
			if err := db.Exec(migration(t, backend, "down")).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Exec(migration(t, backend, "up")).Error; err != nil {
				t.Fatal(err)
			}
			if _, err := New(db).Commit(context.Background(), command()); err != nil {
				t.Fatal(err)
			}
			if err := db.Exec(migration(t, backend, "down")).Error; err == nil {
				t.Fatal("nonempty lifecycle was dropped")
			}
			checkCount(t, db, &Record{}, 1)
			checkCount(t, db, &Event{}, 1)
		})
	}
}

func TestJournalConcurrentExactReplayReturnsSameReceipt(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db := fixture(t, backend)
			var wg sync.WaitGroup
			for n := 0; n < 8; n++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					event, err := New(db).Commit(context.Background(), command())
					if err != nil {
						t.Error(err)
					} else if event.ToVersion != 1 || event.OperationID != command().OperationID {
						t.Error("different receipt", event)
					}
				}()
			}
			wg.Wait()
			checkCount(t, db, &Record{}, 1)
			checkCount(t, db, &Event{}, 1)
		})
	}
}
