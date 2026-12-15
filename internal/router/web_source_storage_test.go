package router

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type webSourceReadMutation struct {
	io.Reader
	mutate func()
}

func (r webSourceReadMutation) Read(p []byte) (int, error) { r.mutate(); return r.Reader.Read(p) }
func (webSourceReadMutation) Close() error                 { return nil }

func TestWebMessageSourceStorageFailureCannotUseGlobalFallback(t *testing.T) {
	engine, opened := newWebSourceTestEngineWithHooks(webSourceContext("user-a", 1), t, webSourceMessage(),
		&types.StoredResource{
			Handle: "WiEbSoUrCeHaNdLe000000", TenantID: 2,
			PhysicalPath: "local://2/exports/chart.png",
		},
		2, access.WebDocumentSelection{Mode: access.WebDocumentsInherit}, nil,
		&webSourceTestHooks{storageError: http.ErrNotSupported})
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet,
		"/sessions/session-1/messages/message-1/sources?file_path="+url.QueryEscape(webSourceRef), nil))
	require.Equal(t, http.StatusForbidden, w.Code)
	require.Empty(t, *opened, "the global file service must not open when owner resolution fails")
}

func TestWebMessageSourceRevalidatesAfterEveryStorageRead(t *testing.T) {
	var user *types.User
	reads := 0
	storage := &stubFileService{getFile: func(ctx context.Context, _ string) (io.ReadCloser, error) {
		require.Equal(t, uint64(2), ctx.Value(types.TenantInfoContextKey).(*types.Tenant).ID)
		require.Equal(t, uint64(1), types.CallerFromContext(ctx).TenantID)
		return webSourceReadMutation{Reader: strings.NewReader("revoked-private-source"), mutate: func() {
			reads++
			user.IsActive = false
		}}, nil
	}}
	engine, _ := newWebSourceTestEngineWithHooks(webSourceContext("user-a", 1), t, webSourceMessage(),
		&types.StoredResource{
			Handle: "WiEbSoUrCeHaNdLe000000", TenantID: 2,
			PhysicalPath: "local://2/exports/chart.png",
		},
		2, access.WebDocumentSelection{Mode: access.WebDocumentsInherit}, storage,
		&webSourceTestHooks{mutateUsers: func(users *webSourceUsers) { user = users.user }})
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet,
		"/sessions/session-1/messages/message-1/sources?file_path="+url.QueryEscape(webSourceRef), nil))
	require.Positive(t, reads)
	require.NotContains(t, w.Body.String(), "revoked-private-source",
		"bytes read during account revocation must be discarded before the response writer")
}
