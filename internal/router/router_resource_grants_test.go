package router

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/application/service"
	filesvc "github.com/Tencent/WeKnora/internal/application/service/file"
	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// grantRouteFixture serves /r/ through the real catalog and the real
// AssetResourceAccessLoader on a formally migrated database. The URL is minted
// the way production mints it: the catalog file service turns a resource
// reference into an external /r/ link only after the server decides the caller
// may read the bytes.
type grantRouteFixture struct {
	db      *gorm.DB
	engine  *gin.Engine
	catalog interfaces.ResourceCatalog
	files   interfaces.FileService
	shares  *routeGrantShares
	ref     string
	path    string
}

type routeGrantShares struct {
	interfaces.KBShareService
	shared map[string]types.OrgMemberRole
}

func (s *routeGrantShares) CheckTenantKBPermission(
	_ context.Context, kbID string, _ uint64, _ types.TenantRole,
) (types.OrgMemberRole, bool, error) {
	role, ok := s.shared[kbID]
	return role, ok, nil
}

const (
	routeTenant = uint64(1)
	routeKB     = "route-kb"
	routeDoc    = "route-doc"
	routeUser   = "A"
	routeBody   = "granted-body"
)

// newGrantRouteFixture builds one workspace, KB, document and bound resource,
// plus the /r/ route. Files are served by a stub backend so the assertion is
// about authorization, not storage.
func newGrantRouteFixture(t *testing.T) *grantRouteFixture {
	t.Helper()
	t.Setenv("APP_EXTERNAL_URL", "https://weknora.example")
	// Same guards the application installs at boot: without both plugins the
	// legacy source checks are inert and a source-revocation case would pass for
	// the wrong reason.
	base := documentaccess.New(t)
	db, err := types.EnableAssetLifecycleGuards(base.DB)
	require.NoError(t, err)
	db = types.EnableLegacyReadGuards(db)
	// This fixture serves an original source file, whose existing route requires
	// Editor. Viewer-only body/image access is tested separately.
	require.NoError(t, db.Exec("UPDATE tenant_members SET role='contributor' WHERE user_id=? AND tenant_id=?",
		routeUser, routeTenant).Error)
	require.NoError(t, db.Exec(`INSERT INTO knowledge_bases
(id,tenant_id,name,type,embedding_model_id,summary_model_id)
VALUES(?,?,?,'document','','')`, routeKB, routeTenant, "Route fixture").Error)
	require.NoError(t, db.Exec(`INSERT INTO knowledges
(id,tenant_id,knowledge_base_id,type,title,source,file_name,file_hash,parse_status,enable_status,channel)
VALUES(?,?,?,'file','Route doc','synthetic-local','route.md','route-file-hash','completed','enabled','web')`,
		routeDoc, routeTenant, routeKB).Error)

	shares := &routeGrantShares{shared: map[string]types.OrgMemberRole{}}
	loader := service.NewAssetResourceAccessLoader(db, repository.NewTenantAPIKeyRepository(db), shares, nil,
		service.NewDocumentReadPolicy(false, nil), nil)
	catalog := service.NewResourceCatalog(repository.NewResourceRepository(db))
	setter, ok := catalog.(interface {
		SetGrantAuthority(access.GrantAuthorityIssuer, access.IssuedGrantRevalidator)
	})
	require.True(t, ok, "the container wires the same adapter")
	setter.SetGrantAuthority(loader, loader)

	path := "local://1/exports/route.md"
	ref, err := catalog.Register(context.Background(), routeTenant, path, interfaces.ResourceRegistration{
		Kind: "file", OriginalName: "route.md", ContentHash: "route-resource-hash",
	})
	require.NoError(t, err)
	require.NoError(t, db.Exec(`UPDATE resources SET content_hash='route-resource-hash'
WHERE physical_path=?`, path).Error)
	require.NoError(t, catalog.Bind(context.Background(), ref, types.ResourceOwnerKnowledge, routeDoc,
		types.ResourceRelationSourceFile))

	f := &grantRouteFixture{db: db}
	f.catalog, f.shares, f.ref, f.path = catalog, shares, ref, path
	physicalFiles := filesvc.NewBackendScopedFileService("route-fixture-backend", &stubFileService{
		getFile: func(_ context.Context, _ string) (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader(routeBody)), nil
		},
	})
	// Legacy rows have no backend ID. Model the verified legacy-alias adapter
	// the production resolver supplies, rather than an unpinned default driver.
	f.files = filesvc.WithVerifiedLegacyAlias(
		filesvc.NewResourceCatalogFileService(physicalFiles, catalog), "route-fixture-backend", "local")

	engine := gin.New()
	serveResourceGrants(engine, catalog, &stubTenantService{
		get: func(_ context.Context, id uint64) (*types.Tenant, error) {
			return &types.Tenant{ID: id, Status: "active"}, nil
		},
	}, f.files, nil)
	f.engine = engine
	return f
}

// link mints a /r/ URL for the bound resource as the authenticated user, failing
// the test if issuance is denied.
func (f *grantRouteFixture) link(ctx context.Context, t *testing.T) string {
	t.Helper()
	url, err := f.files.GetFileURL(ctx, f.ref)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(url, "https://weknora.example/r/"), "url=%q", url)
	return url
}

// fetch redeems a /r/ URL with no identity at all — exactly what a browser does.
func (f *grantRouteFixture) fetch(t *testing.T, url string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, strings.TrimPrefix(url, "https://weknora.example"), nil)
	recorder := httptest.NewRecorder()
	f.engine.ServeHTTP(recorder, req)
	return recorder
}

func TestResourceGrantHTTPRechecksIssuerAfterStorageOpen(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		t.Run(method, func(t *testing.T) {
			f := newGrantRouteFixture(t)
			url := f.link(routeWebContext(routeUser, routeTenant), t)
			backend := &stubFileService{getFile: func(context.Context, string) (io.ReadCloser, error) {
				require.NoError(t, f.db.Exec(`UPDATE tenant_members SET status='suspended'
WHERE user_id=? AND tenant_id=?`, routeUser, routeTenant).Error)
				return io.NopCloser(strings.NewReader(routeBody)), nil
			}}
			engine := gin.New()
			serveResourceGrants(engine, f.catalog, &stubTenantService{
				get: func(context.Context, uint64) (*types.Tenant, error) {
					return &types.Tenant{ID: routeTenant, Status: "active"}, nil
				},
			}, backend, nil)
			response := httptest.NewRecorder()
			engine.ServeHTTP(response, httptest.NewRequest(method, url, nil))
			require.Equal(t, http.StatusForbidden, response.Code)
			require.NotContains(t, response.Body.String(), routeBody)
			require.Equal(t, "private, no-store", response.Header().Get("Cache-Control"))
		})
	}
}

func TestResourceGrantHTTPRevocationDuringReadDoesNotExposeBytes(t *testing.T) {
	f := newGrantRouteFixture(t)
	url := f.link(routeWebContext(routeUser, routeTenant), t)
	read := false
	backend := &stubFileService{getFile: func(context.Context, string) (io.ReadCloser, error) {
		return &protectDuringFileRead{Reader: strings.NewReader(routeBody), protect: func() {
			read = true
			require.NoError(t, f.db.Exec(`UPDATE tenant_members SET status='suspended'
WHERE user_id=? AND tenant_id=?`, routeUser, routeTenant).Error)
		}}, nil
	}}
	engine := gin.New()
	serveResourceGrants(engine, f.catalog, &stubTenantService{
		get: func(context.Context, uint64) (*types.Tenant, error) {
			return &types.Tenant{ID: routeTenant, Status: "active"}, nil
		},
	}, backend, nil)
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet, url, nil))
	require.True(t, read, "revocation must happen inside Read, after preflight")
	require.NotContains(t, response.Body.String(), routeBody)
	require.Empty(t, response.Body.Bytes(), "bytes read concurrently with revocation must be discarded")
}

func TestResourceGrantHTTPTenantAPIKeyRedeemAndRevoke(t *testing.T) {
	f := newGrantRouteFixture(t)
	tenantID := routeTenant
	require.NoError(t, f.db.Create(&types.TenantAPIKey{
		ID: 102, TenantID: &tenantID,
		ScopeType: types.APIKeyScopeTenant, Name: "HTTP API resource fixture", KeyHash: strings.Repeat("d", 64),
		Capabilities: types.StringArray{string(types.APIKeyCapabilityRetrieve)},
	}).Error)
	ctx := types.WithCaller(context.Background(), types.Caller{
		TenantID: routeTenant,
		UserID:   routeUser, Role: types.TenantRoleOwner,
	})
	ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalAPITenant, ID: "1"})
	ctx = types.WithTenantAPIKeyScope(ctx, types.TenantAPIKeyScope{
		KeyID:     102,
		ScopeType: types.APIKeyScopeTenant, FullAccess: true,
	})
	ctx = types.WithExecutionTenant(ctx, routeTenant)
	url := f.link(ctx, t)
	response := f.fetch(t, url)
	require.Equal(t, http.StatusOK, response.Code)
	require.Equal(t, routeBody, response.Body.String())
	require.NoError(t, f.db.Exec(`UPDATE tenant_api_keys SET revoked_at=CURRENT_TIMESTAMP WHERE id=102`).Error)
	response = f.fetch(t, url)
	require.Contains(t, []int{http.StatusForbidden, http.StatusNotFound}, response.Code)
	require.NotContains(t, response.Body.String(), routeBody)
}

func routeWebContext(user string, tenant uint64) context.Context {
	ctx := types.WithPrincipal(
		types.WithCaller(context.Background(), types.Caller{
			TenantID: tenant, UserID: user, Role: types.TenantRoleViewer,
		}), types.Principal{Type: types.PrincipalWebUser, ID: user})
	ctx = context.WithValue(ctx, types.UserIDContextKey, user)
	return types.WithExecutionTenant(ctx, tenant)
}

func TestResourceGrantRouteServesBoundDocument(t *testing.T) {
	f := newGrantRouteFixture(t)
	url := f.link(routeWebContext(routeUser, routeTenant), t)

	recorder := f.fetch(t, url)
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Equal(t, routeBody, recorder.Body.String())
	require.Equal(t, "nosniff", recorder.Header().Get("X-Content-Type-Options"))
	require.Contains(t, recorder.Header().Get("Content-Disposition"), "route.md")
}

// Every access-loss event must turn the public URL into a bare 404. The cases
// are indistinguishable by design: a caller cannot probe why a link died.
func TestResourceGrantRouteHidesLostAccess(t *testing.T) {
	cases := []struct {
		name string
		lose func(*testing.T, *grantRouteFixture)
	}{
		{"user deactivated", func(t *testing.T, f *grantRouteFixture) {
			require.NoError(t, f.db.Exec(`UPDATE users SET is_active=0 WHERE id=?`, routeUser).Error)
		}},
		{"membership suspended", func(t *testing.T, f *grantRouteFixture) {
			require.NoError(t, f.db.Exec(
				`UPDATE tenant_members SET status='suspended' WHERE user_id=? AND tenant_id=?`,
				routeUser, routeTenant).Error)
		}},
		{"document deleted", func(t *testing.T, f *grantRouteFixture) {
			require.NoError(t, f.db.Exec(`UPDATE knowledges SET deleted_at=CURRENT_TIMESTAMP WHERE id=?`,
				routeDoc).Error)
		}},
		{"knowledge base deleted", func(t *testing.T, f *grantRouteFixture) {
			require.NoError(t, f.db.Exec(`UPDATE knowledge_bases SET deleted_at=CURRENT_TIMESTAMP WHERE id=?`,
				routeKB).Error)
		}},
		{"workspace deactivated", func(t *testing.T, f *grantRouteFixture) {
			require.NoError(t, f.db.Exec(`UPDATE tenants SET status='disabled' WHERE id=?`, routeTenant).Error)
		}},
		{"binding released", func(t *testing.T, f *grantRouteFixture) {
			require.NoError(t, f.db.Exec(`DELETE FROM resource_bindings WHERE owner_id=?`, routeDoc).Error)
		}},
		{"document content changed", func(t *testing.T, f *grantRouteFixture) {
			require.NoError(t, f.db.Exec(`UPDATE knowledges SET file_hash='rewritten', updated_at=CURRENT_TIMESTAMP
WHERE id=?`, routeDoc).Error)
		}},
		{"document moved", func(t *testing.T, f *grantRouteFixture) {
			require.NoError(t, f.db.Exec(`INSERT INTO knowledge_bases
(id,tenant_id,name,type,embedding_model_id,summary_model_id)
VALUES('route-moved',1,'Moved','document','','')`).Error)
			require.NoError(t, f.db.Exec(`UPDATE knowledges SET knowledge_base_id='route-moved' WHERE id=?`,
				routeDoc).Error)
		}},
		{"grant row revoked", func(t *testing.T, f *grantRouteFixture) {
			require.NoError(t, f.db.Exec(
				`UPDATE resource_access_grants SET revoked_at=CURRENT_TIMESTAMP`).Error)
		}},
		{"grant row expired", func(t *testing.T, f *grantRouteFixture) {
			require.NoError(t, f.db.Exec(
				`UPDATE resource_access_grants SET expires_at=?`, time.Now().UTC().Add(-time.Minute)).Error)
		}},
		{"grant row downgraded to legacy", func(t *testing.T, f *grantRouteFixture) {
			require.NoError(t, f.db.Exec(`UPDATE resource_access_grants SET authority_version=0`).Error)
		}},
		{"resource deleted", func(t *testing.T, f *grantRouteFixture) {
			require.NoError(t, f.db.Exec(`UPDATE resources SET state='deleted' WHERE physical_path=?`,
				f.path).Error)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newGrantRouteFixture(t)
			url := f.link(routeWebContext(routeUser, routeTenant), t)
			require.Equal(t, http.StatusOK, f.fetch(t, url).Code, "precondition: link works")

			tc.lose(t, f)
			recorder := f.fetch(t, url)
			require.Equal(t, http.StatusNotFound, recorder.Code)
			require.NotContains(t, recorder.Body.String(), routeBody)
		})
	}
}

// A revoked Feishu/legacy source must retract the link even though the document
// row itself is untouched.
func TestResourceGrantRouteHidesRevokedSource(t *testing.T) {
	f := newGrantRouteFixture(t)
	url := f.link(routeWebContext(routeUser, routeTenant), t)
	require.Equal(t, http.StatusOK, f.fetch(t, url).Code)

	require.NoError(t, f.db.Exec(`INSERT INTO feishu_legacy_resources
(id,tenant_id,knowledge_base_id,data_source_id,external_id,knowledge_id,state)
VALUES('legacy-1',1,?,'ds-1','ext-1',?,'revoked')`, routeKB, routeDoc).Error)
	recorder := f.fetch(t, url)
	require.Equal(t, http.StatusNotFound, recorder.Code)
	require.NotContains(t, recorder.Body.String(), routeBody)
}

// A capability bound to a message whose owner row is gone must stop serving:
// the owner, not just the document, is part of the authority. The resource here
// is claimed only by that message, so nothing else can keep it readable.
func TestResourceGrantRouteHidesDetachedMessageOwner(t *testing.T) {
	f := newGrantRouteFixture(t)
	ctx := routeWebContext(routeUser, routeTenant)
	require.NoError(t, f.db.Exec(`INSERT INTO sessions(id,tenant_id,title) VALUES('route-session',1,'t')`).Error)
	require.NoError(t, f.db.Exec(`INSERT INTO messages(id,request_id,session_id,role,content)
VALUES('route-message','req','route-session','assistant','hello')`).Error)

	messageRef, err := f.catalog.Register(ctx, routeTenant, "local://1/exports/chart.png",
		interfaces.ResourceRegistration{
			Kind: "image", OriginalName: "chart.png", ContentHash: "route-message-content-hash",
		})
	require.NoError(t, err)
	require.NoError(t, f.catalog.Bind(ctx, messageRef, types.ResourceOwnerMessage, "route-message",
		types.ResourceRelationArtifact))

	url, err := f.files.GetFileURL(ctx, messageRef)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, f.fetch(t, url).Code, "a live message owns these bytes")

	require.NoError(t, f.db.Exec(`DELETE FROM messages WHERE id='route-message'`).Error)
	require.Equal(t, http.StatusNotFound, f.fetch(t, url).Code)
	require.NotContains(t, f.fetch(t, url).Body.String(), routeBody)
}

func TestResourceGrantRouteMessageStopsWhenWorkspaceIsUnavailable(t *testing.T) {
	for _, mutation := range []string{"disabled", "deleted"} {
		t.Run(mutation, func(t *testing.T) {
			f := newGrantRouteFixture(t)
			ctx := routeWebContext(routeUser, routeTenant)
			require.NoError(t, f.db.Exec(`INSERT INTO sessions(id,tenant_id,user_id,title)
VALUES('status-session',1,?,'t')`, routeUser).Error)
			require.NoError(t, f.db.Exec(`INSERT INTO messages(id,request_id,session_id,role,content)
VALUES('status-message','req','status-session','assistant','hello')`).Error)
			ref, err := f.catalog.Register(ctx, routeTenant, "local://1/exports/workspace-status.png",
				interfaces.ResourceRegistration{
					Kind: "image", OriginalName: "status.png", ContentHash: "status-image-hash",
				})
			require.NoError(t, err)
			require.NoError(t, f.catalog.Bind(ctx, ref, types.ResourceOwnerMessage,
				"status-message", types.ResourceRelationArtifact))
			url, err := f.files.GetFileURL(ctx, ref)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, f.fetch(t, url).Code)
			if mutation == "disabled" {
				require.NoError(t, f.db.Exec("UPDATE tenants SET status='disabled' WHERE id=?", routeTenant).Error)
			} else {
				require.NoError(t, f.db.Exec("UPDATE tenants SET deleted_at=CURRENT_TIMESTAMP WHERE id=?",
					routeTenant).Error)
			}
			response := f.fetch(t, url)
			require.Equal(t, http.StatusNotFound, response.Code)
			require.NotContains(t, response.Body.String(), routeBody)
			_, err = f.files.GetFileURL(ctx, ref)
			require.Error(t, err, "a cached web identity cannot mint after workspace suspension")
		})
	}
}

// The same bytes can be claimed by two documents. Trashing the origin of one
// capability revokes only that capability; the other document's link keeps
// serving, and a fresh render after restore mints a new working URL.
func TestResourceGrantRouteKeepsSharedBytesForLiveOwner(t *testing.T) {
	f := newGrantRouteFixture(t)
	ctx := routeWebContext(routeUser, routeTenant)
	require.NoError(t, f.db.Exec(`INSERT INTO knowledges
(id,tenant_id,knowledge_base_id,type,title,source,file_name,file_hash,parse_status,enable_status,channel)
VALUES('route-doc-2',1,?,'file','Second','synthetic-local','second.md','route-file-hash','completed','enabled','web')`,
		routeKB).Error)
	require.NoError(t, f.db.Exec(`INSERT INTO resource_bindings(id,resource_id,tenant_id,owner_type,owner_id,relation)
SELECT 'route-binding-2',id,tenant_id,'knowledge','route-doc-2','source_file' FROM resources WHERE physical_path=?`,
		f.path).Error)

	first := f.link(ctx, t)
	var firstGrant types.ResourceAccessGrant
	require.NoError(t, f.db.First(&firstGrant).Error)
	require.Equal(t, routeDoc, firstGrant.OwnerID)

	// Trash the first document's origin exactly as the recycle store does.
	require.NoError(t, f.db.Exec(`UPDATE resource_access_grants SET revoked_at=CURRENT_TIMESTAMP
WHERE owner_type='knowledge' AND owner_id=?`, routeDoc).Error)
	require.Equal(t, http.StatusNotFound, f.fetch(t, first).Code)

	// The second document still claims the bytes, so a fresh render succeeds.
	second := f.link(ctx, t)
	require.NotEqual(t, first, second)
	recorder := f.fetch(t, second)
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Equal(t, routeBody, recorder.Body.String())

	// Restoring the first document does not revive its old token.
	require.Equal(t, http.StatusNotFound, f.fetch(t, first).Code)
}
