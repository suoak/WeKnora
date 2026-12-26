package handler

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"

	"github.com/Tencent/WeKnora/internal/businessdata"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/gin-gonic/gin"
)

// BusinessDataAccessAdmin is the existing transactional grant-management port.
type BusinessDataAccessAdmin interface {
	Get(context.Context, businessdata.AccessAdminPrincipal,
		businessdata.AccessGrantScope) (businessdata.AccessGrantSnapshot, error)
	Put(context.Context, businessdata.AccessAdminPrincipal,
		businessdata.AccessGrantChange) (businessdata.AccessGrantSnapshot, error)
}

// BusinessDataAccessHandler adapts authenticated JWT sessions to grant Get/Put.
type BusinessDataAccessHandler struct{ access BusinessDataAccessAdmin }

// NewBusinessDataAccessHandler performs no IO; nil means the module is disabled.
func NewBusinessDataAccessHandler(access BusinessDataAccessAdmin) *BusinessDataAccessHandler {
	return &BusinessDataAccessHandler{access: access}
}

func accessHTTPActor(c *gin.Context) (businessdata.AccessAdminPrincipal, bool) {
	c.Header("Cache-Control", "private, no-store")
	ctx := logger.WithPrivatePayload(c.Request.Context())
	c.Request = c.Request.WithContext(ctx)
	p, ok := types.PrincipalFromContext(ctx)
	userID, userOK := types.UserIDFromContext(ctx)
	_, key := types.TenantAPIKeyScopeFromContext(ctx)
	auth := c.Request.Header.Values("Authorization")
	// Reuse explicit Bearer authentication; cookie/header role claims are not
	// session authority. The PG port rechecks the live actor inside its tx.
	if !ok || !userOK || p.ID != userID || p.Type != types.PrincipalWebUser || p.ID == "" || key ||
		!types.IsSystemAdminFromContext(ctx) || len(auth) != 1 ||
		!strings.HasPrefix(auth[0], "Bearer ") || len(auth[0]) <= len("Bearer ") {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"code": businessdata.CodePermissionDenied})
		return businessdata.AccessAdminPrincipal{}, false
	}
	return businessdata.AccessAdminPrincipal{UserID: p.ID, Kind: "jwt"}, true
}

func accessHTTPError(c *gin.Context, err error) {
	var conflict *businessdata.AccessGrantConflict
	if errors.As(err, &conflict) {
		c.JSON(http.StatusConflict, gin.H{"code": "VERSION_CONFLICT", "current_version": conflict.CurrentVersion})
		return
	}
	code := businessdata.CodeCoordinatorUnavailable
	var fixed *businessdata.Error
	if errors.As(err, &fixed) && fixed != nil && fixed.Code.Valid() {
		code = fixed.Code
	}
	status := http.StatusServiceUnavailable
	switch code {
	case businessdata.CodePermissionDenied, businessdata.CodeUnauthenticated:
		status = http.StatusForbidden
	case businessdata.CodeInvalidArguments:
		status = http.StatusBadRequest
	}
	if !code.Valid() {
		code = businessdata.CodeCoordinatorUnavailable
	}
	c.JSON(status, gin.H{"code": code})
}

func (h *BusinessDataAccessHandler) ready(c *gin.Context) bool {
	if h == nil || h.access == nil {
		accessHTTPError(c, &businessdata.Error{Code: businessdata.CodeBusinessDataDisabled})
		return false
	}
	return true
}

// GetGrant reads exactly one tuple; it does not enumerate users or sources.
func (h *BusinessDataAccessHandler) GetGrant(c *gin.Context) {
	actor, ok := accessHTTPActor(c)
	if !ok || !h.ready(c) {
		return
	}
	if len(c.Request.URL.RawQuery) > 4096 {
		accessHTTPError(c, &businessdata.Error{Code: businessdata.CodeInvalidArguments})
		return
	}
	query, err := url.ParseQuery(c.Request.URL.RawQuery)
	if err != nil || len(query) != 3 {
		accessHTTPError(c, &businessdata.Error{Code: businessdata.CodeInvalidArguments})
		return
	}
	for _, key := range []string{"user_id", "source_id", "table_id"} {
		if len(query[key]) != 1 || query[key][0] == "" {
			accessHTTPError(c, &businessdata.Error{Code: businessdata.CodeInvalidArguments})
			return
		}
	}
	result, err := h.access.Get(c.Request.Context(), actor, businessdata.AccessGrantScope{
		UserID: query.Get("user_id"), SourceID: query.Get("source_id"), TableID: query.Get("table_id"),
	})
	if err != nil {
		accessHTTPError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": result})
}

// PutGrant preserves the strict CAS/opUUID/full-replacement core contract.
func (h *BusinessDataAccessHandler) PutGrant(c *gin.Context) {
	actor, ok := accessHTTPActor(c)
	if !ok || !h.ready(c) {
		return
	}
	mediaType, _, err := mime.ParseMediaType(c.GetHeader("Content-Type"))
	if err != nil || mediaType != "application/json" {
		c.JSON(http.StatusUnsupportedMediaType, gin.H{"code": businessdata.CodeInvalidArguments})
		return
	}
	if c.Request.URL.RawQuery != "" {
		accessHTTPError(c, &businessdata.Error{Code: businessdata.CodeInvalidArguments})
		return
	}
	if c.Request.Body == nil {
		accessHTTPError(c, &businessdata.Error{Code: businessdata.CodeInvalidArguments})
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 64<<10)
	raw, err := io.ReadAll(c.Request.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"code": businessdata.CodeInvalidArguments})
		} else {
			accessHTTPError(c, &businessdata.Error{Code: businessdata.CodeInvalidArguments})
		}
		return
	}
	change, err := businessdata.DecodeAccessGrantChange(raw)
	if err != nil {
		accessHTTPError(c, err)
		return
	}
	result, err := h.access.Put(c.Request.Context(), actor, change)
	if err != nil {
		accessHTTPError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": result})
}
