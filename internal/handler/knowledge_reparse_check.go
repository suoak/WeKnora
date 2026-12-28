package handler

import (
	"context"
	"net/http"
	"time"

	"github.com/Tencent/WeKnora/internal/application/service"
	apperrors "github.com/Tencent/WeKnora/internal/errors"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/gin-gonic/gin"
)

// CheckKnowledgeReparse reports eligibility for reparsing the current source.
func (h *KnowledgeHandler) CheckKnowledgeReparse(c *gin.Context) {
	_, ctx, err := h.resolveKnowledgeAndValidateKBAccess(c, c.Param("id"), types.OrgRoleEditor)
	if err != nil {
		reparseCheckError(c, err)
		return
	}
	check, ok := h.kgService.(interface {
		CheckKnowledgeReparse(context.Context, string) (*service.KnowledgeReparseCheck, error)
	})
	if !ok {
		reparseCheckError(c, apperrors.NewServiceUnavailableError("Reparse check unavailable"))
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	result, err := check.CheckKnowledgeReparse(ctx, c.Param("id"))
	if err != nil {
		reparseCheckError(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"success": true, "data": result})
}

func reparseCheckError(c *gin.Context, err error) {
	if app, ok := apperrors.IsAppError(err); ok {
		_ = c.Error(&apperrors.AppError{Code: app.Code, HTTPCode: app.HTTPCode, Message: "Reparse check denied"})
		return
	}
	_ = c.Error(apperrors.NewServiceUnavailableError("Reparse check unavailable"))
}
