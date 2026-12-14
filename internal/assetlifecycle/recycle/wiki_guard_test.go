package recycle

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWikiRetentionRejectsOldWorkerAndHousekeepingWrites(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db, c, _ := fixture(t, backend)
			must(t, db.Exec(`INSERT INTO wiki_pages(id,tenant_id,version,source_refs)
VALUES('held',7,4,'["doc"]'),('unrelated',7,4,'["doc2"]')`).Error)
			must(t, db.Exec(`INSERT INTO wiki_page_revisions(id,tenant_id,page_id,version,content)
VALUES('held-revision',7,'held',3,'original body'),('other-revision',7,'unrelated',3,'other body')`).Error)
			_, err := New(db).Trash(context.Background(), c)
			must(t, err)
			for _, sql := range []string{
				`DELETE FROM wiki_pages WHERE id='held'`,
				`UPDATE wiki_pages SET version=5 WHERE id='held'`,
				`UPDATE wiki_pages SET id='changed' WHERE id='held'`,
				`UPDATE wiki_pages SET tenant_id=8 WHERE id='held'`,
				`DELETE FROM wiki_page_revisions WHERE id='held-revision'`,
				`UPDATE wiki_page_revisions SET content='old worker' WHERE id='held-revision'`,
				`UPDATE wiki_page_revisions SET page_id='held' WHERE id='other-revision'`,
				`DELETE FROM knowledge_asset_wiki_holds`,
				`UPDATE knowledge_asset_wiki_holds SET knowledge_id='doc2'`,
				`UPDATE knowledge_asset_wiki_holds SET page_version=1`,
			} {
				if db.Exec(sql).Error == nil {
					t.Fatalf("retention bypassed: %s", sql)
				}
			}
			if backend == "postgres" {
				for _, table := range []string{"wiki_pages", "wiki_page_revisions", "knowledge_asset_wiki_holds"} {
					if db.Exec("TRUNCATE "+table).Error == nil {
						t.Fatalf("retention bypassed by TRUNCATE %s", table)
					}
				}
			}
			must(t, db.Exec(`UPDATE wiki_pages SET version=5 WHERE id='unrelated'`).Error)
			must(t, db.Exec(`DELETE FROM wiki_page_revisions WHERE id='other-revision'`).Error)
			// Predicate test only: this raw fixture change is not a proof resolver.
			// No runtime endpoint may mark a hold resolved without revalidation.
			must(t, db.Exec("UPDATE knowledge_asset_wiki_holds SET resolved_at=?", time.Now().UTC()).Error)
			must(t, db.Exec(`UPDATE wiki_pages SET version=5 WHERE id='held'`).Error)
			if db.Exec(`DELETE FROM wiki_page_revisions WHERE id='held-revision'`).Error == nil {
				t.Fatal("current-page reconciliation cannot destroy unproven historical bodies")
			}
			if db.Exec(`DELETE FROM wiki_pages WHERE id='held'`).Error == nil {
				t.Fatal("reconciliation cannot grant permanent destruction")
			}
			var original string
			must(t, db.Table("wiki_page_revisions").Select("content").Where("id='held-revision'").Scan(&original).Error)
			if original != "original body" {
				t.Fatal("irreproducible Wiki history changed")
			}
		})
	}
}

func TestWikiGuardMigrationRollbackRequiresNoRetainedAssets(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db, c, _ := fixture(t, backend)
			directory := "sqlite"
			if backend == "postgres" {
				directory = "versioned"
			}
			base := filepath.Join("../../..", "migrations", directory, "003071_knowledge_asset_wiki_guard")
			down, err := os.ReadFile(base + ".down.sql")
			must(t, err)
			up, err := os.ReadFile(base + ".up.sql")
			must(t, err)
			must(t, db.Exec(string(down)).Error)
			must(t, db.Exec(string(up)).Error)
			_, err = New(db).Trash(context.Background(), c)
			must(t, err)
			if db.Exec(string(down)).Error == nil {
				t.Fatal("unsafe schema rollback accepted retained assets")
			}
		})
	}
}

func TestWikiHoldSerializesConcurrentHistoricalDeletePostgres(t *testing.T) {
	db, _, _ := fixture(t, "postgres")
	pool, err := db.DB()
	must(t, err)
	pool.SetMaxOpenConns(3)
	must(t, db.Exec(`INSERT INTO wiki_pages(id,tenant_id,version,source_refs)
VALUES('held',7,4,'["doc"]')`).Error)
	must(t, db.Exec(`INSERT INTO wiki_page_revisions(id,tenant_id,page_id,version,content)
VALUES('revision',7,'held',3,'original body')`).Error)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	owner := db.WithContext(ctx).Begin()
	must(t, owner.Error)
	defer owner.Rollback()
	var ownerPID int
	must(t, owner.Raw("SELECT pg_backend_pid()").Scan(&ownerPID).Error)
	must(t, owner.Exec(`INSERT INTO knowledge_asset_wiki_holds
(tenant_id,page_id,trash_record_id,knowledge_id,page_version,created_at)
VALUES(7,'held','synthetic-trash','doc',4,?)`, time.Now().UTC()).Error)
	worker := db.WithContext(ctx).Begin()
	must(t, worker.Error)
	defer worker.Rollback()
	var workerPID int
	must(t, worker.Raw("SELECT pg_backend_pid()").Scan(&workerPID).Error)
	result := make(chan error, 1)
	go func() {
		result <- worker.Exec(`DELETE FROM wiki_page_revisions WHERE id='revision'`).Error
	}()
	// Verify a real parent-row wait, rather than relying on scheduler timing.
	for {
		var blocked bool
		must(t, db.WithContext(ctx).Raw("SELECT ? = ANY(pg_blocking_pids(?))", ownerPID, workerPID).
			Scan(&blocked).Error)
		if blocked {
			break
		}
		select {
		case err := <-result:
			t.Fatalf("historical writer escaped retention serialization: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
	must(t, owner.Commit().Error)
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("old writer destroyed retained history after the hold committed")
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	must(t, worker.Rollback().Error)
	var retained int64
	must(t, db.Table("wiki_page_revisions").Where("id='revision'").Count(&retained).Error)
	if retained != 1 {
		t.Fatal("retained history disappeared")
	}
}
