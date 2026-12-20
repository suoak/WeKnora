package types

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Tencent/WeKnora/internal/assetlifecycle/wikiref"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func TestWikiProducerAbsentRowDoesNotHideCloseFailure(t *testing.T) {
	require.True(t, wikiProducerNoRowsOnly(errors.Join(sql.ErrNoRows, nil)))
	require.False(t, wikiProducerNoRowsOnly(errors.Join(sql.ErrNoRows, errors.New("close failed"))))
	require.False(t, wikiProducerNoRowsOnly(errors.Join(sql.ErrNoRows, context.Canceled)))
	require.False(t, wikiProducerNoRowsOnly(nil))
}

func TestWikiProducerManualStatementFiltersPreserveConjunction(t *testing.T) {
	for _, tc := range []struct {
		name string
		expr clause.Expression
		want int
	}{
		{"bound conjunction", clause.Expr{SQL: "tenant_id=? AND knowledge_base_id = ? AND slug=?", Vars: []any{uint64(1), "kb", "s"}}, 2},
		{"literal", clause.Expr{SQL: "knowledge_base_id='kb'"}, 1},
		{"qualified", clause.Expr{SQL: `"wp"."tenant_id"=?`, Vars: []any{1}}, 1},
		{"foreign alias", clause.Expr{SQL: "other.tenant_id=?", Vars: []any{1}}, 0},
		{"or raw", clause.Expr{SQL: "tenant_id=? OR tenant_id=?", Vars: []any{1, 2}}, 0},
		{"or clauses", clause.Where{Exprs: []clause.Expression{clause.Eq{Column: "tenant_id", Value: 1}, clause.Or(clause.Eq{Column: "tenant_id", Value: 2})}}, 0},
		{"not", clause.Not(clause.Eq{Column: "tenant_id", Value: 1}), 0},
		{"partial expression", clause.Expr{SQL: "tenant_id=? AND (knowledge_base_id=? OR knowledge_base_id=?)", Vars: []any{1, "kb", "other"}}, 0},
		{"slice equality", clause.Eq{Column: "tenant_id", Value: []int{1, 2}}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stmt := &gorm.Statement{Clauses: map[string]clause.Clause{"WHERE": {Expression: tc.expr}}}
			require.Len(t, wikiManualStatementFilters(stmt, "wp"), tc.want)
		})
	}
}

// Private fixture for the two PG manual-closure tests: the shared AutoMigrate
// fixture emits the WikiPage JSON tags as json, while the formal migrations
// define the seven JSONB columns required by WikiAssetMetadataSQLReady.
func wikiProducerManualClosureFixture(t *testing.T, backend string) *gorm.DB {
	t.Helper()
	db := assetReadFixtureBackend(t, backend)
	if backend == "postgres" {
		require.NoError(t, db.AutoMigrate(&TaskPendingOp{}, &WikiFolder{}))
		// Complete the structural relations referenced by the full deferred
		// metadata predicate. No source epoch or attestation is fabricated.
		require.NoError(t, db.Exec(`CREATE TABLE document_access_epochs (
 knowledge_id VARCHAR(36) PRIMARY KEY,
 generation BIGINT NOT NULL CHECK (generation > 0),
 incarnation VARCHAR(32) NOT NULL CHECK (length(incarnation) = 32)
)`).Error)
		for _, column := range wikiPublishedJSONColumns {
			require.NoError(t, db.Exec(`ALTER TABLE wiki_pages ALTER COLUMN "`+column+`" TYPE jsonb USING "`+
				column+`"::jsonb`).Error)
		}
	}
	createProducerClosureProvenanceTable(t, db)
	if backend == "postgres" {
		ready, err := WikiAssetMetadataSQLReady(db)
		require.NoError(t, err)
		require.True(t, ready)
		predicate, err := WikiAssetMetadataReadPredicate(db, "p")
		require.NoError(t, err)
		// Planning the actual predicate resolves every table/column before
		// the count or growth assertion begins; EXPLAIN returns no page body.
		rows, err := db.Raw("EXPLAIN SELECT 1 FROM wiki_pages p WHERE ?", predicate).Rows()
		require.NoError(t, err)
		require.NoError(t, rows.Close())
	}
	return db
}

func TestWikiProducerNarrowCountIgnoresUnrelatedManualCandidates(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db := wikiProducerManualClosureFixture(t, backend)
			manual := &WikiPage{ID: "current-manual", TenantID: 1, KnowledgeBaseID: "kb", Slug: "current",
				Title: "Current", Content: "Human prose", PageType: WikiPageTypeConcept, Status: WikiPageStatusPublished,
				Version: 1, LastEditSource: WikiEditSourceUser, LastEditorID: "owner"}
			require.NoError(t, db.Create(manual).Error)
			var stored WikiPage
			require.NoError(t, db.Raw("SELECT * FROM wiki_pages WHERE id=?", manual.ID).Scan(&stored).Error)
			pSHA, dSHA, raw := signManualPageForTest(&stored)
			insertProvenanceRow(t, db, stored.ID, 1, "kb", pSHA, dSHA, raw)
			for i := 0; i <= wikiManualClosureCandidateLimit; i++ {
				for _, scope := range []struct {
					tenant uint64
					kb     string
				}{{2, "kb"}, {1, "other-kb"}} {
					id := fmt.Sprintf("unrelated-%d-%s-%03d", scope.tenant, scope.kb, i)
					require.NoError(t, db.Exec(`INSERT INTO wiki_pages
(id,tenant_id,knowledge_base_id,slug,title,page_type,status,version,last_edit_source,last_editor_id,source_refs,chunk_refs)
VALUES(?,?,?, ?,?,'concept','published',1,'user','owner','[]','[]')`, id, scope.tenant, scope.kb, id, id).Error)
					insertProvenanceRow(t, db, id, scope.tenant, scope.kb, pSHA, dSHA, raw)
				}
			}
			var count int64
			require.NoError(t, db.Model(&WikiPage{}).Where("tenant_id=? AND knowledge_base_id=?", 1, "kb").Count(&count).Error)
			require.EqualValues(t, 1, count)
		})
	}
}

func TestWikiProducerNullableOwnershipRefusesCount(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db := assetReadFixtureBackend(t, backend)
			require.NoError(t, db.Exec(`CREATE TABLE wiki_mcp_provenance(page_id TEXT,tenant_id BIGINT,
knowledge_base_id TEXT,page_sha256 TEXT,dependency_sha256 TEXT,source_versions TEXT)`).Error)
			hex := strings.Repeat("a", 64)
			for _, column := range []string{"tenant_id", "knowledge_base_id"} {
				id := "null-" + column
				require.NoError(t, db.Create(&WikiPage{ID: id, TenantID: 1, KnowledgeBaseID: "kb", Slug: id,
					SourceRefs: StringArray{"live"}, Version: 1, LastEditSource: WikiEditSourcePipeline}).Error)
				insertProvenanceRow(t, db, id, 1, "kb", hex, hex, `{"live":"`+hex+`"}`)
				require.NoError(t, db.Exec("UPDATE wiki_mcp_provenance SET "+column+"=NULL WHERE page_id=?", id).Error)
			}
			var count int64
			require.NoError(t, db.Model(&WikiPage{}).Where("tenant_id=? AND knowledge_base_id=?", 1, "kb").Count(&count).Error)
			require.Zero(t, count)
		})
	}
}

func TestWikiProducerProvenancePayloadBoundBeforeTransport(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db := assetReadFixtureBackend(t, backend)
			createProducerClosureProvenanceTable(t, db)
			hex := strings.Repeat("a", 64)
			insertProvenanceRow(t, db, "oversized", 1, "kb", hex, hex, strings.Repeat(" ", wikiref.ProducerSourcesMaxBytes+1))
			clean, err := cleanProducerClosureDB(db, context.Background())
			require.NoError(t, err)
			row, err := loadWikiProvenanceByPageID(clean, "oversized")
			require.ErrorIs(t, err, ErrAssetNotVisible)
			require.Nil(t, row)
			row, err = loadWikiProvenanceByPageID(clean, "absent")
			require.NoError(t, err)
			require.Nil(t, row)
		})
	}
}

func TestWikiProducerManualSealGrowthStopsBeforeHydration(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db := wikiProducerManualClosureFixture(t, backend)
			manual := &WikiPage{ID: "growing-seal", TenantID: 1, KnowledgeBaseID: "kb", Slug: "growth",
				Version: 1, LastEditSource: WikiEditSourceUser, LastEditorID: "owner"}
			require.NoError(t, db.Create(manual).Error)
			var stored WikiPage
			require.NoError(t, db.Raw("SELECT * FROM wiki_pages WHERE id=?", manual.ID).Scan(&stored).Error)
			pSHA, dSHA, raw := signManualPageForTest(&stored)
			insertProvenanceRow(t, db, manual.ID, 1, "kb", pSHA, dSHA, raw)
			mutated := false
			const callback = "test:producer_seal_growth"
			require.NoError(t, db.Callback().Row().Before("gorm:row").Register(callback, func(tx *gorm.DB) {
				query := tx.Statement.SQL.String()
				if mutated || !strings.Contains(query, "mp.dependency_sha256,mp.source_versions,") {
					return
				}
				mutated = true
				require.EqualValues(t, len(raw), tx.Statement.Vars[len(tx.Statement.Vars)-1], "hydration must use the reserved seal size")
				require.NoError(t, db.Exec("UPDATE wiki_mcp_provenance SET source_versions=? WHERE page_id=?", raw+strings.Repeat(" ", 4096), manual.ID).Error)
			}))
			t.Cleanup(func() { require.NoError(t, db.Callback().Row().Remove(callback)) })
			var count int64
			err := db.Model(&WikiPage{}).Where("tenant_id=? AND knowledge_base_id=?", 1, "kb").Count(&count).Error
			require.True(t, mutated)
			require.True(t, WikiMetadataReadBudgetOnly(err), "growth must fail with a budget error, got %v", err)
		})
	}
}

func TestWikiProducerManualPinsChargeCumulativeEncodedBudget(t *testing.T) {
	db := assetReadFixture(t)
	createProducerClosureProvenanceTable(t, db)
	manual := &WikiPage{ID: "encoded-budget", TenantID: 1, KnowledgeBaseID: "kb", Slug: "encoded",
		Version: 1, LastEditSource: WikiEditSourceUser, LastEditorID: "owner"}
	require.NoError(t, db.Create(manual).Error)
	var stored WikiPage
	require.NoError(t, db.Raw("SELECT * FROM wiki_pages WHERE id=?", manual.ID).Scan(&stored).Error)
	pSHA, dSHA, raw := signManualPageForTest(&stored)
	insertProvenanceRow(t, db, manual.ID, 1, "kb", pSHA, dSHA, raw)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		return WithWikiAssetMetadataSnapshot(context.Background(), tx, func(ctx context.Context) error {
			owner := ctx.Value(wikiMetadataSnapshotKey{}).(*wikiMetadataSnapshot)
			owner.budget.encoded = wikiMetadataEncodedLimit - int64(len(raw))
			hydrated := false
			const callback = "test:producer_encoded_reservation"
			require.NoError(t, tx.Callback().Row().Before("gorm:row").Register(callback, func(read *gorm.DB) {
				if strings.Contains(read.Statement.SQL.String(), "mp.dependency_sha256,mp.source_versions,") {
					hydrated = true
				}
			}))
			defer func() { require.NoError(t, tx.Callback().Row().Remove(callback)) }()
			var count int64
			err := tx.WithContext(ctx).Model(&WikiPage{}).Where("tenant_id=? AND knowledge_base_id=?", 1, "kb").Count(&count).Error
			require.True(t, WikiMetadataReadBudgetOnly(err), "pin reservation must respect the cumulative budget, got %v", err)
			require.False(t, hydrated, "reservation must fail before payload/seal transport")
			return nil
		})
	}))
}

// Execute the generated predicates on real backend connections. PG rejects
// invalid UTF-8 at text input, while SQLite must explicitly refuse its bytes.
func TestWikiProducerUnicodeBackendDifferential(t *testing.T) {
	hex := strings.Repeat("a", 64)
	cases := []string{`{"normal":"` + hex + `"}`, `{"😀":"` + hex + `"}`,
		`{"\\u0000":"` + hex + `"}`, `{"\\ud800":"` + hex + `"}`,
		`{"\u0000":"` + hex + `"}`, `{"\uD800":"` + hex + `"}`, `{"\uDC00":"` + hex + `"}`,
		`{"\uD83D\uDE00":"` + hex + `"}`, `{"\\\uD800":"` + hex + `"}`}
	for _, bytes := range [][]byte{{0}, {0x80}, {0xc2}, {0xc0, 0xaf}, {0xe0, 0x80, 0x80},
		{0xed, 0xa0, 0x80}, {0xf0, 0x80, 0x80, 0x80}, {0xf4, 0x90, 0x80, 0x80}, {0xf5, 0x80, 0x80, 0x80},
		{0xe2, 0x82}, {0xc2, 0x41}, {0xff}} {
		cases = append(cases, `{"`+string(bytes)+`":"`+hex+`"}`)
	}
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db := assetReadFixtureBackend(t, backend)
			clean, err := cleanProducerClosureDB(db, context.Background())
			require.NoError(t, err)
			soft, err := wikiProducerSoftJSONCapability(clean)
			require.NoError(t, err)
			if !soft {
				t.Skip("requires soft JSON capability")
			}
			predicate, err := wikiref.ProducerSourcesValidSQL(backend, "mp", true)
			require.NoError(t, err)
			for i, raw := range cases {
				t.Run(fmt.Sprint(i), func(t *testing.T) {
					_, parseErr := wikiref.ParseProducerSources(raw)
					var valid bool
					err := wikiMetadataScanRow(clean, "SELECT ("+predicate+") FROM (SELECT CAST(? AS TEXT) AS source_versions) mp", []any{raw}, &valid)
					if backend == "postgres" && (!utf8.ValidString(raw) || strings.IndexByte(raw, 0) >= 0) {
						var pgErr *pgconn.PgError
						require.ErrorAs(t, err, &pgErr)
						require.Contains(t, []string{"22021", "22P05"}, pgErr.Code)
						return
					}
					require.NoError(t, err)
					require.Equal(t, parseErr == nil, valid, "raw hex %x", raw)
				})
			}
		})
	}
}
