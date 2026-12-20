package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/recycle"
	"github.com/Tencent/WeKnora/internal/database"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/testutil/feishulegacy"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func wikiInteractiveNativeFixture(t *testing.T) *fixture.Fixture {
	t.Helper()
	if os.Getenv("WIKI_SELECTION_NATIVE_TEST") != "true" {
		t.Skip("requires isolated real PostgreSQL migrations")
	}
	dsn := feishulegacy.PrivateDSN(t)
	root, err := filepath.Abs("../..")
	require.NoError(t, err)
	t.Chdir(root)
	require.NoError(t, database.RunMigrations(dsn))
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, pool.Close())
		u, err := url.Parse(dsn)
		require.NoError(t, err)
		name := strings.TrimPrefix(u.Path, "/")
		require.True(t, strings.HasPrefix(name, "feishu_atomic_test_"))
		require.NotContains(t, name, "\"")
		admin, err := gorm.Open(postgres.Open(os.Getenv("FEISHU_LEGACY_TEST_DSN")), &gorm.Config{})
		require.NoError(t, err)
		require.NoError(t, admin.Exec("DROP DATABASE \""+name+"\" WITH (FORCE)").Error)
		p, err := admin.DB()
		require.NoError(t, err)
		require.NoError(t, p.Close())
	})
	f := fixture.Seed(t, db)
	f.PreparePublished(t)
	return f
}

func TestWikiAssetInteractiveMountedRealPublicationPostgres(t *testing.T) {
	for _, selected := range []bool{false, true} {
		t.Run(map[bool]string{false: "default_off", true: "selected"}[selected], func(t *testing.T) {
			f := wikiInteractiveNativeFixture(t)
			t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", map[bool]string{false: "false", true: "true"}[selected])
			t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", map[bool]string{false: "", true: "public-two"}[selected])
			require.Equal(t, selected, repository.WikiDocumentSelectionForKB("public-two"))
			db := f.DB
			require.NoError(t, db.Exec("UPDATE knowledge_bases SET indexing_strategy=? WHERE id='public-two'",
				`{"wiki_enabled":true}`).Error)
			var b types.Knowledge
			require.NoError(t, db.First(&b, "id='public-two-doc'").Error)
			b.ID = "interactive-b"
			require.NoError(t, db.Create(&b).Error)
			require.NoError(t, db.Create(&types.Chunk{
				ID: "interactive-b-text", TenantID: 1, KnowledgeBaseID: "public-two",
				KnowledgeID: b.ID, Content: "Current B independent facts", ChunkType: "text", IsEnabled: true,
			}).Error)
			f.Approve(t, "knowledge", b.ID, "inherit", "ordinary")
			db = types.EnablePrivateKBGuards(types.EnableLegacyReadGuards(db))
			var err error
			db, err = types.EnableAssetLifecycleGuards(db)
			require.NoError(t, err)
			repo := repository.NewWikiPageRepository(db)
			proof, selection, err := repository.BeginWikiDocumentRefreshGeneration(
				types.WithExecutionTenant(context.Background(), 1), repo, "public-two", "public-two-doc", b.ID)
			require.NoError(t, err)
			require.True(t, selection.Eligible["public-two-doc"])
			require.True(t, selection.Eligible[b.ID])
			page := &types.WikiPage{
				ID: "interactive-main", TenantID: 1, KnowledgeBaseID: "public-two", Slug: "concept/b",
				Title: "B", Content: "Current independent B [[concept/a|PRIVATE_CANONICAL_A]] " +
					`[PRIVATE_RELATIVE_A](/wiki/concept/a) <a href='/wiki/concept/a'>PRIVATE_HTML_A</a> ` +
					"[[concept/b|HEALTHY_B]]",
				Summary: "Current B", PageType: "concept", Status: "published", Version: 1,
				SourceRefs: types.StringArray{b.ID}, OutLinks: types.StringArray{"concept/a", "concept/b"},
			}
			a := &types.WikiPage{
				ID: "interactive-a", TenantID: 1, KnowledgeBaseID: "public-two", Slug: "concept/a",
				Title: "PRIVATE_A", Content: "PRIVATE_A_BODY", PageType: "concept", Status: "published", Version: 1,
				SourceRefs: types.StringArray{"public-two-doc"},
			}
			// This is an independently healthy B page with links to A, not an
			// A+B-produced body. Trace the actual producer inputs separately;
			// an untraced broad proof legitimately retains A in the B seal and
			// must be denied after A is trashed in selected mode.
			proofB, traceB := repository.StartWikiInputTrace(proof, b.ID)
			proofA, traceA := repository.StartWikiInputTrace(proof, "public-two-doc")
			require.NotNil(t, traceB)
			require.NotNil(t, traceA)
			require.True(t, repository.WikiInputTraceActive(proofB))
			require.True(t, repository.WikiInputTraceActive(proofA))
			require.NoError(t, repo.Create(proofB, page))
			require.NoError(t, repo.Create(proofA, a))
			var originalSeal repository.WikiMCPProvenance
			require.NoError(t, db.Where("page_id=?", page.ID).First(&originalSeal).Error)
			var producerInputs map[string]string
			require.NoError(t, json.Unmarshal([]byte(originalSeal.SourceVersions), &producerInputs))
			require.Len(t, producerInputs, 1)
			require.NotEmpty(t, producerInputs[b.ID], "production seal must independently prove the healthy B-only fixture")
			var source types.Knowledge
			require.NoError(t, db.First(&source, "id='public-two-doc'").Error)
			_, err = recycle.New(db).Trash(types.WithExecutionTenant(context.Background(), 1), recycle.TrashCommand{
				TenantID: 1, KBID: "public-two", ActorID: "A", OperationID: "interactive-held-a",
				Items: []recycle.Selection{{ID: source.ID, UpdatedAt: source.UpdatedAt}},
			})
			require.NoError(t, err)
			reader := wikiProjectionKBReader{db: db}
			wiki := service.NewWikiPageService(repo, nil, reader, nil, nil, nil)
			h := &WikiPageHandler{wikiService: wiki, kbService: reader}
			web := types.WithLegacyReadScope(fixture.Web("A", 1))
			if !selected {
				web = types.WithLocalSourceContentRead(web)
			}
			engine := gin.New()
			engine.Use(func(c *gin.Context) {
				c.Set(types.TenantIDContextKey.String(), uint64(1))
				c.Request = c.Request.WithContext(web)
				c.Next()
			})
			engine.GET("/knowledgebase/:kb_id/wiki/pages", h.ListPages)
			engine.GET("/knowledgebase/:kb_id/wiki/pages/*slug", h.GetPage)
			for _, path := range []string{
				"/knowledgebase/public-two/wiki/pages/concept/b", "/knowledgebase/public-two/wiki/pages?page_size=1",
			} {
				response := httptest.NewRecorder()
				engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
				require.Equal(t, http.StatusOK, response.Code, response.Body.String())
				require.NotContains(t, response.Body.String(), "PRIVATE_")
				require.NotContains(t, response.Body.String(), "concept/a")
				require.Contains(t, response.Body.String(), "HEALTHY_B")
			}
			var after repository.WikiMCPProvenance
			require.NoError(t, db.Where("page_id=?", page.ID).First(&after).Error)
			require.Equal(t, originalSeal, after, "interactive projection cannot reseal storage")
			var stored types.WikiPage
			require.NoError(t, db.Raw("SELECT * FROM wiki_pages WHERE id=?", page.ID).Scan(&stored).Error)
			require.Equal(t, page.Content, stored.Content)
			require.Equal(t, page.OutLinks, stored.OutLinks)
		})
	}
}
