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
			ValidateKnowledgeReparseCheck(context.Context, string) error
		})
		if !ok {
			_ = c.Error(apperrors.NewServiceUnavailableError("Reparse check unavailable"))
			c.Abort()
			return
		}
		if err := validator.ValidateKnowledgeReparseCheck(c.Request.Context(), c.Param(param)); err != nil {
			if app, ok := apperrors.IsAppError(err); ok {
				denied := &apperrors.AppError{Code: app.Code, HTTPCode: app.HTTPCode, Message: "Reparse check denied"}
				if app.HTTPCode == 409 {
					denied = denied.WithDetails(map[string]any{"reason": "source_protocol_blocked"})
				}
				c.Set("reparseCheckRedacted", true)
				_ = c.Error(denied)
			} else {
				_ = c.Error(apperrors.NewServiceUnavailableError("Reparse check unavailable"))
			}
			c.Abort()
			return
		}
		c.Next()
	}
}

func reparseCheckErrors(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Next()
	// Cover later KB/tenant guards as well as the handler. Their app errors
	// may carry private source details that this GET must never disclose.
	if last := c.Errors.Last(); last != nil && !c.GetBool("reparseCheckRedacted") {
		if app, ok := apperrors.IsAppError(last.Err); ok {
			last.Err = &apperrors.AppError{Code: app.Code, HTTPCode: app.HTTPCode, Message: "Reparse check denied"}
		} else {
			last.Err = apperrors.NewServiceUnavailableError("Reparse check unavailable")
		}
	}
}
