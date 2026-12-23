package service

import (
	"errors"
	"net/http"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	apperrors "github.com/Tencent/WeKnora/internal/errors"
	"github.com/stretchr/testify/require"
)

func TestPersonalKBRecoveryForbiddenKeepsContractAndAddsReason(t *testing.T) {
	for _, reason := range []assetlifecycle.PersonalKBReason{
		assetlifecycle.KBReasonNotPersonalHome,
		assetlifecycle.KBReasonNotSolePersonalOwner,
	} {
		err := personalKBRecycleForbidden(reason)
		require.ErrorIs(t, err, access.ErrForbidden)
		mapped := PersonalKBRecoveryHTTPError(err)
		var appErr *apperrors.AppError
		require.True(t, errors.As(mapped, &appErr))
		require.Equal(t, apperrors.ErrForbidden, appErr.Code)
		require.Equal(t, http.StatusForbidden, appErr.HTTPCode)
		require.Equal(t, "当前无权操作此个人知识库", appErr.Message)
		require.Equal(t, map[string]any{"reason": string(reason)}, appErr.Details)
	}
	// Generic forbidden errors (for example API key principals) keep the bare
	// 403 contract without an applicability reason.
	mapped := PersonalKBRecoveryHTTPError(access.ErrForbidden)
	var appErr *apperrors.AppError
	require.True(t, errors.As(mapped, &appErr))
	require.Equal(t, apperrors.ErrForbidden, appErr.Code)
	require.Equal(t, http.StatusForbidden, appErr.HTTPCode)
	require.Equal(t, "当前无权操作此个人知识库", appErr.Message)
	require.Nil(t, appErr.Details)
}
