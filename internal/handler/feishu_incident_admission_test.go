package handler

import (
	"errors"
	"net/http/httptest"
	"testing"

	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/feishusynccontrol"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestIncidentAdmissionReturnsOriginalRunAndNeverRawQueueError(t *testing.T) {
	run := uuid.NewString()
	for _, test := range []struct {
		cause  error
		status int
		code   string
	}{
		{&datasource.SyncAdmissionError{
			Reason: "sync_platform_stopped",
			Cause:  &feishusynccontrol.CanaryRunReservedError{SyncLogID: run},
		}, 409, "manual_canary_run_reserved"},
		{
			feishusynccontrol.UncertainCanaryEnqueue(run, errors.New("private-queue-token-url")),
			503, "manual_canary_enqueue_unconfirmed",
		},
	} {
		gin.SetMode(gin.TestMode)
		response := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(response)
		require.True(t, writeSyncAdmissionFailure(ctx, test.cause))
		require.Equal(t, test.status, response.Code)
		require.Contains(t, response.Body.String(), test.code)
		require.Contains(t, response.Body.String(), run)
		require.Contains(t, response.Body.String(), "lookup_sync_log")
		require.NotContains(t, response.Body.String(), "private-queue-token-url")
	}
}
