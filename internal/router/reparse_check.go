package router

import (
	"context"

	apperrors "github.com/Tencent/WeKnora/internal/errors"
	"github.com/gin-gonic/gin"
)

// Reuse exactly the POST's read-only protocol predicate, but do not expose its
// datasource details in the check response. Existing POST behavior is untouched.
func (g *rbacGuards) PersonalReparseCheckAdmission(param string) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		validator, ok := g.knowledgeService.(interface {
			ValidateKnowledgeReparse(context.Context, string) error
		})
		if !ok {
			_ = c.Error(apperrors.NewServiceUnavailableError("Reparse check unavailable"))
			c.Abort()
			return
		}
		if err := validator.ValidateKnowledgeReparse(c.Request.Context(), c.Param(param)); err != nil {
			if app, ok := apperrors.IsAppError(err); ok {
				_ = c.Error(&apperrors.AppError{
					Code: app.Code, HTTPCode: app.HTTPCode,
					Message: "Reparse check denied",
				})
			} else {
				_ = c.Error(apperrors.NewServiceUnavailableError("Reparse check unavailable"))
			}
			c.Abort()
			return
		}
		c.Next()
	}
}
