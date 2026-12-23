package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type filenameContentStub struct {
	interfaces.KnowledgeService
	rows []*types.Knowledge
}

func (s *filenameContentStub) SearchKnowledge(
	context.Context, string, int, int, []string,
) ([]*types.Knowledge, bool, int64, error) {
	return s.rows, false, int64(len(s.rows)), nil
}

func (s *filenameContentStub) ProjectKnowledgeSearchContentTimes(
	_ context.Context, rows []*types.Knowledge,
) ([]*types.KnowledgeSearchResult, error) {
	at := time.Date(2026, 12, 4, 18, 5, 31, 0, time.UTC)
	out := make([]*types.KnowledgeSearchResult, len(rows))
	for i, row := range rows {
		out[i] = &types.KnowledgeSearchResult{Knowledge: row}
		if row.ID == "known" {
			out[i].ContentUpdatedAt = &at
			out[i].ContentUpdatedAtSource = types.ContentUpdatedAtSourceContentChange
		}
	}
	return out, nil
}

func TestFileNameSearchAddsOptionalContentTimeWithoutChangingKeys(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc := &filenameContentStub{rows: []*types.Knowledge{
		{ID: "known", KnowledgeBaseID: "kb", Title: "Known", FileName: "known.md"},
		{ID: "historical", KnowledgeBaseID: "kb", Title: "Historical", FileName: "historical.md"},
	}}
	h := &KnowledgeHandler{kgService: svc}
	r := gin.New()
	r.Use(func(c *gin.Context) {
		ctx := context.WithValue(c.Request.Context(), types.TenantIDContextKey, uint64(1))
		ctx = context.WithValue(ctx, types.UserIDContextKey, "user")
		ctx = context.WithValue(ctx, types.TenantRoleContextKey, types.TenantRoleViewer)
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	})
	r.GET("/knowledge/search", h.SearchKnowledge)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/knowledge/search?keyword=x&offset=5&limit=1", nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var body struct {
		Success bool                     `json:"success"`
		Data    []map[string]interface{} `json:"data"`
		HasMore bool                     `json:"has_more"`
		Total   int64                    `json:"total"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	require.True(t, body.Success)
	require.Equal(t, int64(2), body.Total)
	require.Len(t, body.Data, 2)
	require.Equal(t, "known", body.Data[0]["id"])
	require.Equal(t, "2026-12-04T18:05:31Z", body.Data[0]["content_updated_at"])
	require.Equal(t, "content_change", body.Data[0]["content_updated_at_source"])
	_, hasUnknownClock := body.Data[1]["content_updated_at"]
	require.False(t, hasUnknownClock, "absent clock must stay absent, not zero or updated_at")
	_, hasUnknownSource := body.Data[1]["content_updated_at_source"]
	require.False(t, hasUnknownSource)
}

type filenameNoProjectorStub struct {
	interfaces.KnowledgeService
}

func (*filenameNoProjectorStub) SearchKnowledgeForScopes(
	_ context.Context, _ []types.KnowledgeSearchScope, _ string, _, _ int, _ []string,
) ([]*types.Knowledge, bool, int64, error) {
	return []*types.Knowledge{{ID: "row", KnowledgeBaseID: "own", TenantID: 1}}, false, 1, nil
}

func TestFileNameSearchWithoutProjectorKeepsExistingRows(t *testing.T) {
	gin.SetMode(gin.TestMode)
	// A test stub without the narrow optional projector must retain exact
	// existing behavior; only a concrete supporting service adds fields.
	svc := &filenameNoProjectorStub{}
	h := &KnowledgeHandler{kgService: svc, kbService: &scopedFileSearchKB{}}
	r := gin.New()
	r.Use(func(c *gin.Context) {
		ctx := context.WithValue(c.Request.Context(), types.TenantIDContextKey, uint64(1))
		ctx = context.WithValue(ctx, types.UserIDContextKey, "user")
		ctx = context.WithValue(ctx, types.TenantRoleContextKey, types.TenantRoleViewer)
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	})
	r.GET("/knowledge/search", h.SearchKnowledge)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/knowledge/search?keyword=x&kb_id=own", nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), `"id":"row"`)
	require.NotContains(t, w.Body.String(), "content_updated_at")
}
