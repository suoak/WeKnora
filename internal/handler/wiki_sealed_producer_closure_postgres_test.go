package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/recycle"
	"github.com/Tencent/WeKnora/internal/middleware"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type wikiClosureKBReader struct {
	wikiProjectionKBReader
}

func (s wikiClosureKBReader) GetKnowledgeBasesByIDsOnly(
	ctx context.Context, ids []string,
) ([]*types.KnowledgeBase, error) {
	var kbs []*types.KnowledgeBase
	err := s.db.WithContext(ctx).Where("id IN ? AND tenant_id=?", ids, 1).Find(&kbs).Error
	return kbs, err
}

// Reproduces the complete-producer-closure gap on real PostgreSQL migrations:
// a broad generation issues a real seal over {A, B} while wiki_pages.source_refs
// cites only [B]. Trashing A must hold and hide the A+B-sealed page across
// default-off LocalSourceContentRead and selected HTTP GET/list/search paths
// without leaking body/title/summary/alias markers or count/rank oracles, while
// keeping an independently sealed B-only control page readable.
func TestWikiAssetInteractiveSealedProducerClosurePostgres(t *testing.T) {
	const (
		sourceAID       = "public-two-doc"
		sourceBID       = "closure-b"
		aOnlyMarker     = "SynthAOnlyClosureMarker9F4C2B"
		aliasMarker     = "AliasAOnlyClosure9F4C2B"
		sharedRankToken = "SharedClosureRankToken9F4"
		controlBody     = "CONTROL_B_INDEPENDENT_BODY"
	)

	for _, selected := range []bool{false, true} {
		mode := map[bool]string{false: "default_off", true: "selected"}[selected]
		t.Run(mode, func(t *testing.T) {
			f := wikiInteractiveNativeFixture(t)
			t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", map[bool]string{false: "false", true: "true"}[selected])
			t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", map[bool]string{false: "", true: "public-two"}[selected])
			require.Equal(t, selected, repository.WikiDocumentSelectionForKB("public-two"))

			db := f.DB
			require.NoError(t, db.Exec(
				"UPDATE knowledge_bases SET indexing_strategy=? WHERE id='public-two'",
				`{"wiki_enabled":true}`,
			).Error)

			// Put synthetic A-only markers into actual source A text before sealing.
			require.NoError(t, db.Exec(
				"UPDATE chunks SET content = content || ? WHERE knowledge_id = ?",
				" "+aOnlyMarker+" "+aliasMarker, sourceAID,
			).Error)

			// Genuine source B has zero A-only markers in title or chunk text.
			var sourceB types.Knowledge
			require.NoError(t, db.First(&sourceB, "id=?", sourceAID).Error)
			sourceB.ID = sourceBID
			sourceB.Title = "Independent Source B"
			require.NoError(t, db.Create(&sourceB).Error)
			require.NoError(t, db.Create(&types.Chunk{
				ID:              "closure-b-text",
				TenantID:        1,
				KnowledgeBaseID: "public-two",
				KnowledgeID:     sourceB.ID,
				Content:         "Independent B canonical facts " + sharedRankToken,
				ChunkType:       "text",
				IsEnabled:       true,
			}).Error)

			// Normal publication approvals for KB, source A, and source B.
			f.Approve(t, "kb", "public-two", "inherit", "ordinary")
			f.Approve(t, "knowledge", sourceAID, "inherit", "ordinary")
			f.Approve(t, "knowledge", sourceB.ID, "inherit", "ordinary")

			db = types.EnablePrivateKBGuards(types.EnableLegacyReadGuards(db))
			var err error
			db, err = types.EnableAssetLifecycleGuards(db)
			require.NoError(t, err)
			repo := repository.NewWikiPageRepository(db)

			// Real broad generation issues a genuine seal with source_versions={A,B}
			// while wiki_pages.source_refs lists only [B].
			broadCtx, err := repository.BeginWikiMCPGeneration(
				types.WithExecutionTenant(context.Background(), 1), repo, "public-two",
			)
			require.NoError(t, err)
			broadPage := &types.WikiPage{
				ID:              "closure-broad-ab",
				TenantID:        1,
				KnowledgeBaseID: "public-two",
				Slug:            "concept/closure-broad",
				Title:           sharedRankToken + " " + aOnlyMarker,
				Content:         "Plaintext derived from withdrawn A: " + aOnlyMarker + " and " + sharedRankToken + ".",
				Summary:         "Summary carrying " + aOnlyMarker,
				Aliases:         types.StringArray{aliasMarker},
				PageType:        types.WikiPageTypeConcept,
				Status:          types.WikiPageStatusPublished,
				Version:         1,
				SourceRefs:      types.StringArray{sourceB.ID},
				LastEditSource:  types.WikiEditSourcePipeline,
			}
			require.NoError(t, repo.Create(broadCtx, broadPage))

			// Verify broad seal closure ({A,B}) and narrow source_refs ([B]) BEFORE withdrawal.
			var broadSealBefore repository.WikiMCPProvenance
			require.NoError(t, db.Where("page_id=?", broadPage.ID).First(&broadSealBefore).Error)
			var broadInputs map[string]string
			require.NoError(t, json.Unmarshal([]byte(broadSealBefore.SourceVersions), &broadInputs))
			require.Len(t, broadInputs, 2, "broad generation must seal both A and B")
			require.NotEmpty(t, broadInputs[sourceAID])
			require.NotEmpty(t, broadInputs[sourceB.ID])
			var storedBroadBefore types.WikiPage
			require.NoError(t, db.Raw("SELECT * FROM wiki_pages WHERE id=?", broadPage.ID).Scan(&storedBroadBefore).Error)
			require.Equal(t, types.StringArray{sourceB.ID}, storedBroadBefore.SourceRefs)

			// Add a genuinely independent B-only control via supported selected producer + non-nil narrow trace.
			selectedCtx, selection, err := repository.BeginWikiDocumentRefreshGeneration(
				types.WithExecutionTenant(context.Background(), 1), repo, "public-two", sourceAID, sourceB.ID,
			)
			require.NoError(t, err)
			require.True(t, selection.Eligible[sourceAID])
			require.True(t, selection.Eligible[sourceB.ID])
			controlCtx, controlTrace := repository.StartWikiInputTrace(selectedCtx, sourceB.ID)
			require.NotNil(t, controlTrace)
			require.True(t, repository.WikiInputTraceActive(controlCtx))
			controlPage := &types.WikiPage{
				ID:              "closure-control-b",
				TenantID:        1,
				KnowledgeBaseID: "public-two",
				Slug:            "concept/closure-control-b",
				Title:           "Independent Control B",
				Content:         controlBody + " " + sharedRankToken,
				Summary:         "Independent Control B summary",
				Aliases:         types.StringArray{"ControlBOnly"},
				PageType:        types.WikiPageTypeConcept,
				Status:          types.WikiPageStatusPublished,
				Version:         1,
				SourceRefs:      types.StringArray{sourceB.ID},
				LastEditSource:  types.WikiEditSourcePipeline,
			}
			require.NoError(t, repo.Create(controlCtx, controlPage))

			var controlSealBefore repository.WikiMCPProvenance
			require.NoError(t, db.Where("page_id=?", controlPage.ID).First(&controlSealBefore).Error)
			var controlInputs map[string]string
			require.NoError(t, json.Unmarshal([]byte(controlSealBefore.SourceVersions), &controlInputs))
			require.Len(t, controlInputs, 1, "independent control must be sealed strictly over B")
			require.NotEmpty(t, controlInputs[sourceB.ID])

			// Real lifecycle Trash(A); source B remains active.
			var sourceA types.Knowledge
			require.NoError(t, db.First(&sourceA, "id=?", sourceAID).Error)
			_, err = recycle.New(db).Trash(types.WithExecutionTenant(context.Background(), 1), recycle.TrashCommand{
				TenantID:    1,
				KBID:        "public-two",
				ActorID:     "A",
				OperationID: "closure-trash-a",
				Items:       []recycle.Selection{{ID: sourceA.ID, UpdatedAt: sourceA.UpdatedAt}},
			})
			require.NoError(t, err)

			reader := wikiClosureKBReader{wikiProjectionKBReader: wikiProjectionKBReader{db: db}}
			wiki := service.NewWikiPageService(repo, nil, reader, nil, nil, nil)
			h := &WikiPageHandler{wikiService: wiki, kbService: reader}

			verifyMounted := func(localSourceContentRead bool) {
				t.Helper()
				gin.SetMode(gin.TestMode)
				var lastReqCtx context.Context
				engine := gin.New()
				engine.Use(middleware.ErrorHandler())
				engine.Use(func(c *gin.Context) {
					reqCtx := types.WithLegacyReadScope(fixture.Web("A", 1))
					if localSourceContentRead {
						reqCtx = types.WithLocalSourceContentRead(reqCtx)
					}
					lastReqCtx = reqCtx
					c.Set(types.TenantIDContextKey.String(), uint64(1))
					c.Request = c.Request.WithContext(reqCtx)
					c.Next()
				})
				engine.GET("/knowledgebase/:kb_id/wiki/pages", h.ListPages)
				engine.GET("/knowledgebase/:kb_id/wiki/pages/*slug", h.GetPage)
				engine.GET("/knowledgebase/:kb_id/wiki/search", h.SearchPages)
				engine.POST("/wiki-search", h.SearchPagesAcross)

				assertNoALeak := func(body string) {
					t.Helper()
					require.NotContains(t, body, aOnlyMarker)
					require.NotContains(t, body, aliasMarker)
					require.NotContains(t, body, broadPage.Slug)
					require.NotContains(t, body, "Plaintext derived from withdrawn A")
				}

				doGET := func(path string, wantStatus int) *httptest.ResponseRecorder {
					t.Helper()
					rec := httptest.NewRecorder()
					engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
					require.Equal(t, wantStatus, rec.Code, rec.Body.String())
					assertNoALeak(rec.Body.String())
					require.NoError(t, types.CheckLegacyReadScope(db.WithContext(lastReqCtx)))
					return rec
				}

				doSearchAcross := func(payload string) []WikiSearchHit {
					t.Helper()
					req := httptest.NewRequest(http.MethodPost, "/wiki-search", strings.NewReader(payload))
					req.Header.Set("Content-Type", "application/json")
					rec := httptest.NewRecorder()
					engine.ServeHTTP(rec, req)
					require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
					assertNoALeak(rec.Body.String())
					require.NoError(t, types.CheckLegacyReadScope(db.WithContext(lastReqCtx)))
					var resp struct {
						Success bool            `json:"success"`
						Data    []WikiSearchHit `json:"data"`
					}
					require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
					require.True(t, resp.Success)
					return resp.Data
				}

				const base = "/knowledgebase/public-two/wiki/pages"

				// Direct GET must deny the A+B-sealed page and keep independent B control readable.
				doGET(base+"/"+broadPage.Slug, http.StatusNotFound)
				controlResp := doGET(base+"/"+controlPage.Slug, http.StatusOK)
				require.Contains(t, controlResp.Body.String(), controlBody)

				// List must not leak count oracle or A-derived title/body/summary/alias matches.
				var listed types.WikiPageListResponse
				require.NoError(t, json.Unmarshal(doGET(base+"?page=1&page_size=10", http.StatusOK).Body.Bytes(), &listed))
				require.EqualValues(t, 1, listed.Total)
				require.Len(t, listed.Pages, 1)
				require.Equal(t, controlPage.ID, listed.Pages[0].ID)

				listed = types.WikiPageListResponse{}
				require.NoError(t, json.Unmarshal(doGET(base+"?page=1&page_size=1", http.StatusOK).Body.Bytes(), &listed))
				require.EqualValues(t, 1, listed.Total)
				require.Len(t, listed.Pages, 1)
				require.Equal(t, controlPage.ID, listed.Pages[0].ID)

				for _, query := range []string{aOnlyMarker, aliasMarker} {
					listed = types.WikiPageListResponse{}
					require.NoError(t, json.Unmarshal(doGET(base+"?query="+query, http.StatusOK).Body.Bytes(), &listed))
					require.Zero(t, listed.Total)
					require.Empty(t, listed.Pages)
				}

				// Single-KB search must not leak A marker or rank/limit=1 oracle.
				var searchResp struct {
					Pages []*types.WikiPage `json:"pages"`
				}
				require.NoError(t, json.Unmarshal(
					doGET("/knowledgebase/public-two/wiki/search?q="+aOnlyMarker+"&limit=10", http.StatusOK).Body.Bytes(),
					&searchResp,
				))
				require.Empty(t, searchResp.Pages)

				searchResp.Pages = nil
				require.NoError(t, json.Unmarshal(
					doGET("/knowledgebase/public-two/wiki/search?q="+sharedRankToken+"&limit=1", http.StatusOK).Body.Bytes(),
					&searchResp,
				))
				require.Len(t, searchResp.Pages, 1)
				require.Equal(t, controlPage.ID, searchResp.Pages[0].ID)

				searchResp.Pages = nil
				require.NoError(t, json.Unmarshal(
					doGET("/knowledgebase/public-two/wiki/search?q="+sharedRankToken+"&limit=10", http.StatusOK).Body.Bytes(),
					&searchResp,
				))
				require.Len(t, searchResp.Pages, 1)
				require.Equal(t, controlPage.ID, searchResp.Pages[0].ID)

				// Cross-KB search must not leak A marker or rank/limit=1 oracle.
				hits := doSearchAcross(`{"query":"` + aOnlyMarker + `","knowledge_base_ids":["public-two"],"limit":10}`)
				require.Empty(t, hits)

				hits = doSearchAcross(`{"query":"` + sharedRankToken + `","knowledge_base_ids":["public-two"],"limit":1}`)
				require.Len(t, hits, 1)
				require.Equal(t, controlPage.ID, hits[0].ID)
			}

			if !selected {
				// Default-off mounted local HTTP path (legacyReadScopeMiddleware sets LocalSourceContentRead).
				verifyMounted(true)
			} else {
				// Selected browser path (non-local verified browser read) AND mounted LocalSourceContentRead path.
				verifyMounted(false)
				verifyMounted(true)
			}

			// Durable hold must capture the A+B-sealed page (not the independent B control).
			var broadHolds, controlHolds int64
			require.NoError(t, db.Table("knowledge_asset_wiki_holds").
				Where("tenant_id=1 AND page_id=? AND knowledge_id=? AND resolved_at IS NULL", broadPage.ID, sourceAID).
				Count(&broadHolds).Error)
			require.EqualValues(t, 1, broadHolds, "Trash(A) must hold pages whose producer closure sealed A")
			require.NoError(t, db.Table("knowledge_asset_wiki_holds").
				Where("tenant_id=1 AND page_id=?", controlPage.ID).
				Count(&controlHolds).Error)
			require.Zero(t, controlHolds, "independent B-only control must not be held")

			// Interactive reads must not mutate stored pages or reseal provenance.
			var broadSealAfter, controlSealAfter repository.WikiMCPProvenance
			require.NoError(t, db.Where("page_id=?", broadPage.ID).First(&broadSealAfter).Error)
			require.Equal(t, broadSealBefore, broadSealAfter)
			require.NoError(t, db.Where("page_id=?", controlPage.ID).First(&controlSealAfter).Error)
			require.Equal(t, controlSealBefore, controlSealAfter)
		})
	}
}
