package router

import (
	"github.com/Tencent/WeKnora/internal/handler"
	"github.com/Tencent/WeKnora/internal/middleware"
	"github.com/gin-gonic/gin"
)

// RegisterBusinessDataAccessRoutes extends the existing authenticated admin API.
// The API-key denial precedes the platform guard even with tenant RBAC off.
func RegisterBusinessDataAccessRoutes(r *gin.RouterGroup, h *handler.BusinessDataAccessHandler, g *rbacGuards) {
	if h == nil {
		h = handler.NewBusinessDataAccessHandler(nil)
	}
	admin := r.Group("/system/admin/business-data", middleware.DenyAPIKeyPrincipal(), g.SystemAdmin())
	admin.GET("/grants", h.GetGrant)
	admin.PUT("/grants", h.PutGrant)
}
