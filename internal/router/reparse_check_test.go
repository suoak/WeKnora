package router

import (
	"net/http/httptest"
	"testing"

	apperrors "github.com/Tencent/WeKnora/internal/errors"
	"github.com/Tencent/WeKnora/internal/middleware"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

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
			} else {
				require.Equal(t, 1, storageReached)
			}
		})
	}
}
