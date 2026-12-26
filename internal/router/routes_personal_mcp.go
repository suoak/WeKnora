package router

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/mcpserver"
	"github.com/Tencent/WeKnora/internal/middleware"
	"github.com/Tencent/WeKnora/internal/perftrace"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/gin-gonic/gin"
)

func RegisterPersonalMCPRoutes(r *gin.Engine, srv *mcpserver.PersonalServer, tenants interfaces.TenantService, users interfaces.UserService, members interfaces.TenantMemberService, keys interfaces.TenantAPIKeyService, cfg *config.Config) {
	if srv == nil {
		return
	}
	if srv.SharedRoutesEnabled() {
		knowledgeRouter := gin.New()
		knowledgeRouter.ContextWithFallback = true
		for _, path := range []string{"/api/v1/mcp/personal", "/internal/mcp/isolated/personal"} {
			for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
				knowledgeRouter.Handle(method, path, func(knowledgeContext *gin.Context) {
					requestContext := knowledgeContext.Request.Context()
					requestServices, ok := requestContext.Value(personalRequestServicesKey{}).(personalRequestServices)
					if !ok {
						knowledgeContext.AbortWithStatus(http.StatusUnauthorized)
						return
					}
					authenticate := middleware.PersonalMCPAuth(tenants, requestServices.users,
						members, requestServices.keys, cfg)
					authenticate(knowledgeContext)
				}, func(knowledgeContext *gin.Context) {
					handler := srv.Handler()
					if knowledgeContext.Request.URL.EscapedPath() == "/internal/mcp/isolated/personal" {
						handler = srv.IsolatedHandler()
					}
					handler.ServeHTTP(knowledgeContext.Writer, knowledgeContext.Request)
				})
			}
		}
		for _, path := range []string{"/api/v1/mcp/personal", "/internal/mcp/isolated/personal"} {
			for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete, http.MethodOptions} {
				r.Handle(method, path, personalPerformanceTrace, func(c *gin.Context) {
					requestKeys, requestUsers := service.NewPersonalRequestServices(keys, users)
					provider := service.NewBusinessDataIdentityProvider(requestKeys, requestUsers)
					// A private nested Gin router preserves the original middleware
					// contract. Its failed knowledge response can be buffered during
					// discovery without committing the independent business response.
					requestContext := context.WithValue(c.Request.Context(), personalRequestServicesKey{},
						personalRequestServices{keys: requestKeys, users: requestUsers})
					srv.ServeShared(c.Writer, c.Request.WithContext(requestContext), provider, knowledgeRouter)
				})
			}
		}
		return
	}
	auth := middleware.PersonalMCPAuth(tenants, users, members, keys, cfg)
	for _, method := range []string{"GET", "POST", "DELETE"} {
		if !srv.Enabled() {
			r.Handle(method, "/api/v1/mcp/personal", gin.WrapH(srv.Handler()))
			continue
		}
		r.Handle(method, "/api/v1/mcp/personal", personalPerformanceTrace, auth, gin.WrapH(srv.Handler()))
		r.Handle(method, "/internal/mcp/isolated/personal", personalPerformanceTrace, auth,
			gin.WrapH(srv.IsolatedHandler()))
	}
}

type (
	personalRequestServicesKey struct{}
	personalRequestServices    struct {
		keys  interfaces.TenantAPIKeyService
		users interfaces.UserService
	}
)

// personalPerformanceTrace emits one bounded metrics record, without RPC inputs.
func personalPerformanceTrace(c *gin.Context) {
	ctx, trace := perftrace.New(c.Request.Context())
	c.Request = c.Request.WithContext(ctx)
	if trace != nil {
		c.Header("X-KnowHub-Perf-ID", trace.ID())
	}
	defer func() {
		if trace != nil {
			raw, err := json.Marshal(trace.Summary())
			if err == nil {
				// The request context intentionally suppresses arbitrary payload logs.
				// Emit only this server-owned, anonymous numeric projection outside it.
				logger.Infof(context.Background(), "[PersonalMCPPerf] %s", string(raw))
			}
		}
	}()
	c.Next()
}
