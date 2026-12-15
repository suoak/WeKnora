package handler

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type assetWikiDeleteErrorStub struct {
	selectedReadWikiStub
	err error
}

func (s *assetWikiDeleteErrorStub) GetPageBySlug(context.Context, string, string) (*types.WikiPage, error) {
	return nil, repository.ErrWikiPageNotFound
}

func (s *assetWikiDeleteErrorStub) DeletePage(context.Context, string, string) error { return s.err }

func TestWikiAssetDeleteMapsConcurrentAndMissingPage(t *testing.T) {
	for _, test := range []struct {
		name   string
		err    error
		status int
	}{
		{"stale", repository.ErrWikiPageConflict, http.StatusConflict},
		{"missing", repository.ErrWikiPageNotFound, http.StatusNotFound},
		{"retained", repository.ErrWikiAuthoredContentRetained, http.StatusConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodDelete, "/wiki/concept/current", nil).
				WithContext(fixture.Web("A", 1))
			c.Params = gin.Params{{Key: "kb_id", Value: "reviewed"}, {Key: "slug", Value: "concept/current"}}
			c.Set(types.TenantIDContextKey.String(), uint64(1))
			stub := &assetWikiDeleteErrorStub{err: fmt.Errorf("delete fence: %w", test.err)}
			h := &WikiPageHandler{wikiService: stub, kbService: selectedReadKBStub{tenant: 1}}
			h.DeletePage(c)
			require.Equal(t, test.status, recorder.Code)
		})
	}
}
