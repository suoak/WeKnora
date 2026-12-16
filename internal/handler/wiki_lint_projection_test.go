package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type lintProjectionKB struct{ selectedReadKBStub }

func (s lintProjectionKB) GetKnowledgeBaseByIDOnly(ctx context.Context, id string) (*types.KnowledgeBase, error) {
	return s.GetKnowledgeBaseByID(ctx, id)
}

type lintProjectionWiki struct {
	interfaces.WikiPageService
	page   *types.WikiPage
	err    error
	marked bool
}

func (s *lintProjectionWiki) GetStats(ctx context.Context, _ string) (*types.WikiStats, error) {
	s.marked = repository.WikiInteractiveReadActive(ctx)
	return &types.WikiStats{}, s.err
}

func (s *lintProjectionWiki) ListAllSlugs(context.Context, string) ([]string, error) {
	return []string{"concept/b"}, nil
}

func (s *lintProjectionWiki) ListPagesCursor(ctx context.Context, _ string, _ string, _ int) (
	[]*types.WikiPage, string, error,
) {
	if !repository.WikiInteractiveReadActive(ctx) {
		return []*types.WikiPage{s.page}, "", nil
	}
	p, err := repository.ProjectWikiPageEndpointsInContext(ctx, s.page, map[string]*types.WikiPage{
		"concept/b": {KnowledgeBaseID: "reviewed", Slug: "concept/b"},
	})
	return []*types.WikiPage{p}, "", err
}

func TestWikiLintMountedUsesProjectedTargetsAndPropagatesDependency(t *testing.T) {
	for _, selected := range []bool{false, true} {
		for _, failure := range []bool{false, true} {
			name := map[bool]string{false: "default_off", true: "selected"}[selected]
			name += map[bool]string{false: "", true: "_dependency"}[failure]
			t.Run(name, func(t *testing.T) {
				t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", map[bool]string{false: "false", true: "true"}[selected])
				page := &types.WikiPage{
					KnowledgeBaseID: "reviewed", Slug: "concept/b", Title: "B",
					Content: "[[concept/a|PRIVATE_A_LABEL]]", OutLinks: types.StringArray{"concept/a"},
				}
				wiki := &lintProjectionWiki{page: page}
				if failure {
					wiki.err = errors.New("lint dependency")
				}
				kb := lintProjectionKB{selectedReadKBStub{tenant: 1}}
				h := &WikiPageHandler{
					wikiService: wiki, kbService: kb, lintService: service.NewWikiLintService(wiki, kb, nil),
				}
				engine := gin.New()
				engine.Use(func(c *gin.Context) { c.Set(types.TenantIDContextKey.String(), uint64(1)); c.Next() })
				engine.GET("/knowledgebase/:kb_id/wiki/lint", h.Lint)
				response := httptest.NewRecorder()
				request := httptest.NewRequest(http.MethodGet, "/knowledgebase/reviewed/wiki/lint", nil)
				engine.ServeHTTP(response, request)
				require.True(t, wiki.marked)
				if failure {
					require.Equal(t, http.StatusInternalServerError, response.Code)
				} else {
					require.Equal(t, http.StatusOK, response.Code)
				}
				require.NotContains(t, response.Body.String(), "PRIVATE_A_LABEL")
				require.NotContains(t, response.Body.String(), "concept/a")
				require.Contains(t, page.Content, "PRIVATE_A_LABEL", "display projection must not mutate original rows")
			})
		}
	}
}
