package router

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/gin-gonic/gin"
)

type webSourceUsers struct{ user *types.User }

func (u webSourceUsers) GetUserByID(context.Context, string) (*types.User, error) {
	copyUser := *u.user
	return &copyUser, nil
}

type webSourceMembers struct{ members [](*types.TenantMember) }

func (m webSourceMembers) GetMembership(
	_ context.Context, userID string, tenantID uint64,
) (*types.TenantMember, error) {
	for _, member := range m.members {
		if member != nil && member.UserID == userID && member.TenantID == tenantID && !member.DeletedAt.Valid {
			copyMember := *member
			return &copyMember, nil
		}
	}
	return nil, nil
}

func (m webSourceMembers) ListByUser(_ context.Context, userID string) ([]*types.TenantMember, error) {
	var out []*types.TenantMember
	for _, member := range m.members {
		if member != nil && member.UserID == userID && !member.DeletedAt.Valid &&
			member.Status == types.TenantMemberStatusActive {
			copyMember := *member
			out = append(out, &copyMember)
		}
	}
	return out, nil
}

type webSourceKBs map[string]*types.KnowledgeBase

func (k webSourceKBs) GetKnowledgeBaseByIDOnly(_ context.Context, id string) (*types.KnowledgeBase, error) {
	if kb := k[id]; kb != nil {
		copyKB := *kb
		return &copyKB, nil
	}
	return nil, access.ErrNotFound
}

type webSourceKnowledge struct {
	interfaces.KnowledgeService
	rows map[string]*types.Knowledge
}

func (k *webSourceKnowledge) GetKnowledgeByIDOnly(_ context.Context, id string) (*types.Knowledge, error) {
	if row := k.rows[id]; row != nil {
		copyRow := *row
		return &copyRow, nil
	}
	return nil, access.ErrNotFound
}

type webSourceCatalog struct {
	stubResourceCatalog
}

func (c *webSourceCatalog) GetMessageFileBindings(
	_ context.Context, _ uint64, _, _ string,
) (*types.MessageFileBindings, error) {
	return c.fileBindings, nil
}

type webSourceTestHooks struct {
	mutateUsers   func(*webSourceUsers)
	mutateMembers func(*webSourceMembers)
	mutateDocs    func(*webSourceKnowledge)
	storageError  error
}

type webSourceStorageResolver struct {
	interfaces.StorageBackendResolver
	files interfaces.FileService
	err   error
}

func (r webSourceStorageResolver) ResolveFileService(context.Context, *types.Tenant, string, string, string) (
	interfaces.FileService, string, error,
) {
	return r.files, "local", r.err
}

func newWebSourceTestEngine(
	ctx context.Context,
	t *testing.T,
	message *types.Message,
	resource *types.StoredResource,
	kbTenant uint64,
	selection access.WebDocumentSelection,
	storage *stubFileService,
	docMutators ...func(*webSourceKnowledge),
) (*gin.Engine, *[]string) {
	t.Helper()
	hooks := &webSourceTestHooks{}
	if len(docMutators) > 0 {
		hooks.mutateDocs = func(docs *webSourceKnowledge) {
			for _, mutate := range docMutators {
				mutate(docs)
			}
		}
	}
	return newWebSourceTestEngineWithHooks(ctx, t, message, resource, kbTenant, selection, storage, hooks)
}

func newWebSourceTestEngineWithHooks(
	ctx context.Context,
	t *testing.T,
	message *types.Message,
	resource *types.StoredResource,
	kbTenant uint64,
	selection access.WebDocumentSelection,
	storage *stubFileService,
	hooks *webSourceTestHooks,
) (*gin.Engine, *[]string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	t.Setenv("STORAGE_TYPE", "local")
	var opened []string
	if storage == nil {
		storage = &stubFileService{getFile: func(_ context.Context, filePath string) (io.ReadCloser, error) {
			opened = append(opened, filePath)
			return io.NopCloser(strings.NewReader("scoped-source")), nil
		}}
	}
	if hooks == nil {
		hooks = &webSourceTestHooks{}
	}
	users := webSourceUsers{user: &types.User{ID: "user-a", TenantID: 1, IsActive: true}}
	if hooks.mutateUsers != nil {
		hooks.mutateUsers(&users)
	}
	members := webSourceMembers{members: []*types.TenantMember{
		{UserID: "user-a", TenantID: 1, Role: types.TenantRoleAdmin, Status: types.TenantMemberStatusActive},
		{UserID: "user-a", TenantID: 2, Role: types.TenantRoleViewer, Status: types.TenantMemberStatusActive},
	}}
	if hooks.mutateMembers != nil {
		hooks.mutateMembers(&members)
	}
	tenants := &webSourceTenantResolver{tenants: map[uint64]*types.Tenant{
		1: {ID: 1, Name: "A", Status: "active"},
		2: {ID: 2, Name: "B", Status: "active"},
		4: {ID: 4, Name: "D", Status: "active"},
	}}
	resolver := access.NewWebWorkspaceAccessResolver(users, members, tenants)
	kbs := webSourceKBs{
		"kb-b": {ID: "kb-b", TenantID: 2},
		"kb-d": {ID: "kb-d", TenantID: 4},
	}
	docs := &webSourceKnowledge{rows: map[string]*types.Knowledge{
		"doc-b": {
			ID: "doc-b", KnowledgeBaseID: "kb-b", TenantID: 2,
			EnableStatus: "enabled", UpdatedAt: webSourceDocUpdated,
		},
		"doc-d": {
			ID: "doc-d", KnowledgeBaseID: "kb-d", TenantID: 4,
			EnableStatus: "enabled", UpdatedAt: webSourceDocUpdated,
		},
	}}
	if hooks.mutateDocs != nil {
		hooks.mutateDocs(docs)
	}
	bindings := &stubResourceCatalog{
		bound: func(_ context.Context, tenant uint64, kb, _ string) (bool, error) {
			return tenant == kbTenant && kb == "kb-b", nil
		},
		fileBindings: &types.MessageFileBindings{KnowledgeBaseIDs: []string{"kb-b"}},
		resource:     resource,
	}
	catalog := &webSourceCatalog{stubResourceCatalog: *bindings}
	policy := &webSourcePolicy{selection: selection}
	handler := newWebMessageSourceServeHandler(
		&stubMessageFileLookup{get: func(context.Context, string, string) (*types.Message, error) {
			return message, nil
		}},
		&stubTenantService{get: func(_ context.Context, id uint64) (*types.Tenant, error) {
			return &types.Tenant{ID: id, Name: "tenant", Status: "active"}, nil
		}},
		webSourceStorageResolver{files: storage, err: hooks.storageError},
		catalog,
		webSourceKBService{kbs: kbs},
		docs,
		resolver,
		policy,
	)
	engine := gin.New()
	engine.GET("/sessions/:id/messages/:message_id/sources", func(c *gin.Context) {
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}, handler)
	return engine, &opened
}

// webSourceTenantResolver satisfies access.WebTenantLookup while retaining the
// TenantService stub methods used by storage serving.
type webSourceTenantResolver struct {
	stubTenantService
	tenants map[uint64]*types.Tenant
}

func (r *webSourceTenantResolver) GetTenantsByIDs(_ context.Context, ids []uint64) (map[uint64]*types.Tenant, error) {
	out := map[uint64]*types.Tenant{}
	for _, id := range ids {
		if tenant := r.tenants[id]; tenant != nil {
			copyTenant := *tenant
			out[id] = &copyTenant
		}
	}
	return out, nil
}

func (r *webSourceTenantResolver) GetTenantByID(_ context.Context, id uint64) (*types.Tenant, error) {
	if tenant := r.tenants[id]; tenant != nil {
		copyTenant := *tenant
		return &copyTenant, nil
	}
	return nil, access.ErrNotFound
}

type webSourceKBService struct {
	interfaces.KnowledgeBaseService
	kbs webSourceKBs
}

func (s webSourceKBService) GetKnowledgeBaseByIDOnly(ctx context.Context, id string) (*types.KnowledgeBase, error) {
	return s.kbs.GetKnowledgeBaseByIDOnly(ctx, id)
}

type webSourcePolicy struct {
	selection access.WebDocumentSelection
}

func (*webSourcePolicy) CheckKnowledgeBaseRead(context.Context, types.Caller, *types.KnowledgeBase) error {
	return nil
}

func (p *webSourcePolicy) ResolveDocuments(
	context.Context, types.Caller, *types.KnowledgeBase,
) (access.WebDocumentSelection, error) {
	return p.selection, nil
}

func webSourceContext(userID string, tenantID uint64) context.Context {
	ctx := context.Background()
	ctx = context.WithValue(ctx, types.TenantIDContextKey, tenantID)
	ctx = context.WithValue(ctx, types.UserIDContextKey, userID)
	ctx = context.WithValue(ctx, types.TenantRoleContextKey, types.TenantRoleAdmin)
	ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: userID})
	ctx = types.WithCaller(ctx, types.Caller{TenantID: tenantID, UserID: userID, Role: types.TenantRoleAdmin})
	return ctx
}

const webSourceRef = "resource://WiEbSoUrCeHaNdLe000000"

var webSourceDocUpdated = time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)

func webSourceEvidence(knowledgeID, kbID string, tenantID uint64, updated time.Time) *types.SearchResult {
	return &types.SearchResult{
		KnowledgeID: knowledgeID, KnowledgeBaseID: kbID,
		Metadata: map[string]string{
			"tenant_id":             strconv.FormatUint(tenantID, 10),
			"web_source_updated_at": updated.UTC().Format(time.RFC3339Nano),
		},
	}
}

func webSourceMessage() *types.Message {
	return &types.Message{
		ID: "message-1", SessionID: "session-1", Role: "assistant", IsCompleted: true, AgentTenantID: 2,
		Content: "![chart](" + webSourceRef + ")",
		KnowledgeReferences: types.References{{
			KnowledgeID: "doc-b", KnowledgeBaseID: "kb-b", Content: "![chart](" + webSourceRef + ")",
		}},
		ExecutionContext: types.MessageExecutionContext{
			KnowledgeScope: &types.KnowledgeScope{
				Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces,
			},
			KnowledgeEvidence:         types.References{webSourceEvidence("doc-b", "kb-b", 2, webSourceDocUpdated)},
			KnowledgeEvidenceVerified: true,
		},
	}
}

func TestWebMessageSourceRouteServesAllowedWorkspaceBSource(t *testing.T) {
	engine, opened := newWebSourceTestEngine(webSourceContext("user-a", 1), t, webSourceMessage(),
		&types.StoredResource{
			Handle: "WiEbSoUrCeHaNdLe000000", TenantID: 2,
			PhysicalPath: "local://2/exports/chart.png", OriginalName: "chart.png", MimeType: "image/png",
		}, 2, access.WebDocumentSelection{Mode: access.WebDocumentsInherit}, nil)
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet,
		"/sessions/session-1/messages/message-1/sources?file_path="+url.QueryEscape(webSourceRef), nil))
	if w.Code != http.StatusOK || w.Body.String() != "scoped-source" {
		t.Fatalf("status=%d body=%q", w.Code, w.Body.String())
	}
	if len(*opened) != 1 || (*opened)[0] != "local://2/exports/chart.png" {
		t.Fatalf("opened=%v", *opened)
	}
	if strings.Contains(w.Body.String(), "local://") {
		t.Fatal("response leaked a storage locator")
	}
}

func TestWebMessageSourceRouteDeniesWorkspaceDAndRevocationsOpaquely(t *testing.T) {
	messageD := webSourceMessage()
	messageD.Content = "![secret](resource://WiEbSoUrCeD00000000000)"
	messageD.KnowledgeReferences = types.References{{
		KnowledgeID: "doc-d", KnowledgeBaseID: "kb-d", Content: "![secret](resource://WiEbSoUrCeD00000000000)",
	}}
	messageD.ExecutionContext.KnowledgeEvidence = types.References{
		webSourceEvidence("doc-d", "kb-d", 4, webSourceDocUpdated),
	}
	resourceD := &types.StoredResource{
		Handle: "WiEbSoUrCeD00000000000", TenantID: 4, PhysicalPath: "local://4/exports/secret.png",
	}
	t.Run("workspace D and Portal-public denial", func(t *testing.T) {
		engine, opened := newWebSourceTestEngine(webSourceContext("user-a", 1), t, messageD, resourceD, 4,
			access.WebDocumentSelection{Mode: access.WebDocumentsInherit}, nil)
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet,
			"/sessions/session-1/messages/message-1/sources?file_path="+
				url.QueryEscape("resource://WiEbSoUrCeD00000000000"), nil))
		if w.Code != http.StatusForbidden || len(*opened) != 0 {
			t.Fatalf("status=%d opened=%v", w.Code, *opened)
		}
		assertOpaqueNoLocator(t, w, resourceD.PhysicalPath)
	})
	t.Run("disabled user", func(t *testing.T) {
		ctx := webSourceContext("user-a", 1)
		engine, opened := newWebSourceTestEngineWithHooks(ctx, t, webSourceMessage(),
			&types.StoredResource{
				Handle: "WiEbSoUrCeHaNdLe000000", TenantID: 2, PhysicalPath: "local://2/exports/chart.png",
			},
			2, access.WebDocumentSelection{Mode: access.WebDocumentsInherit}, nil,
			&webSourceTestHooks{mutateUsers: func(users *webSourceUsers) {
				users.user.IsActive = false
			}})
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet,
			"/sessions/session-1/messages/message-1/sources?file_path="+url.QueryEscape(webSourceRef), nil))
		if w.Code != http.StatusForbidden || len(*opened) != 0 {
			t.Fatalf("status=%d opened=%v", w.Code, *opened)
		}
		assertOpaqueNoLocator(t, w, "local://2/exports/chart.png")

		forged := context.WithValue(ctx, types.PrincipalContextKey,
			types.Principal{Type: types.PrincipalEmbedChannel, ID: "embed"})
		engine2, opened2 := newWebSourceTestEngine(forged, t, webSourceMessage(),
			&types.StoredResource{
				Handle: "WiEbSoUrCeHaNdLe000000", TenantID: 2, PhysicalPath: "local://2/exports/chart.png",
			},
			2, access.WebDocumentSelection{Mode: access.WebDocumentsInherit}, nil)
		w = httptest.NewRecorder()
		engine2.ServeHTTP(w, httptest.NewRequest(http.MethodGet,
			"/sessions/session-1/messages/message-1/sources?file_path="+url.QueryEscape(webSourceRef), nil))
		if w.Code != http.StatusForbidden || len(*opened2) != 0 {
			t.Fatalf("status=%d opened=%v", w.Code, *opened2)
		}
		assertOpaqueNoLocator(t, w, "local://2/exports/chart.png")
	})
	t.Run("revoked B membership", func(t *testing.T) {
		engine, opened := newWebSourceTestEngineWithHooks(webSourceContext("user-a", 1), t, webSourceMessage(),
			&types.StoredResource{
				Handle: "WiEbSoUrCeHaNdLe000000", TenantID: 2, PhysicalPath: "local://2/exports/chart.png",
			},
			2, access.WebDocumentSelection{Mode: access.WebDocumentsInherit}, nil,
			&webSourceTestHooks{mutateMembers: func(members *webSourceMembers) {
				for _, member := range members.members {
					if member.TenantID == 2 {
						member.Status = types.TenantMemberStatusSuspended
					}
				}
			}})
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet,
			"/sessions/session-1/messages/message-1/sources?file_path="+url.QueryEscape(webSourceRef), nil))
		if w.Code != http.StatusForbidden || len(*opened) != 0 {
			t.Fatalf("status=%d opened=%v", w.Code, *opened)
		}
		assertOpaqueNoLocator(t, w, "local://2/exports/chart.png")
	})
	t.Run("unverified scoped message", func(t *testing.T) {
		message := webSourceMessage()
		message.ExecutionContext.KnowledgeEvidenceVerified = false
		engine, opened := newWebSourceTestEngine(webSourceContext("user-a", 1), t, message,
			&types.StoredResource{
				Handle: "WiEbSoUrCeHaNdLe000000", TenantID: 2, PhysicalPath: "local://2/exports/chart.png",
			},
			2, access.WebDocumentSelection{Mode: access.WebDocumentsInherit}, nil)
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet,
			"/sessions/session-1/messages/message-1/sources?file_path="+url.QueryEscape(webSourceRef), nil))
		if w.Code != http.StatusForbidden || len(*opened) != 0 {
			t.Fatalf("status=%d opened=%v", w.Code, *opened)
		}
		assertOpaqueNoLocator(t, w, "local://2/exports/chart.png")
	})
	t.Run("document restrictions", func(t *testing.T) {
		engine, opened := newWebSourceTestEngine(webSourceContext("user-a", 1), t, webSourceMessage(),
			&types.StoredResource{
				Handle: "WiEbSoUrCeHaNdLe000000", TenantID: 2, PhysicalPath: "local://2/exports/chart.png",
			},
			2, access.WebDocumentSelection{Mode: access.WebDocumentsInherit}, nil, func(docs *webSourceKnowledge) {
				docs.rows["doc-b"].EnableStatus = "disabled"
			})
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet,
			"/sessions/session-1/messages/message-1/sources?file_path="+url.QueryEscape(webSourceRef), nil))
		if w.Code != http.StatusForbidden || len(*opened) != 0 {
			t.Fatalf("status=%d opened=%v", w.Code, *opened)
		}
		assertOpaqueNoLocator(t, w, "local://2/exports/chart.png")
	})
	t.Run("forged source resource", func(t *testing.T) {
		engine, opened := newWebSourceTestEngine(webSourceContext("user-a", 1), t, webSourceMessage(),
			&types.StoredResource{
				Handle: "WiEbSoUrCeHaNdLe000000", TenantID: 2, PhysicalPath: "local://2/exports/chart.png",
			},
			2, access.WebDocumentSelection{Mode: access.WebDocumentsInherit}, nil)
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet,
			"/sessions/session-1/messages/message-1/sources?file_path="+
				url.QueryEscape("resource://Forged000000000000000"), nil))
		if w.Code != http.StatusForbidden && w.Code != http.StatusNotFound {
			t.Fatalf("status=%d", w.Code)
		}
		if len(*opened) != 0 {
			t.Fatalf("opened=%v", *opened)
		}
		assertOpaqueNoLocator(t, w, "local://2/exports/chart.png")
	})
	t.Run("non-web principal", func(t *testing.T) {
		ctx := context.WithValue(webSourceContext("user-a", 1), types.PrincipalContextKey,
			types.Principal{Type: types.PrincipalAPITenant, ID: "api-key"})
		engine, opened := newWebSourceTestEngine(ctx, t, webSourceMessage(),
			&types.StoredResource{
				Handle: "WiEbSoUrCeHaNdLe000000", TenantID: 2, PhysicalPath: "local://2/exports/chart.png",
			},
			2, access.WebDocumentSelection{Mode: access.WebDocumentsInherit}, nil)
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet,
			"/sessions/session-1/messages/message-1/sources?file_path="+url.QueryEscape(webSourceRef), nil))
		if w.Code != http.StatusForbidden || len(*opened) != 0 {
			t.Fatalf("status=%d opened=%v", w.Code, *opened)
		}
	})
}

func assertOpaqueNoLocator(t *testing.T, w *httptest.ResponseRecorder, locator string) {
	t.Helper()
	body := w.Body.String()
	if strings.Contains(body, locator) || strings.Contains(body, "resource://") ||
		strings.Contains(body, "kb-") || strings.Contains(body, "doc-") {
		t.Fatalf("error body leaked metadata: %q", body)
	}
	if len(body) > 100 {
		t.Fatalf("error body is not opaque: %q", body)
	}
}

func TestWebMessageSourceLegacyRouteDoesNotServeScopedMarker(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("STORAGE_TYPE", "local")
	engine := newMessageScopedFilesTestEngine(
		1,
		&stubMessageFileLookup{get: func(context.Context, string, string) (*types.Message, error) {
			message := webSourceMessage()
			message.AgentTenantID = 1
			return message, nil
		}},
		&stubSharedAgentFileLookup{},
		&stubTenantService{get: func(context.Context, uint64) (*types.Tenant, error) {
			t.Fatal("legacy route must not reach storage for a scoped marker message")
			return nil, nil
		}},
		&stubFileService{getFile: func(context.Context, string) (io.ReadCloser, error) {
			t.Fatal("legacy route must not open storage for a scoped marker message")
			return nil, nil
		}},
		&stubResourceCatalog{resource: &types.StoredResource{TenantID: 1, PhysicalPath: "local://1/exports/chart.png"}},
		messageKBShareAuthorizer{},
	)
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet,
		"/sessions/session-1/messages/message-1/files?file_path="+url.QueryEscape(webSourceRef), nil))
	if w.Code != http.StatusForbidden {
		t.Fatalf("status=%d, want 403", w.Code)
	}
}

func TestWebMessageSourceRouteIsWebOnlyAndDefaultDenyForAPIKeys(t *testing.T) {
	gin.SetMode(gin.TestMode)
	g := &rbacGuards{}
	engine := gin.New()
	var matched string
	engine.Use(func(c *gin.Context) {
		matched = c.FullPath()
		c.AbortWithStatus(http.StatusNoContent)
	})
	serveMessageScopedFiles(engine.Group("/api/v1"), g, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	if _, ok := g.apiKeyAuthorizer.Lookup(http.MethodGet, "/api/v1/sessions/s1/messages/m1/sources"); ok {
		t.Fatal("Web message source route must remain default-deny for API keys")
	}
	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/sessions/s1/messages/m1/sources", nil))
	if matched != "/api/v1/sessions/:id/messages/:message_id/sources" {
		t.Fatalf("matched route = %q", matched)
	}
}
