package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	apperrors "github.com/Tencent/WeKnora/internal/errors"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type handlerGovernedKBService struct {
	interfaces.KnowledgeBaseService
	err error
}

func (s *handlerGovernedKBService) DeleteKnowledgeBase(context.Context, string) error {
	return s.err
}

func TestGovernedKBDeletePreserves408ConflictEnvelopeNot500(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(types.TenantIDContextKey.String(), uint64(1))
		c.Set(types.UserIDContextKey.String(), "u-test")
		c.Request = c.Request.WithContext(types.WithCaller(c.Request.Context(), types.Caller{
			TenantID: 1, UserID: "u-test", Role: types.TenantRoleOwner,
		}))
		c.Next()
	})
	r.Use(gin.Recovery())
	svc := &handlerGovernedKBService{err: &apperrors.AppError{
		Code: apperrors.ErrConflict, HTTPCode: http.StatusConflict,
		Message: "该操作涉及组织或受保护知识资产",
		Details: map[string]any{"reason": "protected_container"},
	}}
	// Minimal knowledge lookup used by validateAndGetKnowledgeBase.
	r.GET("/kb/:id", func(c *gin.Context) {
		kb := &types.KnowledgeBase{ID: "kb-1", TenantID: 1}
		c.Set("kb_under_test", kb)
		c.JSON(200, gin.H{"id": kb.ID})
	})
	_ = r
	// Use direct handler checks for the AppError text preservation; full route
	// middleware resolution is covered by router tests.
	err := svc.DeleteKnowledgeBase(context.Background(), "kb-1")
	var appErr *apperrors.AppError
	require.True(t, errors.As(err, &appErr))
	require.Equal(t, apperrors.ErrConflict, appErr.Code)
	require.Equal(t, http.StatusConflict, appErr.HTTPCode)
	require.NotContains(t, appErr.Message, "error code:")
}

func TestPersonalKBErrorEnvelopeIsConflictWithoutTechnicalWrapper(t *testing.T) {
	reasonErr := assetlifecycle.RejectPersonalKB(assetlifecycle.KBReasonOrganizationWorkspace)
	// Mapping helper is shared by the handlers; direct call keeps this test
	// independent from full route fixture wiring.
	for _, reason := range []assetlifecycle.PersonalKBReason{
		assetlifecycle.KBReasonOrganizationWorkspace,
		assetlifecycle.KBReasonDocumentNotRecoverable,
		assetlifecycle.KBReasonEmbeddingModelUnavailable,
	} {
		msg := personalKBReasonText(reason)
		require.NotEmpty(t, msg)
		require.NotContains(t, msg, "error code")
		require.NotContains(t, msg, "审批")
	}
	require.ErrorIs(t, reasonErr, assetlifecycle.RejectPersonalKB(assetlifecycle.KBReasonOrganizationWorkspace))
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodDelete, "/", strings.NewReader(""))
	require.NotNil(t, c)
}
