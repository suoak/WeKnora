package container

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Tencent/WeKnora/internal/businessdata"
	"github.com/Tencent/WeKnora/internal/handler"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.uber.org/dig"
)

func TestBusinessDataAccessProviderDefaultOff(t *testing.T) {
	for _, runtime := range []*BusinessDataRuntime{nil, {}, {Assembly: &businessdata.RuntimeAssembly{}}} {
		c := dig.New()
		require.NoError(t, c.Provide(func() *BusinessDataRuntime { return runtime }))
		require.NoError(t, c.Provide(provideBusinessDataAccessHandler))
		require.NoError(t, c.Invoke(func(h *handler.BusinessDataAccessHandler) {
			g := gin.New()
			g.GET("/grants", h.GetGrant)
			ctx := context.WithValue(context.Background(), types.SystemAdminContextKey, true)
			ctx = context.WithValue(ctx, types.UserIDContextKey, "admin")
			ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: "admin"})
			r := httptest.NewRequest(http.MethodGet, "/grants", nil).WithContext(ctx)
			r.Header.Set("Authorization", "Bearer synthetic")
			w := httptest.NewRecorder()
			g.ServeHTTP(w, r)
			require.Equal(t, 503, w.Code)
			require.Contains(t, w.Body.String(), "BUSINESS_DATA_DISABLED")
		}))
	}
}

func TestBusinessDataAccessProductionDependencyGraph(t *testing.T) {
	c := BuildContainer(dig.New(dig.DryRun(true)))
	require.NoError(t, c.Invoke(func(*handler.BusinessDataAccessHandler) {}))
}
