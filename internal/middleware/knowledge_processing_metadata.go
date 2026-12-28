package middleware

import (
	"context"
	"net/http"
	"strings"

	apperrors "github.com/Tencent/WeKnora/internal/errors"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/gin-gonic/gin"
)

// KnowledgeProcessingMetadata precedes the normal Viewer and KB guards. Only
// stages/spans and reparse-check GET routes may request this projection.
// The check still requires its protocol and Editor guards; bodies keep theirs.
func KnowledgeProcessingMetadata(lookup KnowledgeLookup) gin.HandlerFunc {
	return func(c *gin.Context) {
		_, supported := lookup.(interface {
			GetKnowledgeProcessingMetadata(context.Context, string) (*types.Knowledge, error)
		})
		path := c.FullPath()
		if c.Request.Method == http.MethodGet && strings.HasSuffix(path, "/:id/reparse-check") && !supported {
			c.Header("Cache-Control", "no-store")
			_ = c.Error(apperrors.NewServiceUnavailableError("Reparse check unavailable"))
			c.Abort()
			return
		}
		if supported && c.Request.Method == http.MethodGet && c.Param("id") != "" &&
			(strings.HasSuffix(path, "/:id/spans") || strings.HasSuffix(path, "/:id/stages") ||
				strings.HasSuffix(path, "/:id/reparse-check")) {
			ctx := types.WithKnowledgeProcessingMetadata(c.Request.Context(), c.Param("id"))
			if strings.HasSuffix(path, "/:id/reparse-check") {
				ctx = types.WithReparseIdentity(ctx, c.Param("id"))
			}
			c.Request = c.Request.WithContext(ctx)
		}
		c.Next()
	}
}
