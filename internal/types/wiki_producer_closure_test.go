package types

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/journal"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/wikiref"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func createProducerClosureProvenanceTable(t *testing.T, db *gorm.DB) {
	t.Helper()
	require.NoError(t, db.Exec(`CREATE TABLE wiki_mcp_provenance(
page_id VARCHAR(36) PRIMARY KEY,
tenant_id BIGINT NOT NULL,
knowledge_base_id VARCHAR(36) NOT NULL,
page_sha256 VARCHAR(64) NOT NULL,
dependency_sha256 VARCHAR(64) NOT NULL,
source_versions TEXT NOT NULL)`).Error)
}

func insertProvenanceRow(
	t *testing.T, db *gorm.DB, pageID string, tenant uint64, kb, pageSHA, depSHA, sourceVersions string,
) {
	t.Helper()
	require.NoError(t, db.Exec(`INSERT INTO wiki_mcp_provenance
(page_id,tenant_id,knowledge_base_id,page_sha256,dependency_sha256,source_versions)
VALUES(?,?,?,?,?,?)`, pageID, tenant, kb, pageSHA, depSHA, sourceVersions).Error)
}

func signManualPageForTest(page *WikiPage) (string, string, string) {
	pageSHA := wikiClosurePageDigest(page)
	manualVer := wikiClosureManualVersion(page)
	values := map[string]string{wikiref.ManualProofKey: manualVer}
	raw, _ := json.Marshal(values)
	return pageSHA, wikiClosureDigest(values), string(raw)
}

func TestWikiProducerClosureNoHoldDefenseAndSiblingIsolation(t *testing.T) {
	hexLive := strings.Repeat("1", 64)
	hexTrash := strings.Repeat("2", 64)

	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db := assetReadFixtureBackend(t, backend)
			createProducerClosureProvenanceTable(t, db)

			// Broad page sealed over {live, trash} with source_refs=["live"] ONLY,
			// and NO knowledge_asset_wiki_holds row (defense-in-depth).
			broad := &WikiPage{
				ID: "broad-no-hold", TenantID: 1, KnowledgeBaseID: "kb", Slug: "concept/broad",
				Title: "Broad", Content: "SECRET_TRASH_DERIVED", PageType: WikiPageTypeConcept,
				Status: WikiPageStatusPublished, Version: 1, SourceRefs: StringArray{"live"},
				LastEditSource: WikiEditSourcePipeline,
			}
			sibling := &WikiPage{
				ID: "healthy-live", TenantID: 1, KnowledgeBaseID: "kb", Slug: "concept/live",
				Title: "Live", Content: "HEALTHY_LIVE_ONLY", PageType: WikiPageTypeConcept,
				Status: WikiPageStatusPublished, Version: 1, SourceRefs: StringArray{"live"},
				LastEditSource: WikiEditSourcePipeline,
			}
			unsealed := &WikiPage{
				ID: "legacy-unsealed", TenantID: 1, KnowledgeBaseID: "kb", Slug: "concept/legacy",
				Title: "Legacy", Content: "UNSEALED_LIVE", PageType: WikiPageTypeConcept,
				Status: WikiPageStatusPublished, Version: 1, SourceRefs: StringArray{"live"},
			}
			for _, p := range []*WikiPage{broad, sibling, unsealed} {
				require.NoError(t, db.Create(p).Error)
			}
			insertProvenanceRow(t, db, broad.ID, 1, "kb", hexLive, hexTrash,
				`{"live":"`+hexLive+`","trash":"`+hexTrash+`"}`)
			insertProvenanceRow(t, db, sibling.ID, 1, "kb", hexLive, hexLive,
				`{"live":"`+hexLive+`"}`)

			// Trash "trash" lifecycle without inserting any wiki hold row.
			require.NoError(t, db.Create(&journal.Record{
				TenantID: 1, KnowledgeID: "trash", State: assetlifecycle.Trashed, Version: 1,
			}).Error)

			var count int64
			require.NoError(t, db.Model(&WikiPage{}).Where("knowledge_base_id='kb'").Count(&count).Error)
			require.EqualValues(t, 2, count, "broad sealed page must be excluded from COUNT without affecting siblings")

			var pages []*WikiPage
			require.NoError(t, db.Where("knowledge_base_id='kb'").Order("id").Find(&pages).Error)
			require.Len(t, pages, 2)
			require.Equal(t, []string{"healthy-live", "legacy-unsealed"}, []string{pages[0].ID, pages[1].ID})

			// Direct CheckAssetWikiPageRead defense-in-depth must also reject broad page.
			require.ErrorIs(t, CheckAssetWikiPageRead(db, broad), ErrAssetNotVisible)
			require.NoError(t, CheckAssetWikiPageRead(db, sibling))
			require.NoError(t, CheckAssetWikiPageRead(db, unsealed))
		})
	}
}

func TestWikiProducerClosureGrammarAndTamperMatrix(t *testing.T) {
	hexA := strings.Repeat("a", 64)
	hexB := strings.Repeat("b", 64)
	overASCII := strings.Repeat("k", wikiref.ProducerSourceIDMaxBytes+1)
	overUTF8 := strings.Repeat("汉", 13) // 39 UTF-8 bytes
	oversized := `{"live":"` + hexA + `"}` + strings.Repeat(" ", wikiref.ProducerSourcesMaxBytes)

	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db := assetReadFixtureBackend(t, backend)
			createProducerClosureProvenanceTable(t, db)
			require.NoError(t, db.Exec(`INSERT INTO knowledge_bases(id,tenant_id) VALUES('other-kb',1),('t2-kb',2)`).Error)
			require.NoError(t, db.Exec(`INSERT INTO knowledges
(id,tenant_id,knowledge_base_id,type,title,parse_status,enable_status,metadata,custom_metadata)
VALUES('other-kb-doc',1,'other-kb','file','other','completed','enabled','{}','{}'),
('t2-doc',2,'t2-kb','file','t2','completed','enabled','{}','{}')`).Error)

			healthy := &WikiPage{
				ID: "healthy", TenantID: 1, KnowledgeBaseID: "kb", Slug: "concept/healthy",
				Title: "Healthy", Content: "OK", PageType: WikiPageTypeConcept,
				Status: WikiPageStatusPublished, Version: 1, SourceRefs: StringArray{"live"},
				LastEditSource: WikiEditSourcePipeline,
			}
			require.NoError(t, db.Create(healthy).Error)
			insertProvenanceRow(t, db, healthy.ID, 1, "kb", hexA, hexA, `{"live":"`+hexA+`"}`)

			type badCase struct {
				id       string
				page     *WikiPage
				mpTenant uint64
				mpKB     string
				pageSHA  string
				depSHA   string
				raw      string
			}
			makePage := func(id string, editSource, editor string, refs StringArray) *WikiPage {
				return &WikiPage{
					ID: id, TenantID: 1, KnowledgeBaseID: "kb", Slug: "concept/" + id,
					Title: id, Content: "BAD_" + id, PageType: WikiPageTypeConcept,
					Status: WikiPageStatusPublished, Version: 1, SourceRefs: refs,
					LastEditSource: editSource, LastEditorID: editor,
				}
			}

			forgedManual := makePage("forged-manual-body", WikiEditSourceUser, "u1", nil)
			badPageSHA, badDepSHA, badManualRaw := signManualPageForTest(forgedManual)
			// Tamper content after signing (wrong PageSHA256 / manual version).
			forgedManual.Content = "TAMPERED_A_PLAINTEXT"

			pipelineManual := makePage("pipeline-manual-key", WikiEditSourcePipeline, "", StringArray{"live"})
			pipeSHA, pipeDep, pipeRaw := signManualPageForTest(pipelineManual)

			cases := []badCase{
				{id: "malformed", page: makePage("malformed", WikiEditSourcePipeline, "", StringArray{"live"}), mpTenant: 1, mpKB: "kb", pageSHA: hexA, depSHA: hexA, raw: `{"live":"` + hexA},
				{id: "empty-obj", page: makePage("empty-obj", WikiEditSourcePipeline, "", StringArray{"live"}), mpTenant: 1, mpKB: "kb", pageSHA: hexA, depSHA: hexA, raw: `{}`},
				{id: "array-json", page: makePage("array-json", WikiEditSourcePipeline, "", StringArray{"live"}), mpTenant: 1, mpKB: "kb", pageSHA: hexA, depSHA: hexA, raw: `["live"]`},
				{id: "dup-literal", page: makePage("dup-literal", WikiEditSourcePipeline, "", StringArray{"live"}), mpTenant: 1, mpKB: "kb", pageSHA: hexA, depSHA: hexA, raw: `{"live":"` + hexA + `","live":"` + hexB + `"}`},
				{id: "dup-escaped", page: makePage("dup-escaped", WikiEditSourcePipeline, "", StringArray{"live"}), mpTenant: 1, mpKB: "kb", pageSHA: hexA, depSHA: hexA, raw: `{"\u006cive":"` + hexA + `","live":"` + hexB + `"}`},
				{id: "oversized", page: makePage("oversized", WikiEditSourcePipeline, "", StringArray{"live"}), mpTenant: 1, mpKB: "kb", pageSHA: hexA, depSHA: hexA, raw: oversized},
				{id: "over-ascii-key", page: makePage("over-ascii-key", WikiEditSourcePipeline, "", StringArray{"live"}), mpTenant: 1, mpKB: "kb", pageSHA: hexA, depSHA: hexA, raw: `{"` + overASCII + `":"` + hexA + `"}`},
				{id: "over-utf8-key", page: makePage("over-utf8-key", WikiEditSourcePipeline, "", StringArray{"live"}), mpTenant: 1, mpKB: "kb", pageSHA: hexA, depSHA: hexA, raw: `{"` + overUTF8 + `":"` + hexA + `"}`},
				{id: "upper-hex", page: makePage("upper-hex", WikiEditSourcePipeline, "", StringArray{"live"}), mpTenant: 1, mpKB: "kb", pageSHA: hexA, depSHA: hexA, raw: `{"live":"` + strings.Repeat("A", 64) + `"}`},
				{id: "null-val", page: makePage("null-val", WikiEditSourcePipeline, "", StringArray{"live"}), mpTenant: 1, mpKB: "kb", pageSHA: hexA, depSHA: hexA, raw: `{"live":null}`},
				{id: "unknown-id", page: makePage("unknown-id", WikiEditSourcePipeline, "", StringArray{"live"}), mpTenant: 1, mpKB: "kb", pageSHA: hexA, depSHA: hexA, raw: `{"live":"` + hexA + `","missing-id":"` + hexB + `"}`},
				{id: "cross-kb-id", page: makePage("cross-kb-id", WikiEditSourcePipeline, "", StringArray{"live"}), mpTenant: 1, mpKB: "kb", pageSHA: hexA, depSHA: hexA, raw: `{"live":"` + hexA + `","other-kb-doc":"` + hexB + `"}`},
				{id: "cross-tenant-id", page: makePage("cross-tenant-id", WikiEditSourcePipeline, "", StringArray{"live"}), mpTenant: 1, mpKB: "kb", pageSHA: hexA, depSHA: hexA, raw: `{"live":"` + hexA + `","t2-doc":"` + hexB + `"}`},
				{id: "mp-tenant-mismatch", page: makePage("mp-tenant-mismatch", WikiEditSourcePipeline, "", StringArray{"live"}), mpTenant: 2, mpKB: "kb", pageSHA: hexA, depSHA: hexA, raw: `{"live":"` + hexA + `"}`},
				{id: "mp-kb-mismatch", page: makePage("mp-kb-mismatch", WikiEditSourcePipeline, "", StringArray{"live"}), mpTenant: 1, mpKB: "other-kb", pageSHA: hexA, depSHA: hexA, raw: `{"live":"` + hexA + `"}`},
				{id: "mixed-manual-key", page: makePage("mixed-manual-key", WikiEditSourceUser, "u1", nil), mpTenant: 1, mpKB: "kb", pageSHA: hexA, depSHA: hexA, raw: `{"` + wikiref.ManualProofKey + `":"` + hexA + `","live":"` + hexB + `"}`},
				{id: "forged-manual-body", page: forgedManual, mpTenant: 1, mpKB: "kb", pageSHA: badPageSHA, depSHA: badDepSHA, raw: badManualRaw},
				{id: "pipeline-manual-key", page: pipelineManual, mpTenant: 1, mpKB: "kb", pageSHA: pipeSHA, depSHA: pipeDep, raw: pipeRaw},
			}
			for _, tc := range cases {
				require.NoError(t, db.Create(tc.page).Error)
				insertProvenanceRow(t, db, tc.id, tc.mpTenant, tc.mpKB, tc.pageSHA, tc.depSHA, tc.raw)
			}

			// Every single negative row MUST be excluded from SQL COUNT and Find,
			// while healthy sibling remains readable (per-page denial, no cast crash).
			var count int64
			require.NoError(t, db.Model(&WikiPage{}).Where("knowledge_base_id='kb'").Count(&count).Error)
			require.EqualValues(t, 1, count)

			var found []*WikiPage
			require.NoError(t, db.Where("knowledge_base_id='kb'").Find(&found).Error)
			require.Len(t, found, 1)
			require.Equal(t, healthy.ID, found[0].ID)

			for _, tc := range cases {
				require.ErrorIs(t, CheckAssetWikiPageRead(db, tc.page), ErrAssetNotVisible, "case=%s", tc.id)
			}
			require.NoError(t, CheckAssetWikiPageRead(db, healthy))
		})
	}
}

func TestWikiProducerClosureManualExactPinAndMutationTOCTOURegression(t *testing.T) {
	db := assetReadFixture(t)
	createProducerClosureProvenanceTable(t, db)

	manual := &WikiPage{
		ID: "manual-valid", TenantID: 1, KnowledgeBaseID: "kb", Slug: "concept/manual-valid",
		Title: "Human Guide", Content: "Genuine human prose <a>&\"汉\"</a>",
		Summary: "Manual summary", PageType: WikiPageTypeConcept, Status: WikiPageStatusPublished,
		Aliases: StringArray{"HumanAlias"}, OutLinks: StringArray{}, PageMetadata: JSON(`{"k":"v"}`),
		Version: 1, LastEditSource: WikiEditSourceUser, LastEditorID: "owner",
	}
	require.NoError(t, db.Create(manual).Error)
	// Reload hydrated row to match stored JSON/timestamp types before signing.
	var stored WikiPage
	require.NoError(t, db.Raw("SELECT * FROM wiki_pages WHERE id=?", manual.ID).Scan(&stored).Error)
	pSHA, dSHA, raw := signManualPageForTest(&stored)
	insertProvenanceRow(t, db, stored.ID, 1, "kb", pSHA, dSHA, raw)

	var count int64
	require.NoError(t, db.Model(&WikiPage{}).Where("knowledge_base_id='kb'").Count(&count).Error)
	require.EqualValues(t, 1, count)

	var pages []*WikiPage
	require.NoError(t, db.Where("knowledge_base_id='kb'").Find(&pages).Error)
	require.Len(t, pages, 1)
	require.Equal(t, manual.ID, pages[0].ID)
	require.NoError(t, CheckAssetWikiPageRead(db, pages[0]))

	// Deterministic TOCTOU regression: mutate wiki_pages.content AFTER
	// single-statement verification inside Build() and BEFORE outer COUNT/Find.
	// Emitted SQL MUST reject the mutated row via physical cell/row pin -> 0 COUNT.
	t.Run("mutation_between_verify_and_outer_query_yields_zero_count", func(t *testing.T) {
		mutated := false
		prev := wikiManualClosureAfterVerifyHook
		wikiManualClosureAfterVerifyHook = func(context.Context) error {
			if mutated {
				return nil
			}
			mutated = true
			return db.Exec("UPDATE wiki_pages SET content='INJECTED_AFTER_VERIFY' WHERE id=?", manual.ID).Error
		}
		t.Cleanup(func() { wikiManualClosureAfterVerifyHook = prev })

		var c int64
		require.NoError(t, db.Model(&WikiPage{}).Where("knowledge_base_id='kb'").Count(&c).Error)
		require.True(t, mutated)
		require.Zero(t, c, "post-verify row mutation must never leak COUNT grant")

		var got []*WikiPage
		require.NoError(t, db.Where("knowledge_base_id='kb'").Find(&got).Error)
		require.Empty(t, got)
	})

	// Restore valid content and test seal mutation between verify and outer query.
	t.Run("seal_mutation_between_verify_and_outer_query_yields_zero_count", func(t *testing.T) {
		require.NoError(t, db.Exec("UPDATE wiki_pages SET content=? WHERE id=?", stored.Content, manual.ID).Error)
		mutated := false
		prev := wikiManualClosureAfterVerifyHook
		wikiManualClosureAfterVerifyHook = func(context.Context) error {
			if mutated {
				return nil
			}
			mutated = true
			return db.Exec("UPDATE wiki_mcp_provenance SET page_sha256=? WHERE page_id=?",
				strings.Repeat("0", 64), manual.ID).Error
		}
		t.Cleanup(func() { wikiManualClosureAfterVerifyHook = prev })

		var c int64
		require.NoError(t, db.Model(&WikiPage{}).Where("knowledge_base_id='kb'").Count(&c).Error)
		require.True(t, mutated)
		require.Zero(t, c, "post-verify seal mutation must never leak COUNT grant")
	})
}

func TestWikiProducerClosureManualOverflowProducesBudgetError(t *testing.T) {
	db := assetReadFixture(t)
	createProducerClosureProvenanceTable(t, db)
	hexA := strings.Repeat("a", 64)
	for i := 0; i < wikiManualClosureCandidateLimit+1; i++ {
		id := fmt.Sprintf("man-%04d", i)
		require.NoError(t, db.Exec(`INSERT INTO wiki_pages
(id,tenant_id,knowledge_base_id,slug,title,page_type,status,content,summary,aliases,source_refs,chunk_refs,out_links,page_metadata,version,last_edit_source,last_editor_id)
VALUES(?,1,'kb',?,?,'concept','published','body','sum','[]','[]','[]','[]','{}',1,'user','u1')`,
			id, "concept/"+id, id).Error)
		insertProvenanceRow(t, db, id, 1, "kb", hexA, hexA, `{"`+wikiref.ManualProofKey+`":"`+hexA+`"}`)
	}
	var count int64
	err := db.Model(&WikiPage{}).Where("knowledge_base_id='kb'").Count(&count).Error
	require.Error(t, err)
	require.True(t, WikiMetadataReadBudgetOnly(err), "exceeding manual candidate bound must return typed budget error, got %v", err)
}

func TestWikiProducerClosureObservationLedgerRecordsAllSealedSources(t *testing.T) {
	hexA := strings.Repeat("a", 64)
	hexB := strings.Repeat("b", 64)
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db := assetReadFixtureBackend(t, backend)
			createProducerClosureProvenanceTable(t, db)
			require.NoError(t, db.Exec(`INSERT INTO knowledges
(id,tenant_id,knowledge_base_id,type,title,parse_status,enable_status,metadata,custom_metadata)
VALUES('live2',1,'kb','file','live2','completed','enabled','{}','{}')`).Error)

			page := &WikiPage{
				ID: "broad-obs", TenantID: 1, KnowledgeBaseID: "kb", Slug: "concept/obs",
				Title: "Obs", Content: "Body", PageType: WikiPageTypeConcept,
				Status: WikiPageStatusPublished, Version: 1, SourceRefs: StringArray{"live"},
				LastEditSource: WikiEditSourcePipeline,
			}
			require.NoError(t, db.Create(page).Error)
			insertProvenanceRow(t, db, page.ID, 1, "kb", hexA, hexB,
				`{"live":"`+hexA+`","live2":"`+hexB+`"}`)

			ctx := WithLegacyReadScope(context.Background())
			var found WikiPage
			require.NoError(t, db.WithContext(ctx).Where("id=?", page.ID).First(&found).Error)
			require.NoError(t, CheckAssetObservedVersions(db.WithContext(ctx)))

			// Simulate concurrent revocation/trash+restore of live2 (present ONLY in
			// source_versions, not source_refs) before response commit.
			require.NoError(t, db.Create(&journal.Record{
				TenantID: 1, KnowledgeID: "live2", State: assetlifecycle.Active, Version: 2,
			}).Error)
			require.ErrorIs(t, CheckAssetObservedVersions(db.WithContext(ctx)), ErrAssetTaskSuperseded)
		})
	}
}

func TestWikiProducerClosureCatalogErrorsRecursionAndBrokenSchema(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			db := assetReadFixtureBackend(t, backend)
			injected := errors.New("synthetic producer closure catalog error")
			require.NoError(t, db.Callback().Row().Before("gorm:row").Register("test:closure_cat_err", func(tx *gorm.DB) {
				q := tx.Statement.SQL.String()
				if strings.Contains(q, "to_regclass") || strings.Contains(q, "sqlite_schema") {
					_ = tx.AddError(injected)
				}
			}))
			var count int64
			err := db.Model(&WikiPage{}).Where("knowledge_base_id='kb'").Count(&count).Error
			require.ErrorIs(t, err, injected)
			require.NoError(t, db.Callback().Row().Remove("test:closure_cat_err"))

			// Context cancellation propagates cleanly.
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			err = db.WithContext(ctx).Model(&WikiPage{}).Where("knowledge_base_id='kb'").Count(&count).Error
			require.ErrorIs(t, err, context.Canceled)

			// Recursion guard rejects re-entry when internal context marker is set.
			internalCtx := context.WithValue(context.Background(), wikiProducerClosureInternalKey{}, true)
			err = db.WithContext(internalCtx).Model(&WikiPage{}).Where("knowledge_base_id='kb'").Count(&count).Error
			require.ErrorIs(t, err, ErrAssetNotVisible)

			// Broken wiki_mcp_provenance schema (table exists, missing required columns) fails loudly.
			require.NoError(t, db.Exec("CREATE TABLE wiki_mcp_provenance(page_id TEXT PRIMARY KEY)").Error)
			err = db.Model(&WikiPage{}).Where("knowledge_base_id='kb'").Count(&count).Error
			require.Error(t, err)
		})
	}
}
