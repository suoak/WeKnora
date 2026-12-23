package handler

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/journal"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/recycle"
	apperrors "github.com/Tencent/WeKnora/internal/errors"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// ConfigureKnowledgeAssetHandler installs lifecycle orchestration in the existing handler.
func ConfigureKnowledgeAssetHandler(h *KnowledgeHandler, assets *service.AssetLifecycleService) *KnowledgeHandler {
	h.assets = assets
	return h
}

func knowledgeAssetError(err error) error {
	switch {
	case errors.Is(err, service.ErrInvalidAssetRequest):
		return apperrors.NewBadRequestError("无效的知识资产操作请求")
	case errors.Is(err, access.ErrUnauthorized):
		return apperrors.NewUnauthorizedError("登录或凭据已失效")
	case errors.Is(err, access.ErrForbidden), errors.Is(err, access.ErrNotFound),
		errors.Is(err, gorm.ErrRecordNotFound):
		return apperrors.NewForbiddenError("当前无权操作所选知识资产")
	case errors.Is(err, assetlifecycle.ErrApprovalRequired):
		return &apperrors.AppError{
			Code: apperrors.ErrConflict, HTTPCode: http.StatusConflict,
			Message: "该操作超出普通文档回收范围，尚未删除任何文档；请分批移入回收站",
			Details: map[string]any{"reason": "document_batch_restricted"},
		}
	case errors.Is(err, journal.ErrConflict), errors.Is(err, journal.ErrReplayMismatch),
		errors.Is(err, access.ErrResourceAuthorizationChanged):
		return apperrors.NewConflictError("知识资产或当前权限已变化，请刷新后重试")
	case errors.Is(err, recycle.ErrIncomplete):
		return apperrors.NewConflictError("原始文件或资源关系未通过完整性校验，资产已保留")
	case errors.Is(err, recycle.ErrRebuildRequired):
		return apperrors.NewConflictError("当前模型或索引需要重建，文档尚未开放检索")
	default:
		var app *apperrors.AppError
		if errors.As(err, &app) {
			return app
		}
		return apperrors.NewServiceUnavailableError("知识资产操作暂未完成，请保留操作标识后重试")
	}
}

// TrashKnowledgeAssets moves individually authorized documents into recoverable retention.
func (h *KnowledgeHandler) TrashKnowledgeAssets(c *gin.Context) {
	if h.assets == nil {
		_ = c.Error(apperrors.NewServiceUnavailableError("知识资产服务不可用"))
		return
	}
	var request service.AssetTrashRequest
	if err := c.ShouldBindJSON(&request); err != nil {
		_ = c.Error(apperrors.NewBadRequestError("无效的回收请求"))
		return
	}
	if header := c.GetHeader("Idempotency-Key"); header != "" {
		request.OperationID = header
	}
	result, err := h.assets.Trash(c.Request.Context(), request)
	if err != nil {
		_ = c.Error(knowledgeAssetError(err))
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "已移入回收站", "data": gin.H{
		"records": result, "deleted_count": len(result),
	}})
}

// RestoreKnowledgeAssets restores original assets after current authorization and integrity checks.
func (h *KnowledgeHandler) RestoreKnowledgeAssets(c *gin.Context) {
	if h.assets == nil {
		_ = c.Error(apperrors.NewServiceUnavailableError("知识资产服务不可用"))
		return
	}
	var request service.AssetRestoreRequest
	if err := c.ShouldBindJSON(&request); err != nil {
		_ = c.Error(apperrors.NewBadRequestError("无效的恢复请求"))
		return
	}
	if header := c.GetHeader("Idempotency-Key"); header != "" {
		request.OperationID = header
	}
	result, err := h.assets.Restore(c.Request.Context(), request)
	if err != nil {
		_ = c.Error(knowledgeAssetError(err))
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "知识资产已恢复", "data": gin.H{"records": result}})
}

// ListKnowledgeAssets returns a current-authority recycle metadata projection.
func (h *KnowledgeHandler) ListKnowledgeAssets(c *gin.Context) {
	if h.assets == nil {
		_ = c.Error(apperrors.NewServiceUnavailableError("知识资产服务不可用"))
		return
	}
	page, _ := strconv.Atoi(c.Query("page"))
	size, _ := strconv.Atoi(c.Query("page_size"))
	query := service.AssetRecycleQuery{
		Scope: c.Query("scope"), KBID: c.Query("knowledge_base_id"),
		Search: c.Query("search"), Page: page, PageSize: size,
	}
	result, err := h.assets.List(c.Request.Context(), query)
	if err != nil {
		_ = c.Error(knowledgeAssetError(err))
		return
	}
	// List computes the live permission/redaction projection without a page
	// cache. Serialize it immediately; a second identical query adds no fence.
	c.JSON(http.StatusOK, gin.H{"success": true, "data": result})
}

// Deletion preflight metadata is intentionally discarded before lifecycle
// admission; successful mutations do not disclose source bodies or file links.
func (h *KnowledgeHandler) trashKnownKnowledge(c *gin.Context, ids []string, reason, kb string) {
	h.trashKnownKnowledgeWithOperation(c, ids, reason, kb, c.GetHeader("Idempotency-Key"))
}

func (h *KnowledgeHandler) trashKnownKnowledgeWithOperation(
	c *gin.Context, ids []string, reason, kb, operationID string,
) {
	result, err := h.assets.Trash(types.WithLegacyReadScope(c.Request.Context()), service.AssetTrashRequest{
		IDs: ids, Reason: reason, KnowledgeBaseID: kb, OperationID: operationID,
	})
	if err != nil {
		_ = c.Error(knowledgeAssetError(err))
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "已移入回收站", "data": gin.H{
		"records": result, "deleted_count": len(result),
	}})
}

func personalKBReasonText(reason assetlifecycle.PersonalKBReason) string {
	return service.PersonalKBReasonMessage(reason)
}

// ConfigureKnowledgeBaseAssetHandler installs the lifecycle service onto the
// knowledge-base handler for the dedicated personal container recovery path.
func ConfigureKnowledgeBaseAssetHandler(
	h *KnowledgeBaseHandler, assets *service.AssetLifecycleService,
) *KnowledgeBaseHandler {
	h.assets = assets
	return h
}

// PersonalKBTrash moves a server-qualified personal knowledge base to retention.
func (h *KnowledgeBaseHandler) PersonalKBTrash(c *gin.Context) {
	if h.assets == nil {
		_ = c.Error(apperrors.NewServiceUnavailableError("知识资产服务不可用"))
		return
	}
	id := c.Param("id")
	if id == "" {
		_ = c.Error(apperrors.NewBadRequestError("knowledge base ID is required"))
		return
	}
	if err := types.AuthorizeTenantAPIKeyKnowledgeBases(c.Request.Context(), id); err != nil {
		_ = c.Error(err) // caller should not reach this route with a key; fail closed
		return
	}
	result, err := h.assets.PersonalKBTrash(c.Request.Context(), service.PersonalKBTrashRequest{
		KnowledgeBaseID: id, OperationID: c.GetHeader("Idempotency-Key"),
	})
	if err != nil {
		_ = c.Error(service.PersonalKBRecoveryHTTPError(err))
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "知识库已移入回收站", "data": result})
}

// PersonalKBRestore restores a qualified personal knowledge-base container.
func (h *KnowledgeBaseHandler) PersonalKBRestore(c *gin.Context) {
	if h.assets == nil {
		_ = c.Error(apperrors.NewServiceUnavailableError("知识资产服务不可用"))
		return
	}
	var req struct {
		RecordID string `json:"record_id" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		_ = c.Error(apperrors.NewBadRequestError("无效的恢复请求"))
		return
	}
	if pathID := c.Param("id"); pathID == "" || pathID != req.RecordID {
		_ = c.Error(apperrors.NewConflictError("恢复记录与请求路径不一致"))
		return
	}
	result, err := h.assets.PersonalKBRestore(c.Request.Context(), service.PersonalKBRestoreRequest{
		RecordID: req.RecordID, OperationID: c.GetHeader("Idempotency-Key"),
	})
	if err != nil {
		_ = c.Error(service.PersonalKBRecoveryHTTPError(err))
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "个人知识库已恢复", "data": result})
}

// ListPersonalKBRecovery returns retained personal containers for the actor.
func (h *KnowledgeBaseHandler) ListPersonalKBRecovery(c *gin.Context) {
	if h.assets == nil {
		_ = c.Error(apperrors.NewServiceUnavailableError("知识资产服务不可用"))
		return
	}
	page, _ := strconv.Atoi(c.Query("page"))
	size, _ := strconv.Atoi(c.Query("page_size"))
	result, err := h.assets.PersonalKBRecycleList(c.Request.Context(), page, size)
	if err != nil {
		_ = c.Error(service.PersonalKBRecoveryHTTPError(err))
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": result})
}
