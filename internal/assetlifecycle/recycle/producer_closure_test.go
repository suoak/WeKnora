package recycle

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/assetlifecycle/wikiref"
	"gorm.io/gorm"
)

func addProducerClosureTables(t *testing.T, db *gorm.DB) {
	t.Helper()
	must(t, db.Exec(`ALTER TABLE wiki_pages ADD COLUMN knowledge_base_id TEXT NOT NULL DEFAULT 'kb'`).Error)
	must(t, db.Exec(`CREATE TABLE wiki_mcp_provenance(
page_id VARCHAR(36) PRIMARY KEY,
tenant_id BIGINT NOT NULL,
knowledge_base_id VARCHAR(36) NOT NULL,
page_sha256 VARCHAR(64) NOT NULL,
dependency_sha256 VARCHAR(64) NOT NULL,
source_versions TEXT NOT NULL)`).Error)
}

func TestRetainWikiContributionsProducerClosureAndBoundedConservativeRetention(t *testing.T) {
	hexA := strings.Repeat("a", 64)
	hexB := strings.Repeat("b", 64)
	hexM := strings.Repeat("c", 64)
	overKey := strings.Repeat("k", wikiref.ProducerSourceIDMaxBytes+1)
	oversized := `{"doc2":"` + hexB + `"}` + strings.Repeat(" ", wikiref.ProducerSourcesMaxBytes)

	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db, cmd, _ := fixture(t, backend)
			addProducerClosureTables(t, db)

			insertPage := func(id, kb, refs string) {
				t.Helper()
				must(t, db.Exec(`INSERT INTO wiki_pages(id,tenant_id,knowledge_base_id,version,source_refs) VALUES(?,7,?,1,?)`,
					id, kb, refs).Error)
			}
			insertProv := func(pageID string, tenant uint64, kb, sourceVersions string) {
				t.Helper()
				must(t, db.Exec(`INSERT INTO wiki_mcp_provenance(page_id,tenant_id,knowledge_base_id,page_sha256,dependency_sha256,source_versions)
VALUES(?,?,?,?,?,?)`, pageID, tenant, kb, hexA, hexB, sourceVersions).Error)
			}

			// Broad sealed {doc, doc2} with narrow source_refs=[doc2] -> MUST hold.
			insertPage("broad-ab", "kb", `["doc2"]`)
			insertProv("broad-ab", 7, "kb", `{"doc":"`+hexA+`","doc2":"`+hexB+`"}`)

			// Independent doc2-only control -> MUST NOT hold.
			insertPage("control-b", "kb", `["doc2"]`)
			insertProv("control-b", 7, "kb", `{"doc2":"`+hexB+`"}`)

			// Genuine single-key manual seal -> MUST NOT hold.
			insertPage("manual-clean", "kb", `[]`)
			insertProv("manual-clean", 7, "kb", `{"`+wikiref.ManualProofKey+`":"`+hexM+`"}`)

			// Mixed manual-looking key + doc -> MUST hold (never skipped because of reserved key).
			insertPage("manual-mixed", "kb", `[]`)
			insertProv("manual-mixed", 7, "kb", `{"`+wikiref.ManualProofKey+`":"`+hexM+`","doc":"`+hexA+`"}`)

			// Mismatched tenant/KB provenance on candidate pages in kb -> MUST hold.
			insertPage("mismatch-tenant", "kb", `["doc2"]`)
			insertProv("mismatch-tenant", 99, "kb", `{"doc2":"`+hexB+`"}`)
			insertPage("mismatch-kb", "kb", `["doc2"]`)
			insertProv("mismatch-kb", 7, "other", `{"doc2":"`+hexB+`"}`)

			// Malformed / duplicate / empty / non-object / bad-value / long-key / oversized in kb -> MUST hold.
			for name, raw := range map[string]string{
				"malformed-kb":   `{"doc2":"` + hexB,
				"duplicate-kb":   `{"doc2":"` + hexA + `","doc2":"` + hexB + `"}`,
				"empty-kb":       `{}`,
				"array-kb":       `["doc2"]`,
				"bad-hex-kb":     `{"doc2":"not-hex"}`,
				"long-key-kb":    `{"` + overKey + `":"` + hexB + `"}`,
				"oversized-kb":   oversized,
				"escaped-nul-kb": `{"doc2\u0000":"` + hexB + `"}`,
				"lone-surrog-kb": `{"\uD800":"` + hexB + `"}`,
			} {
				insertPage(name, "kb", `["doc2"]`)
				insertProv(name, 7, "kb", raw)
			}

			// Malformed, oversized, and mismatched provenance in UNRELATED KB ('other') -> MUST NOT spuriously hold.
			insertPage("malformed-other-kb", "other", `["doc2"]`)
			insertProv("malformed-other-kb", 7, "other", `{"doc2":`)
			insertPage("oversized-other-kb", "other", `["doc2"]`)
			insertProv("oversized-other-kb", 7, "other", oversized)
			insertPage("mismatch-other-kb", "other", `["doc2"]`)
			insertProv("mismatch-other-kb", 99, "other", `{"doc2":"`+hexB+`"}`)

			_, err := New(db).Trash(context.Background(), cmd)
			must(t, err)

			var heldIDs []string
			must(t, db.Raw(`SELECT page_id FROM knowledge_asset_wiki_holds WHERE tenant_id=7 AND knowledge_id='doc' ORDER BY page_id`).
				Scan(&heldIDs).Error)

			wantHeld := map[string]bool{
				"broad-ab":        true,
				"manual-mixed":    true,
				"mismatch-tenant": true,
				"mismatch-kb":     true,
				"malformed-kb":    true,
				"duplicate-kb":    true,
				"empty-kb":        true,
				"array-kb":        true,
				"bad-hex-kb":      true,
				"long-key-kb":     true,
				"oversized-kb":    true,
				"escaped-nul-kb":  true,
				"lone-surrog-kb":  true,
			}
			gotHeld := map[string]bool{}
			for _, id := range heldIDs {
				gotHeld[id] = true
			}
			for id := range wantHeld {
				if !gotHeld[id] {
					t.Fatalf("expected hold on %s, got held=%v", id, heldIDs)
				}
			}
			for _, excluded := range []string{"control-b", "manual-clean", "malformed-other-kb", "oversized-other-kb", "mismatch-other-kb"} {
				if gotHeld[excluded] {
					t.Fatalf("unexpected hold on %s, got held=%v", excluded, heldIDs)
				}
			}

			// Verify Go fallback (used when PG < 16 lacks pg_input_is_valid) produces identical retention set.
			clean, err := cleanRecycleSession(db.WithContext(context.Background()))
			must(t, err)
			normalized, err := wikiref.KnowledgeIDSQL(clean.Name(), "source")
			must(t, err)
			sources, err := wikiref.SourceArraySQL(clean.Name(), "p")
			must(t, err)
			expand := `json_each(` + sources + `) source`
			if clean.Name() == "postgres" {
				expand = `jsonb_array_elements_text(` + sources + `) source(id)`
			}
			fallbackPages, err := retainWikiContributionsGoFallback(clean, 7, "kb", "doc",
				"EXISTS(SELECT 1 FROM "+expand+" WHERE "+normalized+"=?)")
			must(t, err)
			if len(fallbackPages) != len(wantHeld) {
				t.Fatalf("fallback retention count mismatch: got=%v want=%d", fallbackPages, len(wantHeld))
			}
			for _, p := range fallbackPages {
				if !wantHeld[p.ID] {
					t.Fatalf("unexpected fallback hold on %s", p.ID)
				}
			}
		})
	}
}

func TestRetainWikiContributionsPropagatesCatalogAndSchemaErrors(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			t.Run("catalog_error_not_suppressed", func(t *testing.T) {
				db, cmd, _ := fixture(t, backend)
				injected := errors.New("synthetic catalog failure")
				must(t, db.Callback().Row().Before("gorm:row").Register("test:recycle_catalog_err", func(tx *gorm.DB) {
					sqlText := tx.Statement.SQL.String()
					if strings.Contains(sqlText, "to_regclass") || strings.Contains(sqlText, "sqlite_schema") {
						_ = tx.AddError(injected)
					}
				}))
				_, err := New(db).Trash(context.Background(), cmd)
				if !errors.Is(err, injected) {
					t.Fatalf("expected catalog error propagation, got %v", err)
				}
			})

			t.Run("context_canceled", func(t *testing.T) {
				db, cmd, _ := fixture(t, backend)
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				_, err := New(db).Trash(ctx, cmd)
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("expected context.Canceled, got %v", err)
				}
			})

			t.Run("mismatched_provenance_columns_fail", func(t *testing.T) {
				db, cmd, _ := fixture(t, backend)
				// Table exists in catalog but lacks required columns -> must fail loudly.
				must(t, db.Exec(`CREATE TABLE wiki_mcp_provenance(page_id TEXT PRIMARY KEY)`).Error)
				_, err := New(db).Trash(context.Background(), cmd)
				if err == nil {
					t.Fatal("expected operational error when wiki_mcp_provenance exists with missing columns")
				}
			})

			t.Run("missing_and_ambiguous_probe_rows_error", func(t *testing.T) {
				db, _, _ := fixture(t, backend)
				clean, err := cleanRecycleSession(db.WithContext(context.Background()))
				must(t, err)
				if _, err := querySingleBool(clean, "SELECT 1 WHERE 1=0"); !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("expected sql.ErrNoRows on missing probe row, got %v", err)
				}
				if _, err := querySingleBool(clean, "SELECT 1 UNION ALL SELECT 1"); err == nil {
					t.Fatal("expected ambiguity error on multi-row probe result")
				}
			})

			t.Run("nil_rows_callback_returns_error_without_panic", func(t *testing.T) {
				db, _, _ := fixture(t, backend)
				must(t, db.Callback().Row().Replace("gorm:row", func(tx *gorm.DB) {
					tx.Statement.Dest = nil
				}))
				clean, err := cleanRecycleSession(db.WithContext(context.Background()))
				must(t, err)
				if _, err := querySingleBool(clean, "SELECT 1"); err == nil {
					t.Fatal("expected error when rows is nil")
				}
				if _, err := scanRetentionPages(clean, "SELECT id,version FROM wiki_pages"); err == nil {
					t.Fatal("expected error when scanRetentionPages rows is nil")
				}
			})
		})
	}
}
