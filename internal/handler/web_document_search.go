package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// WebDocumentSearchHandler exposes authenticated first-party document text search.
type WebDocumentSearchHandler struct {
	service *service.WebDocumentSearchService
}

// NewWebDocumentSearchHandler binds the retrieval-only document service.
func NewWebDocumentSearchHandler(search *service.WebDocumentSearchService) *WebDocumentSearchHandler {
	return &WebDocumentSearchHandler{search}
}

func webDocumentPrincipal(c *gin.Context) bool {
	ctx := c.Request.Context()
	p, ok := ctx.Value(types.PrincipalContextKey).(types.Principal)
	if !ok || p.Type != types.PrincipalWebUser || p.ID == "" || types.IsSyntheticUserID(p.ID) ||
		types.CallerFromContext(ctx).UserID != p.ID {
		return false
	}
	if _, ok := types.TenantAPIKeyScopeFromContext(ctx); ok || ctx.Value(types.TenantAPIKeyScopeContextKey) != nil {
		return false
	}
	_, keyed := types.AuditAPIKeyFromContext(ctx)
	return !keyed
}

// Search validates an explicit keyless Web request before document retrieval.
func (h *WebDocumentSearchHandler) Search(c *gin.Context) {
	if !webDocumentPrincipal(c) {
		c.JSON(http.StatusForbidden, gin.H{"success": false})
		return
	}
	var req service.WebDocumentSearchRequest
	decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 16*1024))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&req) != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false})
		return
	}
	var extra any
	if decoder.Decode(&extra) != io.EOF {
		c.JSON(http.StatusBadRequest, gin.H{"success": false})
		return
	}
	result, err := h.service.Search(c.Request.Context(), req)
	if err != nil {
		webDocumentError(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"success": true, "data": result})
}

// Preview returns only live-authorized bounded parsed original text.
func (h *WebDocumentSearchHandler) Preview(c *gin.Context) {
	if !webDocumentPrincipal(c) {
		c.JSON(http.StatusForbidden, gin.H{"success": false})
		return
	}
	result, err := h.service.PreviewAt(c.Request.Context(), c.Param("id"), c.Query("chunk_id"))
	if err != nil {
		webDocumentError(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"success": true, "data": result})
}

func webDocumentError(c *gin.Context, err error) {
	if errors.Is(err, access.ErrForbidden) || errors.Is(err, access.ErrUnauthorized) ||
		errors.Is(err, access.ErrNotFound) || errors.Is(err, gorm.ErrRecordNotFound) {
		c.JSON(http.StatusForbidden, gin.H{"success": false})
		return
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		c.JSON(http.StatusGatewayTimeout, gin.H{"success": false, "error": "search_timeout"})
		return
	}
	c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "error": "search_unavailable"})
}
