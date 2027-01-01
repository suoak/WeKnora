package handler

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/Tencent/WeKnora/internal/feishusynccontrol"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/gin-gonic/gin"
)

func automaticIncidentFailure(c *gin.Context, cause error) {
	code, epoch := feishusynccontrol.IncidentFailureDetails(cause)
	status := http.StatusConflict
	if code == "incident_dependency_unavailable" {
		status = http.StatusServiceUnavailable
	}
	detail := gin.H{"code": code, "state_change_confirmed": false}
	if epoch != "" {
		detail["epoch"] = epoch
		detail["next_action"] = "inspect_exact_epoch_receipt_and_commit_reference"
	}
	c.JSON(status, gin.H{"error": detail})
}

func decodeStrictIncidentJSON(c *gin.Context, dst any) error {
	if c.Request == nil || c.Request.Body == nil {
		return io.EOF
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 64<<10)
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return err
	}
	var trailing struct{}
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("trailing JSON content")
		}
		return err
	}
	return nil
}

func (h *DataSourceHandler) automaticIncidentActor(
	c *gin.Context, requireKey bool,
) (*feishusynccontrol.RecoveryManager, string, bool) {
	ctx := c.Request.Context()
	admin, _ := ctx.Value(types.SystemAdminContextKey).(bool)
	actor := types.PrivateKBReadUser(ctx)
	principal, valid := ctx.Value(types.PrincipalContextKey).(types.Principal)
	_, keyed := types.TenantAPIKeyScopeFromContext(ctx)
	if !admin || keyed || actor == "" || !valid || !principal.Valid() ||
		principal.Type != types.PrincipalWebUser || principal.ID != actor {
		c.JSON(http.StatusForbidden, gin.H{"error": "incident_operator_forbidden"})
		return nil, "", false
	}
	if _, status, message := h.getOwnedDataSource(ctx, h.getTenantID(c), c.Param("id")); status != http.StatusOK {
		c.JSON(status, gin.H{"error": message})
		return nil, "", false
	}
	m := feishusynccontrol.Recovery()
	if m == nil || !m.AutomaticServiceManaged() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "incident_recovery_not_configured"})
		return nil, "", false
	}
	if requireKey && !m.IncidentVerificationAvailable() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "incident_verification_key_unavailable"})
		return nil, "", false
	}
	return m, actor, true
}

// FeishuIncidentPlan returns a Web-admin incident plan.
func (h *DataSourceHandler) FeishuIncidentPlan(c *gin.Context) {
	m, actor, ok := h.automaticIncidentActor(c, true)
	if !ok {
		return
	}
	plan, err := m.PlanIncidentAck(c.Request.Context(), c.Param("id"), actor)
	if err != nil {
		automaticIncidentFailure(c, err)
		return
	}
	digest, err := feishusynccontrol.RecoveryDigest(plan)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "incident_plan_failed"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"plan": plan, "plan_sha256": digest})
}

// FeishuIncidentAcknowledge accepts a signed Web-admin incident acknowledgment.
func (h *DataSourceHandler) FeishuIncidentAcknowledge(c *gin.Context) {
	m, actor, ok := h.automaticIncidentActor(c, true)
	if !ok {
		return
	}
	var request struct {
		Plan     feishusynccontrol.IncidentAckPlan           `json:"plan"`
		Approval feishusynccontrol.AutomaticIncidentApproval `json:"approval"`
	}
	if decodeStrictIncidentJSON(c, &request) != nil || request.Plan.SourceID != c.Param("id") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_incident_request"})
		return
	}
	if err := m.AcknowledgeIncident(c.Request.Context(), request.Plan, request.Approval, actor); err != nil {
		automaticIncidentFailure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"status":               "verification_ready",
		"source_id":            request.Plan.SourceID,
		"epoch":                request.Plan.Epoch,
		"requires_manual_sync": true,
	})
}

// FeishuIncidentPromotePlan returns the target-source promotion plan.
func (h *DataSourceHandler) FeishuIncidentPromotePlan(c *gin.Context) {
	m, actor, ok := h.automaticIncidentActor(c, true)
	if !ok {
		return
	}
	plan, err := m.PlanScopedPromote(c.Request.Context(), c.Param("id"), actor)
	if err != nil {
		automaticIncidentFailure(c, err)
		return
	}
	digest, err := feishusynccontrol.RecoveryDigest(plan)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "scoped_promote_plan_failed"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"plan": plan, "plan_sha256": digest})
}

// FeishuIncidentPromote applies a signed target-source promotion.
func (h *DataSourceHandler) FeishuIncidentPromote(c *gin.Context) {
	m, actor, ok := h.automaticIncidentActor(c, true)
	if !ok {
		return
	}
	var request struct {
		Plan     feishusynccontrol.ScopedPromotePlan         `json:"plan"`
		Approval feishusynccontrol.AutomaticIncidentApproval `json:"approval"`
	}
	if decodeStrictIncidentJSON(c, &request) != nil || request.Plan.SourceID != c.Param("id") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_scoped_promote_request"})
		return
	}
	if err := m.PromoteScopedService(c.Request.Context(), request.Plan, request.Approval, actor); err != nil {
		automaticIncidentFailure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"status":    "scoped_service_restored",
		"source_id": request.Plan.SourceID,
		"epoch":     request.Plan.Epoch,
	})
}

// FeishuIncidentAbort closes the controlled incident canary.
func (h *DataSourceHandler) FeishuIncidentAbort(c *gin.Context) {
	m, actor, ok := h.automaticIncidentActor(c, false)
	if !ok {
		return
	}
	if err := m.AbortIncidentCanary(c.Request.Context(), c.Param("id"), actor); err != nil {
		automaticIncidentFailure(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "stopped"})
}

// FeishuIncidentRecoverHeldTask is an explicit single-task operation after the
// signed scoped promote. It grants no new scope and never recreates a task.
func (h *DataSourceHandler) FeishuIncidentRecoverHeldTask(c *gin.Context) {
	m, actor, ok := h.automaticIncidentActor(c, true)
	if !ok {
		return
	}
	executeArchivedHeldTaskRequest(c, h.getTenantID(c), func(request feishusynccontrol.ArchivedHeldTask) error {
		return m.RecoverArchivedHeldTask(c.Request.Context(), actor, request)
	})
}

// Shared decoding/response contract, reached only after the Web admin gate.
func executeArchivedHeldTaskRequest(
	c *gin.Context, tenant uint64, execute func(feishusynccontrol.ArchivedHeldTask) error,
) {
	var request feishusynccontrol.ArchivedHeldTask
	if decodeStrictIncidentJSON(c, &request) != nil || request.SourceID != c.Param("id") ||
		request.TenantID != tenant {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_archived_held_task_request"})
		return
	}
	if err := execute(request); err != nil {
		if errors.Is(err, feishusynccontrol.ErrArchivedHeldTaskMissing) ||
			errors.Is(err, feishusynccontrol.ErrArchivedHeldTaskLookupRequired) {
			code := "archived_held_task_missing"
			if errors.Is(err, feishusynccontrol.ErrArchivedHeldTaskLookupRequired) {
				code = "archived_held_task_lookup_required"
			}
			c.JSON(http.StatusConflict, gin.H{"error": gin.H{
				"code":          code,
				"retry_allowed": false, "next_action": "inspect_original_task_and_sql_run",
			}})
			return
		}
		automaticIncidentFailure(c, err)
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"status": "original_task_queued", "business_complete": false})
}
