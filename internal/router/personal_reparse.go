package router

import (
	"context"
	"errors"

	apperrors "github.com/Tencent/WeKnora/internal/errors"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/gin-gonic/gin"
)

func (g *rbacGuards) PersonalReparseAdmission(param string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if service, ok := g.knowledgeService.(interface {
			ValidateKnowledgeReparse(context.Context, string) error
		}); ok {
			if err := service.ValidateKnowledgeReparse(c.Request.Context(), c.Param(param)); err != nil {
				// The shared renderer exposes AppError messages and details verbatim.
				// Preserve its existing status/code mapping without forwarding source data.
				var public error = errors.New("Reparse denied")
				if errors.Is(err, types.ErrLegacySourceRestricted) {
					public = types.ErrLegacySourceRestricted
				} else if app, ok := apperrors.IsAppError(err); ok && app != nil {
					message := "Reparse denied"
					if app.Code == apperrors.ErrConflict {
						message = "Reparse denied. Please use controlled source recovery."
					}
					public = &apperrors.AppError{Code: app.Code, HTTPCode: app.HTTPCode, Message: message}
				}
				_ = c.Error(public)
				c.Abort()
				return
			}
		}
		c.Next()
	}
}
