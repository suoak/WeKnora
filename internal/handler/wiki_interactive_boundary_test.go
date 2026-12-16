package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestWikiAssetInteractiveBoundaryKeepsAuthorityAndErrors(t *testing.T) {
	for _, selected := range []bool{false, true} {
		t.Run(map[bool]string{false: "default_off", true: "selected"}[selected], func(t *testing.T) {
			t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", map[bool]string{false: "false", true: "true"}[selected])
			original := types.WithCaller(context.Background(), types.Caller{TenantID: 7, UserID: "member"})
			original, cancel := context.WithCancel(original)
			defer cancel()
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodGet, "/wiki", nil).WithContext(original)
			dependency := errors.New("database unavailable")
			_, err := readWikiBrowserSnapshot(c, &WikiPageHandler{}, func(ctx context.Context) (string, error) {
				require.True(t, repository.WikiInteractiveReadActive(ctx))
				require.Equal(t, types.CallerFromContext(original), types.CallerFromContext(ctx))
				require.False(t, repository.WikiInteractiveReadActive(original))
				return "discard", dependency
			})
			require.ErrorIs(t, err, dependency)
			cancel()
			_, err = readWikiBrowserSnapshot(c, &WikiPageHandler{}, func(context.Context) (string, error) {
				t.Fatal("canceled read must not run")
				return "", nil
			})
			require.ErrorIs(t, err, context.Canceled)
		})
	}
}
