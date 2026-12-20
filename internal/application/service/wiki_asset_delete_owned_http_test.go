package service_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/handler"
	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// Isolated in-process HTTP composition. Production host/JWT middleware and
// deployment are outside this test; the caller is the real fixture's Web A.
func TestWikiAssetDeleteOwnedHTTPIntegration(t *testing.T) {
	data := service.NewWikiAssetDeleteOwnedTestFixture(t)
	web := func() context.Context {
		return types.WithLocalSourceContentRead(types.WithLegacyReadScope(documentaccess.Web("A", 1)))
	}
	kb, err := data.KB.GetKnowledgeBaseByID(web(), "public-two")
	require.NoError(t, err)
	require.True(t, kb.IsWikiEnabled(), "real validateWikiKB requires existing enabled wiki fixture")
	before, err := data.Wiki.GetPageBySlug(web(), "public-two", "index")
	require.NoError(t, err)
	require.Equal(t, data.TargetID, before.ID)
	require.False(t, repository.WikiDocumentSelectionForKB("public-two"))
	recorder := httptest.NewRecorder()
	h := handler.NewWikiPageHandler(data.Wiki, data.KB, nil, nil, nil, nil, nil, nil)
	router := gin.New()
	router.DELETE("/knowledgebase/:kb_id/wiki/pages/*slug", func(c *gin.Context) {
		c.Set(types.TenantIDContextKey.String(), uint64(1))
		h.DeletePage(c)
	})
	request := httptest.NewRequest(http.MethodDelete, "/knowledgebase/public-two/wiki/pages/index", nil).WithContext(web())
	router.ServeHTTP(recorder, request)
	require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
	require.Empty(t, recorder.Body.String())
	_, err = data.Wiki.GetPageBySlug(web(), "public-two", "index")
	require.ErrorIs(t, err, repository.ErrWikiPageNotFound)
	neighbor, err := data.Wiki.GetPageBySlug(web(), "public-two", "summary/healthy-b")
	require.NoError(t, err)
	require.Equal(t, data.NeighborID, neighbor.ID)
	require.NotContains(t, neighbor.InLinks, "index")
	count := func(query string, args ...any) int64 {
		t.Helper()
		var n int64
		require.NoError(t, data.DB.Raw(query, args...).Scan(&n).Error)
		return n
	}
	require.Equal(t, data.Revisions, count("SELECT count(*) FROM wiki_page_revisions WHERE page_id=?", data.TargetID))
	require.Equal(t, data.Holds, count("SELECT count(*) FROM knowledge_asset_wiki_holds WHERE page_id=?", data.TargetID))
	require.Zero(t, count("SELECT count(*) FROM chunks WHERE id=? AND deleted_at IS NULL", "wp-"+data.TargetID))
	require.EqualValues(t, 1, count("SELECT count(*) FROM chunks WHERE id=? AND deleted_at IS NOT NULL", "wp-"+data.TargetID))
	require.EqualValues(t, 1, count("SELECT count(*) FROM wiki_pages WHERE id=? AND deleted_at IS NULL", data.OriginalID))
	source, err := repository.NewKnowledgeRepository(data.DB).GetKnowledgeByID(web(), 1, "other-current")
	require.NoError(t, err)
	require.Equal(t, "other-current", source.ID)
	var denied types.Knowledge
	require.Error(t, data.DB.WithContext(web()).First(&denied, "id=?", data.SourceID).Error)
	require.Empty(t, denied.ID)
	require.Empty(t, denied.Title)
}
