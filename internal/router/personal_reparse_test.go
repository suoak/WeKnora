package router

import (
	"context"
	"net/http/httptest"
	"testing"

	apprepo "github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/config"
	apperrors "github.com/Tencent/WeKnora/internal/errors"
	"github.com/Tencent/WeKnora/internal/middleware"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

var enabledTrue = true

type personalDeleteRouteKnowledge struct {
	interfaces.KnowledgeService
}

func (*personalDeleteRouteKnowledge) GetKnowledgeByIDOnly(context.Context, string) (*types.Knowledge, error) {
	return &types.Knowledge{ID: "doc", TenantID: 7, KnowledgeBaseID: "kb"}, nil
}

type personalDeleteRouteKB struct {
	interfaces.KnowledgeBaseService
}

func (*personalDeleteRouteKB) GetKnowledgeBaseByID(context.Context, string) (*types.KnowledgeBase, error) {
	return nil, apprepo.ErrKnowledgeBaseNotFound
}

type personalReparseRouteService struct {
	interfaces.KnowledgeService
	rejection error
}

func (s personalReparseRouteService) ValidateKnowledgeReparse(context.Context, string) error {
	return s.rejection
}

func TestPersonalReparseAdmissionBeforeDestructiveHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, rejected := range []bool{false, true} {
		service := personalReparseRouteService{}
		if rejected {
			service.rejection = apperrors.NewConflictError("use controlled source recovery")
		}
		guards := &rbacGuards{knowledgeService: service}
		router := gin.New()
		router.Use(middleware.ErrorHandler())
		called := false
		router.POST("/knowledge/:id/reparse", guards.PersonalReparseAdmission("id"), func(c *gin.Context) {
			called = true
			c.JSON(200, gin.H{"success": true})
		})
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest("POST", "/knowledge/doc/reparse", nil))
		require.Equal(t, !rejected, called)
		if rejected {
			require.Equal(t, 409, response.Code)
			require.Contains(t, response.Body.String(), "use controlled source recovery")
		} else {
			require.Equal(t, 200, response.Code)
		}
	}
}

func TestPersonalDocumentDeleteAdmissionDefersOnlyToTrustedAssetPath(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, personal := range []bool{false, true} {
		t.Run(map[bool]string{false: "ordinary", true: "personal-key"}[personal], func(t *testing.T) {
			guards := &rbacGuards{
				cfg:              &config.Config{Tenant: &config.TenantConfig{EnableRBAC: &enabledTrue}},
				knowledgeService: &personalDeleteRouteKnowledge{},
				kbService:        &personalDeleteRouteKB{},
			}
			called := false
			router := gin.New()
			router.Use(middleware.ErrorHandler())
			route := guards.PersonalDocumentDeleteAdmission("id")
			router.DELETE("/knowledge/:id", route, func(c *gin.Context) {
				called = true
				c.JSON(200, gin.H{"success": true})
			})
			req := httptest.NewRequest("DELETE", "/knowledge/doc", nil)
			if personal {
				tenantCtx := context.WithValue(req.Context(), types.TenantIDContextKey, uint64(7))
				ctx := types.WithTenantAPIKeyScope(tenantCtx, types.TenantAPIKeyScope{
					KeyID: 9, ScopeType: types.APIKeyScopeUserMCP,
					Capabilities: types.StringArray{"delete_content"},
				})
				ctx = types.WithCaller(ctx, types.Caller{TenantID: 7, UserID: "owner", Role: types.TenantRoleViewer})
				req = req.WithContext(ctx)
			} else {
				req = req.WithContext(types.WithCaller(context.WithValue(req.Context(),
					types.TenantIDContextKey, uint64(7)),
					types.Caller{TenantID: 7, UserID: "owner", Role: types.TenantRoleContributor}))
			}
			response := httptest.NewRecorder()
			router.ServeHTTP(response, req)
			if personal {
				// The personal path does not inherit a route-context KB grant;
				// the asset lifecycle entry performs its own live authorization.
				require.True(t, called)
				require.Equal(t, 200, response.Code)
			} else {
				// Ordinary callers still require the route KB access resolution.
				require.False(t, called)
				require.NotEqual(t, 200, response.Code)
			}
		})
	}
}
