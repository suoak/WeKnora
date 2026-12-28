package router

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"

	apperrors "github.com/Tencent/WeKnora/internal/errors"
	"github.com/Tencent/WeKnora/internal/middleware"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func (s personalReparseRouteService) ValidateKnowledgeReparseCheck(ctx context.Context, id string) error {
	return s.ValidateKnowledgeReparse(ctx, id)
}

func TestReparseCheckProtocolEquivalentAndRedacted(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, test := range []struct {
		name   string
		err    error
		status int
	}{
		{"ordinary", nil, 200},
		{"unauthorized", apperrors.NewForbiddenError("private path"), 403},
		{"managed", apperrors.NewConflictError("private source").
			WithDetails(map[string]any{"data_source_id": "must-not-leak"}), 409},
		{"unavailable", apperrors.NewServiceUnavailableError("private failure"), 503},
	} {
		t.Run(test.name, func(t *testing.T) {
			guard := &rbacGuards{knowledgeService: personalReparseRouteService{rejection: test.err}}
			r := gin.New()
			r.Use(middleware.ErrorHandler())
			storageReached := 0
			r.GET("/knowledge/:id/reparse-check", guard.
				PersonalReparseCheckAdmission("id"), func(c *gin.Context) {
				storageReached++
				c.JSON(200, gin.H{"success": true})
			})
			response := httptest.NewRecorder()
			r.ServeHTTP(response, httptest.NewRequest("GET", "/knowledge/doc/reparse-check", nil))
			require.Equal(t, test.status, response.Code)
			require.NotContains(t, response.Body.String(), "must-not-leak")
			require.NotContains(t, response.Body.String(), "private")
			if test.err != nil {
				require.Zero(t, storageReached)
				if test.status == 409 {
					require.Contains(t, response.Body.String(), "source_protocol_blocked")
				}
			} else {
				require.Equal(t, 1, storageReached)
			}
		})
	}
}

func TestReparseCheckRedactsDownstreamGuardErrors(t *testing.T) {
	for _, err := range []error{
		apperrors.NewForbiddenError("private-source").WithDetails(map[string]any{"task_id": "private-task"}),
		errors.New("private-sql-error"),
	} {
		guard := &rbacGuards{knowledgeService: personalReparseRouteService{}}
		r := gin.New()
		r.Use(middleware.ErrorHandler())
		r.GET("/knowledge/:id/reparse-check", reparseCheckErrors,
			guard.PersonalReparseCheckAdmission("id"), func(c *gin.Context) {
				_ = c.Error(err)
				c.Abort()
			})
		response := httptest.NewRecorder()
		r.ServeHTTP(response, httptest.NewRequest("GET", "/knowledge/doc/reparse-check", nil))
		require.NotContains(t, response.Body.String(), "private")
		require.NotContains(t, response.Body.String(), "task_id")
		require.Contains(t, []int{403, 503}, response.Code)
	}
}
