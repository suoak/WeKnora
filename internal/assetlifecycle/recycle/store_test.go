package recycle

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/journal"
	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func fixture(t *testing.T, backend string) (*gorm.DB, TrashCommand, string) {
	t.Helper()
	var dialect gorm.Dialector
	if backend == "postgres" {
		dsn := os.Getenv("KNOWHUB_ASSET_JOURNAL_TEST_DSN")
		if dsn == "" {
			t.Skip("requires disposable asset_journal_test PostgreSQL")
		}
		u, err := url.Parse(dsn)
		if err != nil || u.Path != "/asset_journal_test" {
			t.Fatal("dedicated test database required")
		}
		admin, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
		if err != nil {
			t.Fatal(err)
		}
		namespace := "asset_recycle_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		must(t, admin.Exec("CREATE SCHEMA "+namespace).Error)
		t.Cleanup(func() {
			must(t, admin.Exec("DROP SCHEMA "+namespace+" CASCADE").Error)
			sqlDB, _ := admin.DB()
			_ = sqlDB.Close()
		})
		q := u.Query()
		q.Set("search_path", namespace)
		u.RawQuery = q.Encode()
		dialect = postgres.Open(u.String())
	} else {
		dialect = sqlite.Open(filepath.Join(t.TempDir(), "recycle.db") + "?_foreign_keys=on&_busy_timeout=5000")
	}
	db, err := gorm.Open(dialect, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	must(t, err)
	sqlDB, err := db.DB()
	must(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	timeType := "DATETIME"
	if backend == "postgres" {
		timeType = "TIMESTAMPTZ"
	}
	for _, sql := range []string{
		`CREATE TABLE knowledge_bases(id TEXT PRIMARY KEY,tenant_id BIGINT,generated_profile TEXT,
description TEXT,deleted_at ` + timeType + `)`,
		`CREATE TABLE knowledges(id TEXT PRIMARY KEY,tenant_id BIGINT,knowledge_base_id TEXT,file_path TEXT,
enable_status TEXT,parse_status TEXT,metadata TEXT,updated_at ` + timeType + `,deleted_at ` + timeType + `)`,
		`CREATE TABLE chunks(id TEXT PRIMARY KEY,tenant_id BIGINT,knowledge_id TEXT,content TEXT)`,
		`CREATE TABLE wiki_pages(id TEXT PRIMARY KEY,tenant_id BIGINT,version INTEGER,source_refs TEXT)`,
		`CREATE TABLE wiki_page_revisions(id TEXT PRIMARY KEY,tenant_id BIGINT,page_id TEXT,
version INTEGER,content TEXT)`,
		`CREATE TABLE resources(id TEXT PRIMARY KEY,handle TEXT,tenant_id BIGINT,size BIGINT,content_hash TEXT,
physical_path TEXT,storage_backend_id TEXT,provider TEXT,location_hash TEXT,
state TEXT,deleted_at ` + timeType + `,lifecycle TEXT,expires_at ` + timeType + `)`,
		`CREATE TABLE resource_bindings(id TEXT PRIMARY KEY,resource_id TEXT,tenant_id BIGINT,owner_type TEXT,
owner_id TEXT,relation TEXT,created_at ` + timeType + `)`,
		`CREATE TABLE resource_access_grants(id TEXT PRIMARY KEY,resource_id TEXT,revoked_at ` + timeType + `,
owner_type TEXT NOT NULL DEFAULT '',owner_id TEXT NOT NULL DEFAULT '')`,
	} {
		must(t, db.Exec(sql).Error)
	}
	directory := "sqlite"
	if backend == "postgres" {
		directory = "versioned"
	}
	for _, name := range []string{
		"003068_knowledge_asset_journal", "003069_knowledge_asset_retention", "003070_knowledge_asset_binding_guard",
		"003071_knowledge_asset_wiki_guard",
	} {
		data, err := os.ReadFile(filepath.Join("../../..", "migrations", directory, name+".up.sql"))
		must(t, err)
		must(t, db.Exec(string(data)).Error)
	}
	file := filepath.Join(t.TempDir(), "original.md")
	content := []byte("# retained original\n00123 | rate 12.50%\n")
	must(t, os.WriteFile(file, content, 0o600))
	sum := sha256.Sum256(content)
	hash := hex.EncodeToString(sum[:])
	now := time.Now().UTC().Truncate(time.Microsecond)
	must(t, db.Exec(`INSERT INTO knowledge_bases(id,tenant_id) VALUES('kb',7),('other',7)`).Error)
	for _, id := range []string{"doc", "doc2"} {
		metadata := `{"datasource_id":"source","external_id":"` + id + `"}`
		must(t, db.Exec(`INSERT INTO knowledges
(id,tenant_id,knowledge_base_id,file_path,enable_status,parse_status,metadata,updated_at)
VALUES(?,7,'kb',?,'enabled','completed',?,?)`, id, "resource://"+id, metadata, now).Error)
		must(t, db.Exec(`INSERT INTO resources(id,handle,tenant_id,size,content_hash,physical_path,state,lifecycle)
VALUES(?,?,7,?,?,?,'active','persistent')`, id, id, len(content), hash, file).Error)
		must(t, db.Exec(`INSERT INTO resource_bindings(id,resource_id,tenant_id,owner_type,owner_id,relation)
VALUES(?,?,7,'knowledge',?,'source_file')`, id, id, id).Error)
		must(t, db.Exec(`INSERT INTO chunks(id,tenant_id,knowledge_id,content)
VALUES(?,7,?,'retained chunk')`, id, id).Error)
		must(t, db.Exec(`INSERT INTO resource_access_grants(id,resource_id,owner_type,owner_id) VALUES(?,?,?,?)`,
			id, id, "knowledge", id).Error)
	}
	return db, TrashCommand{
		TenantID: 7, KBID: "kb", ActorID: "employee", OperationID: "request",
		Items: []Selection{{
			ID: "doc", UpdatedAt: now,
			Resources: []ResourceReceipt{{ID: "doc", SHA256: hash, Size: int64(len(content))}},
		}},
	}, file
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestTrashPreservesBytesChunksAndIdentity(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db, c, file := fixture(t, backend)
			must(t, db.Exec(`UPDATE knowledge_bases SET generated_profile='derived text',description='authored text'
WHERE id='kb'`).Error)
			before, err := os.ReadFile(file)
			must(t, err)
			rows, err := New(db).Trash(context.Background(), c)
			must(t, err)
			if len(rows) != 1 {
				t.Fatal(rows)
			}
			after, err := os.ReadFile(file)
			must(t, err)
			if string(before) != string(after) {
				t.Fatal("original bytes changed")
			}
			var chunks, live, holds, blocked int64
			must(t, db.Table("chunks").Where("knowledge_id='doc'").Count(&chunks).Error)
			must(t, db.Table("knowledges").Where("id='doc' AND deleted_at IS NULL").Count(&live).Error)
			must(t, db.Table("resource_bindings").
				Where("resource_id='doc' AND owner_type='knowledge_asset'").Count(&holds).Error)
			must(t, db.Table("knowledge_sync_suppressions").
				Where("external_id='doc' AND released_at IS NULL").Count(&blocked).Error)
			if chunks != 1 || live != 0 || holds != 1 || blocked != 1 {
				t.Fatal(chunks, live, holds, blocked)
			}
			var kb struct {
				GeneratedProfile *string
				Description      string
			}
			must(t, db.Table("knowledge_bases").Where("id='kb'").Take(&kb).Error)
			if kb.GeneratedProfile != nil || kb.Description != "authored text" {
				t.Fatal("derived profile survived trash or user description changed", kb)
			}
			again, err := New(db).Trash(context.Background(), c)
			must(t, err)
			if again[0].ID != rows[0].ID {
				t.Fatal("replay created new record")
			}
			changed := c
			changed.Items = append([]Selection(nil), c.Items...)
			changed.Items[0].Version = 5
			if _, err := New(db).Trash(context.Background(), changed); !errors.Is(err, journal.ErrReplayMismatch) {
				t.Fatal(err)
			}
			public, err := json.Marshal(rows[0])
			must(t, err)
			if strings.Contains(string(public), "Manifest") || strings.Contains(string(public), "datasource_id") {
				t.Fatal("private snapshot exposed")
			}
		})
	}
}

func TestTrashBlocksLegacyDestructionAndWorkerWrites(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db, c, _ := fixture(t, backend)
			_, err := New(db).Trash(context.Background(), c)
			must(t, err)
			for _, sql := range []string{
				`DELETE FROM knowledges WHERE id='doc'`,
				`UPDATE knowledges SET deleted_at=NULL WHERE id='doc'`,
				`DELETE FROM chunks WHERE knowledge_id='doc'`,
				`UPDATE chunks SET content='late worker' WHERE knowledge_id='doc'`,
				`INSERT INTO chunks(id,tenant_id,knowledge_id,content) VALUES('late',7,'doc','late worker')`,
				`UPDATE chunks SET knowledge_id='doc2' WHERE knowledge_id='doc'`,
				`DELETE FROM resources WHERE id='doc'`,
				`UPDATE resources SET state='deleted' WHERE id='doc'`,
				`UPDATE resources SET id='rebound-resource' WHERE id='doc'`,
				`UPDATE resources SET physical_path='replaced-object' WHERE id='doc'`,
				`UPDATE resources SET storage_backend_id='other-backend' WHERE id='doc'`,
				`UPDATE resources SET lifecycle='temporary' WHERE id='doc'`,
				`UPDATE resources SET content_hash='replaced-hash' WHERE id='doc'`,
				`UPDATE resources SET size=0 WHERE id='doc'`,
				`DELETE FROM resource_bindings WHERE owner_type='knowledge_asset'`,
			} {
				if err := db.Exec(sql).Error; err == nil {
					t.Fatal("destruction accepted", sql)
				}
			}
			// Independent live assets retain ordinary write behavior.
			must(t, db.Exec(`UPDATE chunks SET content='live update' WHERE knowledge_id='doc2'`).Error)
		})
	}
}

func TestTrashRollsBackEntireBatchOnMissingResource(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db, c, _ := fixture(t, backend)
			c.Items = append(c.Items, Selection{ID: "doc2", UpdatedAt: c.Items[0].UpdatedAt})
			if _, err := New(db).Trash(context.Background(), c); !errors.Is(err, ErrIncomplete) {
				t.Fatal(err)
			}
			for _, table := range []string{
				"knowledge_trash_records", "knowledge_asset_lifecycles", "knowledge_asset_events",
				"knowledge_sync_suppressions",
			} {
				var n int64
				must(t, db.Table(table).Count(&n).Error)
				if n != 0 {
					t.Fatal(table, n)
				}
			}
			var live int64
			must(t, db.Table("knowledges").Where("deleted_at IS NULL").Count(&live).Error)
			if live != 2 {
				t.Fatal(live)
			}
		})
	}
}

func TestTrashRejectsUnboundOrCorruptResourceReceipts(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		for _, scenario := range []string{"unrelated", "unbound", "invalid_hash", "negative_size"} {
			t.Run(backend+"/"+scenario, func(t *testing.T) {
				db, c, file := fixture(t, backend)
				switch scenario {
				case "unrelated":
					receipt := c.Items[0].Resources[0]
					receipt.ID = "doc2"
					c.Items[0].Resources = append(c.Items[0].Resources, receipt)
				case "unbound":
					must(t, db.Exec("DELETE FROM resource_bindings WHERE owner_id='doc'").Error)
				case "invalid_hash":
					must(t, db.Exec("UPDATE resources SET content_hash='invalid' WHERE id='doc'").Error)
				case "negative_size":
					must(t, db.Exec("UPDATE resources SET size=-1 WHERE id='doc'").Error)
				}
				before, err := os.ReadFile(file)
				must(t, err)
				_, err = New(db).Trash(context.Background(), c)
				if !errors.Is(err, ErrIncomplete) {
					t.Fatal("invalid retention manifest accepted", err)
				}
				for _, table := range []string{
					"knowledge_trash_records", "knowledge_asset_lifecycles", "knowledge_asset_events",
					"knowledge_sync_suppressions",
				} {
					var count int64
					must(t, db.Table(table).Count(&count).Error)
					if count != 0 {
						t.Fatal("partial mutation", table, count)
					}
				}
				var live, holds, revoked int64
				must(t, db.Table("knowledges").Where("deleted_at IS NULL").Count(&live).Error)
				must(t, db.Table("resource_bindings").Where("owner_type='knowledge_asset'").Count(&holds).Error)
				must(t, db.Table("resource_access_grants").Where("revoked_at IS NOT NULL").Count(&revoked).Error)
				after, err := os.ReadFile(file)
				must(t, err)
				if live != 2 || holds != 0 || revoked != 0 || string(before) != string(after) {
					t.Fatal("rejected trash changed visible assets, links or original bytes")
				}
			})
		}
	}
}

func TestTrashFreezesOriginalResourceRelationships(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db, c, _ := fixture(t, backend)
			_, err := New(db).Trash(context.Background(), c)
			must(t, err)
			for _, sql := range []string{
				`DELETE FROM resource_bindings WHERE owner_type='knowledge' AND owner_id='doc'`,
				`UPDATE resource_bindings SET relation='artifact' WHERE id='doc'`,
				`UPDATE resource_bindings SET owner_id='doc2' WHERE id='doc'`,
				`UPDATE resource_bindings SET owner_id='doc' WHERE id='doc2'`,
				`INSERT INTO resource_bindings(id,resource_id,tenant_id,owner_type,owner_id,relation)
VALUES('late','doc2',7,'knowledge','doc','attachment')`,
			} {
				if db.Exec(sql).Error == nil {
					t.Fatal("mutated retained relationship", sql)
				}
			}
			var retained int64
			must(t, db.Table("resource_bindings").
				Where("id='doc' AND owner_id='doc' AND relation='source_file'").Count(&retained).Error)
			if retained != 1 {
				t.Fatal("original binding disappeared")
			}
			// Unrelated live documents keep normal attachment maintenance.
			must(t, db.Exec(`UPDATE resource_bindings SET relation='attachment' WHERE id='doc2'`).Error)
			must(t, db.Exec(`INSERT INTO resource_bindings(id,resource_id,tenant_id,owner_type,owner_id,relation)
VALUES('live','doc2',7,'knowledge','doc2','artifact')`).Error)
			must(t, db.Exec(`DELETE FROM resource_bindings WHERE id='live'`).Error)
		})
	}
}

func TestTrashProtectsWikiPagesWithLegacyDecoratedSources(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db, c, _ := fixture(t, backend)
			refs, err := json.Marshal([]string{"\u3000doc \t|private title|suffix", "doc2"})
			must(t, err)
			must(t, db.Exec("INSERT INTO wiki_pages(id,tenant_id,version,source_refs) VALUES('page',7,4,?)",
				string(refs)).Error)
			_, err = New(db).Trash(context.Background(), c)
			must(t, err)
			var holds int64
			must(t, db.Table("knowledge_asset_wiki_holds").
				Where("tenant_id=7 AND page_id='page' AND knowledge_id='doc' AND page_version=4").Count(&holds).Error)
			if holds != 1 {
				t.Fatal("legacy source identity bypassed the Wiki retention hold", holds)
			}
		})
	}
}

func TestTrashWikiScanToleratesLegacyEmptyAndInvalidSourceShapes(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db, c, _ := fixture(t, backend)
			refs := []any{nil, "null", "[]", "{}", `"doc"`, `["doc",null]`, `[1]`, `["doc"]`}
			if backend == "sqlite" {
				refs = append(refs, "[")
			}
			for _, value := range refs {
				must(t, db.Exec("INSERT INTO wiki_pages(id,tenant_id,version,source_refs) VALUES(?,7,4,?)",
					uuid.NewString(), value).Error)
			}
			_, err := New(db).Trash(context.Background(), c)
			must(t, err)
			var holds, retained int64
			must(t, db.Table("knowledge_asset_wiki_holds").Count(&holds).Error)
			must(t, db.Table("wiki_pages").Count(&retained).Error)
			if holds != 1 || retained != int64(len(refs)) {
				t.Fatal("source normalization must preserve pages and hold only valid source proofs", holds, retained)
			}
		})
	}
}

func TestBindingGuardMigrationRollback(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db, c, _ := fixture(t, backend)
			directory := "sqlite"
			if backend == "postgres" {
				directory = "versioned"
			}
			migration := filepath.Join("../../..", "migrations", directory, "003070_knowledge_asset_binding_guard")
			down, err := os.ReadFile(migration + ".down.sql")
			must(t, err)
			up, err := os.ReadFile(migration + ".up.sql")
			must(t, err)
			must(t, db.Transaction(func(tx *gorm.DB) error { return tx.Exec(string(down)).Error }))
			must(t, db.Transaction(func(tx *gorm.DB) error { return tx.Exec(string(up)).Error }))
			_, err = New(db).Trash(context.Background(), c)
			must(t, err)
			if db.Transaction(func(tx *gorm.DB) error { return tx.Exec(string(down)).Error }) == nil {
				t.Fatal("downgrade removed retained relationship protection")
			}
			if db.Exec(`DELETE FROM resource_bindings WHERE id='doc'`).Error == nil {
				t.Fatal("rejected downgrade disabled the guard")
			}
		})
	}
}

// TestTrashRevokesOnlyTheTrashedOriginCapabilities pins the narrow revocation:
// a capability minted through the trashed document dies, while one minted
// through another live document that shares the same bytes stays valid — its own
// redemption revalidation governs it. Legacy rows with no recorded origin cannot
// be attributed to any document and are retired too.
func TestTrashRevokesOnlyTheTrashedOriginCapabilities(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db, c, _ := fixture(t, backend)
			// A second live document shares the same retained bytes.
			must(t, db.Exec(`INSERT INTO resource_bindings(id,resource_id,tenant_id,owner_type,owner_id,relation)
VALUES('shared','doc',7,'knowledge','doc2','source_file')`).Error)
			must(t, db.Exec(`INSERT INTO resource_access_grants(id,resource_id,owner_type,owner_id)
VALUES('shared-grant','doc','knowledge','doc2')`).Error)
			must(t, db.Exec(`INSERT INTO resource_access_grants(id,resource_id,owner_type,owner_id)
VALUES('legacy-grant','doc','','')`).Error)
			_, err := New(db).Trash(context.Background(), c)
			must(t, err)

			cases := map[string]bool{
				"doc":          true,  // minted through the trashed origin
				"legacy-grant": true,  // no recorded origin
				"shared-grant": false, // another live document's capability
				"doc2":         false, // untouched live document
			}
			for id, wantRevoked := range cases {
				var revoked int64
				must(t, db.Table("resource_access_grants").
					Where("id=? AND revoked_at IS NOT NULL", id).Count(&revoked).Error)
				if (revoked == 1) != wantRevoked {
					t.Fatal(id, "revoked", revoked)
				}
			}
			var sharedHasOtherOwner int64
			must(t, db.Table("resource_bindings").
				Where("resource_id='doc' AND owner_type='knowledge' AND owner_id='doc2'").
				Count(&sharedHasOtherOwner).Error)
			if sharedHasOtherOwner != 1 {
				t.Fatal("shared live origin binding changed", sharedHasOtherOwner)
			}
		})
	}
}

// TestRestoreDoesNotReviveRevokedCapabilities proves revocation is durable:
// restoring the document re-renders and mints fresh authority, never resurrects
// the retired row.
func TestRestoreDoesNotReviveRevokedCapabilities(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db, command, _ := fixture(t, backend)
			store := New(db)
			records, err := store.Trash(context.Background(), command)
			must(t, err)
			var revokedAt *time.Time
			must(t, db.Table("resource_access_grants").Select("revoked_at").
				Where("id='doc'").Scan(&revokedAt).Error)
			if revokedAt == nil {
				t.Fatal("trash left the capability live")
			}
			c := RestoreCommand{
				TenantID: 7, KBID: "kb", ActorID: command.ActorID,
				RecordID: records[0].ID, OperationID: "restore-revoked", ExpectedVersion: 1,
			}
			_, err = store.BeginRestore(context.Background(), c)
			must(t, err)
			digest := sha256.Sum256([]byte(records[0].Manifest))
			c.ManifestDigest, c.IndexesVerified, c.ExpectedVersion = hex.EncodeToString(digest[:]), true, 2
			_, err = store.FinishRestore(context.Background(), c)
			must(t, err)
			var after *time.Time
			must(t, db.Table("resource_access_grants").Select("revoked_at").
				Where("id='doc'").Scan(&after).Error)
			if after == nil {
				t.Fatal("restore revived a revoked capability")
			}
		})
	}
}

func TestConcurrentTrashSerializesResourceBindingWrites(t *testing.T) {
	db, c, _ := fixture(t, "postgres")
	sqlDB, err := db.DB()
	must(t, err)
	sqlDB.SetMaxOpenConns(3)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	trash := db.WithContext(ctx).Begin()
	must(t, trash.Error)
	t.Cleanup(func() { _ = trash.Rollback().Error })
	_, err = New(trash).Trash(ctx, c)
	must(t, err)
	insert := `INSERT INTO resource_bindings(id,resource_id,tenant_id,owner_type,owner_id,relation)
VALUES('late','doc2',7,'knowledge','doc','attachment')`
	// A binding writer must wait on the enrolled document instead of adding
	// an unprotected attachment while the trash transaction is still open.
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL lock_timeout='150ms'").Error; err != nil {
			return err
		}
		return tx.Exec(insert).Error
	})
	var state interface{ SQLState() string }
	if !errors.As(err, &state) || state.SQLState() != "55P03" {
		t.Fatal("binding write was not serialized on the trash row lock", err)
	}
	must(t, trash.Commit().Error)
	if db.WithContext(ctx).Exec(insert).Error == nil {
		t.Fatal("binding writer bypassed the committed trash state")
	}
	var count int64
	must(t, db.Table("resource_bindings").Where("id='late'").Count(&count).Error)
	if count != 0 {
		t.Fatal("late unprotected attachment survived")
	}
}

func TestTrashRiskPolicyIsAppliedBeforeAnyMutation(t *testing.T) {
	db, c, _ := fixture(t, "sqlite")
	p := assetlifecycle.DefaultPolicy()
	settings, err := json.Marshal(p)
	must(t, err)
	must(t, db.Exec(`INSERT INTO knowledge_asset_policies(tenant_id,knowledge_base_id,settings,core_protected)
VALUES(7,'kb',?,TRUE)`, string(settings)).Error)
	if _, err := New(db).Trash(context.Background(), c); !errors.Is(err, assetlifecycle.ErrApprovalRequired) {
		t.Fatal(err)
	}
	c.Reason = "core cleanup"
	if _, err := New(db).Trash(context.Background(), c); !errors.Is(err, assetlifecycle.ErrApprovalRequired) {
		t.Fatal(err)
	}
	var n int64
	must(t, db.Table("knowledge_trash_records").Count(&n).Error)
	if n != 0 {
		t.Fatal(n)
	}
}

func TestRetentionMigrationRollbackRefusesLiveAssets(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db, command, file := fixture(t, backend)
			directory := "sqlite"
			if backend == "postgres" {
				directory = "versioned"
			}
			data, err := os.ReadFile(filepath.Join("../../..", "migrations", directory,
				"003069_knowledge_asset_retention.down.sql"))
			must(t, err)
			_, err = New(db).Trash(context.Background(), command)
			must(t, err)
			if db.Exec(string(data)).Error == nil {
				t.Fatal("rollback discarded retained asset protection")
			}
			var records int64
			must(t, db.Table("knowledge_trash_records").Count(&records).Error)
			if records != 1 {
				t.Fatal("recovery record disappeared", records)
			}
			if db.Exec(`DELETE FROM resources WHERE id='doc'`).Error == nil {
				t.Fatal("rollback removed physical resource guard")
			}
			bytes, err := os.ReadFile(file)
			must(t, err)
			sum := sha256.Sum256(bytes)
			if hex.EncodeToString(sum[:]) != command.Items[0].Resources[0].SHA256 {
				t.Fatal("rollback changed original bytes")
			}
		})
	}
}

func TestConcurrentTrashSerializesEmployeeRiskAcrossKnowledgeBases(t *testing.T) {
	db, c, _ := fixture(t, "postgres")
	sqlDB, err := db.DB()
	must(t, err)
	sqlDB.SetMaxOpenConns(4)
	must(t, db.Exec(`UPDATE knowledges SET knowledge_base_id='other' WHERE id='doc2'`).Error)
	p := assetlifecycle.DefaultPolicy()
	p.DailyDeleteThreshold = 2
	settings, err := json.Marshal(p)
	must(t, err)
	for _, kb := range []string{"kb", "other"} {
		must(t, db.Exec(`INSERT INTO knowledge_asset_policies(tenant_id,knowledge_base_id,settings)
VALUES(7,?,?)`, kb, string(settings)).Error)
	}
	second := c
	second.KBID = "other"
	second.OperationID = "request-other"
	second.Items = []Selection{{
		ID: "doc2", UpdatedAt: c.Items[0].UpdatedAt,
		Resources: []ResourceReceipt{{
			ID: "doc2", SHA256: c.Items[0].Resources[0].SHA256,
			Size: c.Items[0].Resources[0].Size,
		}},
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	start := make(chan struct{})
	results := make(chan error, 2)
	var workers sync.WaitGroup
	for _, command := range []TrashCommand{c, second} {
		workers.Add(1)
		go func(command TrashCommand) {
			defer workers.Done()
			<-start
			_, err := New(db).Trash(ctx, command)
			results <- err
		}(command)
	}
	close(start)
	workers.Wait()
	close(results)
	accepted, blocked := 0, 0
	for err := range results {
		switch {
		case err == nil:
			accepted++
		case errors.Is(err, assetlifecycle.ErrApprovalRequired):
			blocked++
		default:
			t.Fatal(err)
		}
	}
	if accepted != 1 || blocked != 1 {
		t.Fatal("employee risk was bypassed by concurrent KB requests", accepted, blocked)
	}
}

func TestTrashSuppressesStableSourceIdentity(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db, c, _ := fixture(t, backend)
			metadata := `{"datasource_id":"source","external_id":"ordinary-candidate:123","sink_external_id":"stable"}`
			must(t, db.Exec(`UPDATE knowledges SET metadata=? WHERE id='doc'`, metadata).Error)
			_, err := New(db).Trash(context.Background(), c)
			must(t, err)
			var key string
			must(t, db.Table("knowledge_sync_suppressions").Select("external_id").Scan(&key).Error)
			if key != "stable" {
				t.Fatal("candidate identity used for suppression", key)
			}
			// A later generation has a different candidate ID but the same source.
			metadata = `{"datasource_id":"source","external_id":"ordinary-candidate:456","sink_external_id":"stable"}`
			if db.Exec(`UPDATE knowledges SET metadata=? WHERE id='doc2'`, metadata).Error == nil {
				t.Fatal("new sync generation bypassed user suppression")
			}
			// Other sources remain writable.
			metadata = `{"datasource_id":"other-source","external_id":"stable"}`
			must(t, db.Exec(`UPDATE knowledges SET metadata=? WHERE id='doc2'`, metadata).Error)
		})
	}
}

func TestRestoreRechecksAuthorityAtPublication(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db, trash, _ := fixture(t, backend)
			store := New(db)
			records, err := store.Trash(context.Background(), trash)
			must(t, err)
			c := RestoreCommand{
				TenantID: 7, KBID: "kb", ActorID: "other-employee",
				RecordID: records[0].ID, OperationID: "restore", ExpectedVersion: 1,
			}
			if _, err = store.BeginRestore(context.Background(), c); err == nil {
				t.Fatal("another employee restored someone else's trash")
			}
			c.ActorID = trash.ActorID
			_, err = store.BeginRestore(context.Background(), c)
			must(t, err)
			c.ExpectedVersion = 2
			c.IndexesVerified = true
			digest := sha256.Sum256([]byte(records[0].Manifest))
			c.ManifestDigest = hex.EncodeToString(digest[:])
			// The verification job crossed the fast recovery window.
			must(t, db.Table("knowledge_trash_records").Where("id=?", c.RecordID).
				Update("trashed_at", time.Now().UTC().Add(-31*24*time.Hour)).Error)
			if _, err = store.FinishRestore(context.Background(), c); err == nil {
				t.Fatal("expired employee authority published restored content")
			}
			c.EnterpriseRestoreAdministrator = true
			_, err = store.FinishRestore(context.Background(), c)
			must(t, err)
		})
	}
}

func TestPermissionSnapshotIsAuditOnlyAcrossRestore(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db, command, _ := fixture(t, backend)
			must(t, db.Exec(`CREATE TABLE document_subject_grants(
knowledge_id TEXT,user_id TEXT,state TEXT,revision BIGINT);
INSERT INTO document_subject_grants VALUES('doc','employee','revoked',8)`).Error)
			command.Items[0].PermissionSnapshot = json.RawMessage(
				`{"operation":"trash","acl_version":7,"state":"approved","evidence":"private-audit-only"}`)
			store := New(db)
			records, err := store.Trash(context.Background(), command)
			must(t, err)
			if !strings.Contains(records[0].Snapshot, "private-audit-only") {
				t.Fatal("permission evidence was not retained")
			}
			public, err := json.Marshal(records[0])
			must(t, err)
			if strings.Contains(string(public), "private-audit-only") {
				t.Fatal("recycle metadata response leaked authorization snapshot")
			}
			c := RestoreCommand{
				TenantID: 7, KBID: "kb", ActorID: command.ActorID,
				RecordID: records[0].ID, OperationID: "restore-audited", ExpectedVersion: 1,
			}
			_, err = store.BeginRestore(context.Background(), c)
			must(t, err)
			digest := sha256.Sum256([]byte(records[0].Manifest))
			c.ManifestDigest, c.IndexesVerified, c.ExpectedVersion = hex.EncodeToString(digest[:]), true, 2
			_, err = store.FinishRestore(context.Background(), c)
			must(t, err)
			var state string
			must(t, db.Table("document_subject_grants").Select("state").Where("knowledge_id='doc'").Scan(&state).Error)
			if state != "revoked" {
				t.Fatal("restore reapplied historical access", state)
			}
		})
	}
}

func TestRestoreRemainsHiddenUntilAtomicPublication(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db, command, file := fixture(t, backend)
			store := New(db)
			records, err := store.Trash(context.Background(), command)
			must(t, err)
			c := RestoreCommand{
				TenantID: 7, KBID: "kb", ActorID: command.ActorID,
				RecordID: records[0].ID, OperationID: "restore-request", ExpectedVersion: 1,
			}
			_, err = store.BeginRestore(context.Background(), c)
			must(t, err)
			var live int64
			must(t, db.Table("knowledges").Where("id='doc' AND deleted_at IS NULL").Count(&live).Error)
			if live != 0 {
				t.Fatal("restoring document became visible")
			}
			c.ExpectedVersion = 2
			if _, err := store.FinishRestore(context.Background(), c); !errors.Is(err, ErrRebuildRequired) {
				t.Fatal(err)
			}
			c.IndexesVerified = true
			digest := sha256.Sum256([]byte(records[0].Manifest))
			c.ManifestDigest = hex.EncodeToString(digest[:])
			_, err = store.FinishRestore(context.Background(), c)
			must(t, err)
			_, err = store.FinishRestore(context.Background(), c)
			must(t, err)
			must(t, db.Table("knowledges").Where("id='doc' AND deleted_at IS NULL").Count(&live).Error)
			if live != 1 {
				t.Fatal("same knowledge identity was not restored")
			}
			content, err := os.ReadFile(file)
			must(t, err)
			if !strings.Contains(string(content), "00123 | rate 12.50%") {
				t.Fatal("original content changed")
			}
			if db.Exec(`DELETE FROM knowledges WHERE id='doc'`).Error == nil {
				t.Fatal("restored asset could be hard deleted")
			}
			if db.Exec(`UPDATE knowledges SET deleted_at=? WHERE id='doc'`, time.Now().UTC()).Error == nil {
				t.Fatal("legacy soft deletion bypassed the recovery record")
			}
			for _, sql := range []string{
				`UPDATE knowledges SET id='rebound-document' WHERE id='doc'`,
				`UPDATE knowledges SET tenant_id=8 WHERE id='doc'`,
			} {
				if db.Exec(sql).Error == nil {
					t.Fatal("restored asset identity could bypass retention", sql)
				}
			}
			// A later authorized trash creates its own recovery record and can
			// retain the same immutable bytes without a second physical copy.
			command.OperationID = "second-trash"
			command.Items[0].Version = 3
			_, err = store.Trash(context.Background(), command)
			must(t, err)
		})
	}
}

func TestTrashKeyReplayRequiresSameCredentialAndLegacyUnkeyedFingerprintStable(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db, c, _ := fixture(t, backend)
			rows, err := New(db).Trash(context.Background(), c)
			must(t, err)
			if len(rows) != 1 {
				t.Fatal(rows)
			}
			// A keyed replay with the same operation id, actor and payload must
			// not match the unkeyed record's checkpoint or return its result.
			other := c
			other.CredentialKeyID = 41
			other.CredentialScopeType = "user_mcp"
			if _, err := New(db).Trash(context.Background(), other); !errors.Is(err, journal.ErrReplayMismatch) {
				t.Fatalf("keyed replay of an unkeyed record must conflict, got %v", err)
			}
			// Replay of the exact unkeyed request still returns the same result,
			// proving legacy web fingerprints remain byte-identical.
			again, err := New(db).Trash(context.Background(), c)
			must(t, err)
			if again[0].ID != rows[0].ID {
				t.Fatal("legacy replay created a new record")
			}

			// Keyed original on the second active document: the same key replays
			// identically; another key or an unkeyed caller conflicts on the same
			// operation id.
			keyed := c
			keyed.OperationID = "keyed-request"
			keyed.CredentialKeyID = 7
			keyed.CredentialScopeType = "user_mcp"
			keyed.Items = []Selection{{
				ID: "doc2", UpdatedAt: c.Items[0].UpdatedAt,
				Resources: []ResourceReceipt{{
					ID: "doc2", SHA256: c.Items[0].Resources[0].SHA256, Size: c.Items[0].Resources[0].Size,
				}},
			}}
			keyedRows, err := New(db).Trash(context.Background(), keyed)
			must(t, err)
			keyedReplay, err := New(db).Trash(context.Background(), keyed)
			must(t, err)
			if keyedReplay[0].ID != keyedRows[0].ID || keyedReplay[0].RequestHash != keyedRows[0].RequestHash {
				t.Fatal("identical keyed retry did not replay")
			}
			otherKey := keyed
			otherKey.CredentialKeyID = 8
			if _, err := New(db).Trash(context.Background(), otherKey); !errors.Is(err, journal.ErrReplayMismatch) {
				t.Fatalf("another key's replay must conflict, got %v", err)
			}
			unkeyed := keyed
			unkeyed.CredentialKeyID, unkeyed.CredentialScopeType = 0, ""
			if _, err := New(db).Trash(context.Background(), unkeyed); !errors.Is(err, journal.ErrReplayMismatch) {
				t.Fatalf("unkeyed playback of a keyed record must conflict, got %v", err)
			}
			var count int64
			must(t, db.Table("knowledge_trash_records").
				Where("operation_id IN ?", []string{"keyed-request"}).Count(&count).Error)
			if count != 1 {
				t.Fatal("cross-key conflict created or duplicated a record", count)
			}
		})
	}
}
