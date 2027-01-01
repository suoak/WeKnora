package handler

import (
	"errors"
	"net/http"

	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/datasource/connector/feishu/core"
	"github.com/Tencent/WeKnora/internal/feishusynccontrol"
	"github.com/gin-gonic/gin"
)

func writeSyncAdmissionFailure(c *gin.Context, err error) bool {
	var reserved *feishusynccontrol.CanaryRunReservedError
	if errors.As(err, &reserved) {
		c.JSON(http.StatusConflict, gin.H{
			"error": "受控同步已预留，请查询该次同步记录",
			"code":  "manual_canary_run_reserved", "sync_log_id": reserved.SyncLogID,
			"recovery_action": "lookup_sync_log",
		})
		return true
	}
	var uncertain *feishusynccontrol.CanaryEnqueueUncertainError
	if errors.As(err, &uncertain) {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"error": "受控同步入队尚未确认，请查询原同步记录",
			"code":  "manual_canary_enqueue_unconfirmed", "sync_log_id": uncertain.SyncLogID,
			"recovery_action": "lookup_sync_log",
		})
		return true
	}
	// Preserve service-level sentinel identity and text for existing callers.
	if errors.Is(err, datasource.ErrLegacyFeishuSyncSuspended) {
		err = &datasource.SyncAdmissionError{Reason: "sync_platform_stopped", Cause: err}
	} else if errors.Is(err, datasource.ErrLegacyFeishuSourceNotAllowed) {
		err = &datasource.SyncAdmissionError{Reason: "sync_source_not_approved", Cause: err}
	}
	var rejected *datasource.SyncAdmissionError
	code, message, status := "", "", http.StatusConflict
	protection, recoveryAction := "", ""
	if errors.As(err, &rejected) {
		code = rejected.Reason
		switch code {
		case "sync_source_paused":
			message = "数据源已暂停"
		case "sync_source_protected":
			message = "数据源暂不可同步，请联系管理员"
			protection = rejected.ProtectionState
			switch protection {
			case "hold":
				message = "来源需要重新核验，请重新保存数据源配置后同步"
				recoveryAction = "save_source_configuration"
			case "revoked":
				message = "数据源已保留，来源授权已撤销，需要重新授权后同步"
				recoveryAction = "reauthorize_source"
			}
		case "sync_source_permission_denied":
			message = "当前账号无权同步此来源"
			status = http.StatusForbidden
		case "sync_policy_expired":
			message = "飞书同步策略已到期，请联系管理员恢复"
		case "sync_source_not_approved":
			message = "该来源尚未启用同步，请联系管理员"
		case "sync_source_config_changed":
			message = "来源配置已变化，请保存最新配置后重试"
		case "sync_source_authority_changed":
			message = "来源授权已变化，请联系管理员核验"
			status = http.StatusForbidden
		case "sync_recovery_review_pending":
			message = "飞书同步服务正在恢复，请联系管理员"
		case "sync_platform_stopped":
			message = "飞书同步安全校验未通过，请查看来源或服务错误详情"
			status = http.StatusServiceUnavailable
		case "sync_safety_unavailable", "sync_service_rechecking":
			message = "飞书同步状态暂时无法确认，系统将重新检查，请稍后重试"
			status = http.StatusServiceUnavailable
		default:
			code = "sync_safety_unavailable"
			message = "飞书同步状态暂时无法确认，系统将重新检查，请稍后重试"
			status = http.StatusServiceUnavailable
		}
	} else if errors.Is(err, core.ErrAuth) {
		code, message, status = "sync_feishu_authorization_expired", "飞书授权失效，请重新授权", http.StatusForbidden
	} else if errors.Is(err, datasource.ErrSyncAlreadyRunning) {
		code, message = "sync_already_running", "同步中，请查看实际同步进度"
	} else {
		return false
	}
	body := gin.H{"error": message, "code": code}
	if recoveryAction != "" {
		body["protection_state"], body["recovery_action"] = protection, recoveryAction
	}
	c.JSON(status, body)
	return true
}
