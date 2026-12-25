package service

import (
	"bytes"
	"context"
	"os"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/perftrace"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func requireWikiOCRPostgres(t *testing.T) {
	t.Helper()
	if os.Getenv("WIKI_SELECTION_NATIVE_TEST") != "true" {
		if os.Getenv("REQUIRE_WIKI_OCR_LINEAGE_POSTGRES") == "1" {
			t.Fatal("isolated PostgreSQL is required")
		}
		t.Skip("requires isolated PostgreSQL")
	}
}

// Both the producer source closure and the final MCP output use the actual
// PostgreSQL proof pipeline. No model, private evidence or production DB.
func TestWikiOCRLineagePostgres(t *testing.T) {
	requireWikiOCRPostgres(t)
	for _, scenario := range []string{
		"valid_ocr", "unknown_kind", "caption_not_citable", "parent_not_citable", "missing", "wrong_tenant", "wrong_kb",
		"unrelated_document", "disabled", "deleted", "changed_content", "changed_version", "changed_kind",
		"source_disabled", "source_deleted", "source_revoked", "stale_seal", "concurrent_content",
	} {
		t.Run(scenario, func(t *testing.T) {
			f := prepareWikiSelectionFixture(t)
			addWikiSelectionDocument(t, f.DB, "ocr-other-doc", "web", "completed", "enabled")
			guarded, err := types.EnableAssetLifecycleGuards(types.EnableLegacyReadGuards(f.DB))
			require.NoError(t, err)
			f.DB = guarded
			ocr := &types.Chunk{
				ID:              "synthetic-ocr",
				TenantID:        1,
				KnowledgeBaseID: "public-two",
				KnowledgeID:     "public-two-doc",
				ChunkType:       types.ChunkTypeImageOCR,
				Content:         "Synthetic current scanned-page evidence",
				ContentRevision: 1,
				IsEnabled:       true,
			}
			switch scenario {
			case "unknown_kind":
				ocr.ChunkType = "unsupported_kind"
			case "caption_not_citable":
				ocr.ChunkType = types.ChunkTypeImageCaption
			case "parent_not_citable":
				ocr.ChunkType = types.ChunkTypeParentText
			case "wrong_tenant":
				ocr.TenantID, ocr.KnowledgeBaseID, ocr.KnowledgeID = 99, "public-kb", "public-doc"
			case "wrong_kb":
				ocr.KnowledgeBaseID, ocr.KnowledgeID = "private-home", "private-home-doc"
			case "unrelated_document":
				ocr.KnowledgeID = "ocr-other-doc"
			}
			if scenario != "missing" {
				require.NoError(t, f.DB.Create(ocr).Error)
			}
			if scenario == "disabled" {
				require.NoError(t, f.DB.Exec("UPDATE chunks SET is_enabled=false WHERE id=?", ocr.ID).Error)
			}
			if scenario == "deleted" {
				require.NoError(t, f.DB.Exec("UPDATE chunks SET deleted_at=CURRENT_TIMESTAMP WHERE id=?", ocr.ID).Error)
			}
			repo := repository.NewWikiPageRepository(f.DB)
			gen, _, err := repository.BeginWikiDocumentRefreshGeneration(context.Background(), repo, "public-two")
			require.NoError(t, err)
			gen, _ = repository.StartWikiInputTrace(gen, "public-two-doc")
			page := &types.WikiPage{
				ID:              "synthetic-ocr-page",
				TenantID:        1,
				KnowledgeBaseID: "public-two",
				Slug:            "concept/scanned-evidence",
				Title:           "Synthetic scanned evidence",
				Content:         "Synthetic approved text",
				Version:         1,
				Status:          types.WikiPageStatusPublished,
				PageType:        types.WikiPageTypeConcept,
				SourceRefs:      types.StringArray{"public-two-doc"},
				ChunkRefs:       types.StringArray{"public-two-chunk", ocr.ID},
			}
			require.NoError(t, repo.Create(gen, page))
			denied := true
			switch scenario {
			case "changed_content":
				require.NoError(t, f.DB.Exec("UPDATE chunks SET content='changed after seal' WHERE id=?", ocr.ID).Error)
			case "changed_version":
				require.NoError(
					t,
					f.DB.Exec(
						"UPDATE knowledges SET file_hash='synthetic-new-source-version' WHERE id='public-two-doc'",
					).Error,
				)
			case "changed_kind":
				require.NoError(t, f.DB.Exec("UPDATE chunks SET chunk_type='text' WHERE id=?", ocr.ID).Error)
			case "source_disabled":
				require.NoError(
					t,
					f.DB.Exec("UPDATE knowledges SET enable_status='disabled' WHERE id='public-two-doc'").Error,
				)
			case "source_deleted":
				require.NoError(
					t,
					f.DB.Exec("UPDATE knowledges SET deleted_at=CURRENT_TIMESTAMP WHERE id='public-two-doc'").Error,
				)
			case "source_revoked":
				require.NoError(t, f.DB.Exec(`INSERT INTO knowledge_asset_lifecycles
    (tenant_id,knowledge_id,state,version,updated_at) VALUES(1,'public-two-doc','revoked',1,CURRENT_TIMESTAMP)`).Error)
			case "stale_seal":
				require.NoError(
					t,
					f.DB.Exec(
						"UPDATE wiki_mcp_provenance SET page_sha256=repeat('0',64) WHERE page_id=?",
						page.ID,
					).Error,
				)
			case "concurrent_content": // Mutation is injected at the real post-lineage/output boundary below.
			default:
				denied = false
			}
			svc := publishedServiceM7(t, f)
			if scenario == "concurrent_content" {
				svc.Wiki = &wikiLineageOutputObserver{
					PersonalWikiStore: &repository.PersonalWikiStore{DB: f.DB},
					afterRead: func() {
						require.NoError(
							t,
							f.DB.Exec("UPDATE chunks SET content='concurrent OCR edit' WHERE id=?", ocr.ID).Error,
						)
					},
				}
			}
			result, err := svc.PersonalWiki(
				fixture.Key("A", 1, 1, true),
				"wiki_read_page",
				"",
				"public-two",
				page.Slug,
				1,
				0,
			)
			if denied {
				require.Error(t, err)
				require.Nil(t, result)
				return
			}
			require.NoError(t, err)
			require.Len(t, result.Pages, 1)
			lineage := result.Pages[0].Provenance
			require.NotNil(t, lineage)
			require.Len(t, lineage.Sources, 1)
			if scenario == "valid_ocr" {
				require.Equal(t, "complete", lineage.Status, "current OCR citations must be complete")
				require.Len(t, lineage.Sources[0].Chunks, 2)
				require.Contains(
					t,
					lineage.Sources[0].Chunks,
					types.WikiChunkReference{ChunkID: ocr.ID, Reference: lineage.Sources[0].Reference},
				)
			} else {
				require.Equal(t, "partial", lineage.Status, "unproved chunks must never be silently accepted")
				require.Len(t, lineage.Sources[0].Chunks, 1)
				require.NotContains(t, lineage.Sources[0].Chunks,
					types.WikiChunkReference{ChunkID: ocr.ID, Reference: lineage.Sources[0].Reference})
			}
		})
	}
}

func TestWikiPrivateProofDiagnosticsPostgres(t *testing.T) {
	requireWikiOCRPostgres(t)
	f := prepareWikiSelectionFixture(t)
	addWikiSelectionDocument(t, f.DB, "synthetic-unpublished", "web", "finalizing", "enabled")
	guarded, guardErr := types.EnableAssetLifecycleGuards(types.EnableLegacyReadGuards(f.DB))
	require.NoError(t, guardErr)
	f.DB = guarded
	repo := repository.NewWikiPageRepository(f.DB)
	gen, _, err := repository.BeginWikiDocumentRefreshGeneration(
		context.Background(),
		repo,
		"public-two",
		"synthetic-unpublished",
	)
	require.NoError(t, err)
	gen, _ = repository.StartWikiInputTrace(gen, "public-two-doc", "synthetic-unpublished")
	const canary = "SYNTHETIC_PRIVATE_BODY_TITLE_KEY_DO_NOT_LOG"
	page := &types.WikiPage{
		ID:              "private-diagnostic-page",
		TenantID:        1,
		KnowledgeBaseID: "public-two",
		Slug:            "concept/private-diagnostic",
		Title:           canary,
		Content:         canary,
		Version:         1,
		Status:          types.WikiPageStatusPublished,
		PageType:        types.WikiPageTypeConcept,
		SourceRefs:      types.StringArray{"public-two-doc"},
	}
	require.NoError(t, repo.Create(gen, page))
	var out bytes.Buffer
	previous := logger.GetLogger(context.Background()).Logger.Out
	logger.SetOutput(&out)
	t.Cleanup(func() { logger.SetOutput(previous) })
	ctx := logger.WithPrivatePayload(fixture.Key("A", 1, 1, true))
	ctx = context.WithValue(
		ctx,
		types.LoggerContextKey,
		logger.GetLogger(context.Background()).WithField("private_input", canary),
	)
	ctx, trace := perftrace.New(ctx)
	require.NotNil(t, trace)
	logger.Warnf(ctx, "%s", canary)
	result, err := publishedServiceM7(t, f).PersonalWiki(ctx, "wiki_read_page", "", "public-two", page.Slug, 1, 0)
	require.ErrorIs(t, err, access.ErrForbidden)
	require.Nil(t, result)
	require.Contains(t, out.String(), "[WikiProof] trace="+trace.ID()+" stage=seal reason=unauthorized_source",
		"private proof reasons must remain observable")
	for _, private := range []string{
		canary, page.ID, page.Slug, "synthetic-unpublished", "public-two-doc", "private_input",
	} {
		require.NotContains(t, out.String(), private)
	}
	require.True(t, logger.PrivatePayload(ctx), "arbitrary private logging remains suppressed")
}

func TestWikiCitationKindsPreserveOrphanOCR(t *testing.T) {
	ocr := &types.Chunk{
		ID: "synthetic-orphan-ocr", ChunkType: types.ChunkTypeImageOCR, IsEnabled: true,
		Content: "Current scanned-page evidence",
	}
	cited := wikiCitationChunks([]*types.Chunk{ocr})
	require.Len(t, cited, 1)
	require.Equal(t, ocr.ID, cited[0].ID, "producer citations retain the stored OCR ID")
	require.Equal(t, types.ChunkTypeText, cited[0].ChunkType, "citation batching consumes a copy as textual evidence")
	require.Equal(t, types.ChunkTypeImageOCR, ocr.ChunkType, "the stored kind is never relabeled")
	require.Contains(t, repository.WikiCitationChunkTypes(), ocr.ChunkType)
}
