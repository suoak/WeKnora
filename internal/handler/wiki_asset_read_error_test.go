package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type wikiDeniedRead struct {
	selectedReadWikiStub
	err error
}

func (s *wikiDeniedRead) GetPageBySlug(context.Context, string, string) (*types.WikiPage, error) {
	return &types.WikiPage{Content: "OLD_HELD_BODY_MUST_NOT_ESCAPE"}, s.err
}

func TestWikiAssetHeldReadErrorsAreOpaqueAndKeepOperationalFailures(t *testing.T) {
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "false")
	operational := errors.New("synthetic database dependency failure")
	for _, test := range []struct {
		name   string
		err    error
		status int
		opaque bool
	}{
		{"held", types.ErrAssetNotVisible, http.StatusNotFound, true},
		{"source", types.ErrLegacySourceRestricted, http.StatusForbidden, true},
		{"private", types.ErrPrivateKnowledgeBase, http.StatusForbidden, true},
		{"database", operational, http.StatusInternalServerError, false},
		{"canceled", context.Canceled, http.StatusInternalServerError, false},
		{"deadline", context.DeadlineExceeded, http.StatusInternalServerError, false},
		{
			"joined_cancellation", errors.Join(types.ErrAssetNotVisible, context.Canceled),
			http.StatusInternalServerError, false,
		},
		{"joined_database", errors.Join(types.ErrAssetNotVisible, operational), http.StatusInternalServerError, false},
		{"text_is_not_authority", errors.New(types.ErrAssetNotVisible.Error()), http.StatusInternalServerError, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			engine := gin.New()
			engine.Use(func(c *gin.Context) {
				c.Set(types.TenantIDContextKey.String(), uint64(1))
				ctx := types.WithLocalSourceContentRead(types.WithLegacyReadScope(fixture.Web("A", 1)))
				c.Request = c.Request.WithContext(ctx)
				c.Next()
			})
			wiki := &wikiDeniedRead{err: fmt.Errorf("SECRET_ERROR_CONTEXT: %w", test.err)}
			h := &WikiPageHandler{wikiService: wiki, kbService: selectedReadKBStub{tenant: 1}}
			engine.GET("/knowledgebase/:kb_id/wiki/pages/*slug", h.GetPage)
			request := httptest.NewRequest(http.MethodGet, "/knowledgebase/reviewed/wiki/pages/concept/held", nil)
			engine.ServeHTTP(response, request)
			require.Equal(t, test.status, response.Code)
			require.NotContains(t, response.Body.String(), "OLD_HELD_BODY_MUST_NOT_ESCAPE")
			var payload struct {
				Error string `json:"error"`
			}
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &payload))
			if test.opaque {
				require.NotContains(t, payload.Error, "SECRET_ERROR_CONTEXT")
				require.NotContains(t, payload.Error, test.err.Error())
			} else {
				require.Equal(t, wiki.err.Error(), payload.Error)
			}
		})
	}
}
