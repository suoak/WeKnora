package session

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/errors"
	"github.com/Tencent/WeKnora/internal/middleware"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// webScopeUsers is a UserService stub returning one live user.
type webScopeUsers struct {
	interfaces.UserService
	users map[string]*types.User
}

func (s *webScopeUsers) GetUserByID(_ context.Context, id string) (*types.User, error) {
	return s.users[id], nil
}

// webScopeMembers is a TenantMemberService stub with per-(user, tenant) rows.
type webScopeMembers struct {
	interfaces.TenantMemberService
	rows []*types.TenantMember
}

func (s *webScopeMembers) GetMembership(_ context.Context, userID string,
	tenantID uint64,
) (*types.TenantMember, error) {
	for _, row := range s.rows {
		if row.UserID == userID && row.TenantID == tenantID {
			return row, nil
		}
	}
	return nil, nil
}

func (s *webScopeMembers) ListByUser(_ context.Context, userID string) ([]*types.TenantMember, error) {
	var out []*types.TenantMember
	for _, row := range s.rows {
		if row.UserID == userID {
			out = append(out, row)
		}
	}
	return out, nil
}

// webScopeTenants is a TenantService stub keyed by ID.
type webScopeTenants struct {
	interfaces.TenantService
	tenants map[uint64]*types.Tenant
}

func (s *webScopeTenants) GetTenantsByIDs(_ context.Context, ids []uint64) (map[uint64]*types.Tenant, error) {
	out := make(map[uint64]*types.Tenant, len(ids))
	for _, id := range ids {
		if tenant, ok := s.tenants[id]; ok {
			out[id] = tenant
		}
	}
	return out, nil
}

// webScopeKBs is a KnowledgeBaseService stub for catalog listing and the
// explicit-target existence check.
type webScopeKBs struct {
	interfaces.KnowledgeBaseService
	byTenant map[uint64][]*types.KnowledgeBase
	byID     map[string]*types.KnowledgeBase
}

func (s *webScopeKBs) ListKnowledgeBasesByTenantID(_ context.Context, tenantID uint64) ([]*types.KnowledgeBase, error) {
	return s.byTenant[tenantID], nil
}

func (s *webScopeKBs) GetKnowledgeBasesByIDsOnly(_ context.Context, ids []string) ([]*types.KnowledgeBase, error) {
	out := make([]*types.KnowledgeBase, 0, len(ids))
	for _, id := range ids {
		if kb, ok := s.byID[id]; ok {
			out = append(out, kb)
		}
	}
	return out, nil
}

func webScopeFixture() (*Handler, *webScopeKBs) {
	users := &webScopeUsers{users: map[string]*types.User{
		"user-a": {ID: "user-a", IsActive: true},
	}}
	members := &webScopeMembers{rows: []*types.TenantMember{
		{UserID: "user-a", TenantID: 1, Role: types.TenantRoleOwner, Status: types.TenantMemberStatusActive},
		{UserID: "user-a", TenantID: 2, Role: types.TenantRoleViewer, Status: types.TenantMemberStatusActive},
		{UserID: "someone-else", TenantID: 3, Role: types.TenantRoleOwner, Status: types.TenantMemberStatusActive},
	}}
	tenants := &webScopeTenants{tenants: map[uint64]*types.Tenant{
		1: {ID: 1, Name: "Alpha", Status: "active"},
		2: {ID: 2, Name: "Beta", Status: "active"},
		3: {ID: 3, Name: "Gamma", Status: "active"},
	}}
	kbs := &webScopeKBs{
		byTenant: map[uint64][]*types.KnowledgeBase{
			1: {
				{
					ID: "kb-a1", Name: "A1", Type: types.KnowledgeBaseTypeDocument, TenantID: 1,
					IndexingStrategy: types.IndexingStrategy{VectorEnabled: true, KeywordEnabled: true},
				},
				{
					ID: "kb-a-private", Name: "Mine", Type: types.KnowledgeBaseTypeDocument, TenantID: 1,
					PrivateOwnerID: "user-a",
				},
				{
					ID: "kb-a-foreign-private", Name: "Theirs", Type: types.KnowledgeBaseTypeDocument, TenantID: 1,
					PrivateOwnerID: "someone-else",
				},
				{ID: "kb-a-temp", Name: "Temp", Type: types.KnowledgeBaseTypeDocument, TenantID: 1, IsTemporary: true},
			},
			2: {
				{
					ID: "kb-b1", Name: "B1", Type: types.KnowledgeBaseTypeFAQ, TenantID: 2,
					IndexingStrategy: types.IndexingStrategy{VectorEnabled: true, KeywordEnabled: true},
				},
			},
			3: {
				{ID: "kb-c1", Name: "C1", Type: types.KnowledgeBaseTypeDocument, TenantID: 3},
			},
		},
	}
	kbs.byID = map[string]*types.KnowledgeBase{}
	for _, rows := range kbs.byTenant {
		for _, kb := range rows {
			kbs.byID[kb.ID] = kb
		}
	}

	return &Handler{
		webWorkspaceAccess:   access.NewWebWorkspaceAccessResolver(users, members, tenants),
		knowledgebaseService: kbs,
		tenantService:        tenants,
	}, kbs
}

// webPrincipalContext builds the context an authenticated direct Web request
// carries: principal, caller, user id and tenant.
// mustAppError asserts err is an *errors.AppError and returns it.
func mustAppError(t *testing.T, err error) *errors.AppError {
	t.Helper()
	appErr, ok := errors.IsAppError(err)
	if !ok {
		t.Fatalf("expected *errors.AppError, got %T: %v", err, err)
	}
	return appErr
}

func webPrincipalContext(userID string, tenantID uint64, role types.TenantRole) context.Context {
	ctx := context.Background()
	ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: userID})
	ctx = types.WithCaller(ctx, types.Caller{TenantID: tenantID, UserID: userID, Role: role})
	ctx = context.WithValue(ctx, types.UserIDContextKey, userID)
	ctx = context.WithValue(ctx, types.TenantIDContextKey, tenantID)
	return ctx
}

func TestKnowledgeScopeNilBypassesResolverEntirely(t *testing.T) {
	// No resolver configured: the legacy path must not touch it.
	h := &Handler{}
	ctx := webPrincipalContext("user-a", 1, types.TenantRoleOwner)
	got, scope, wsAccess, err := h.admitKnowledgeScope(ctx, &CreateKnowledgeQARequest{Query: "hi"}, []string{"any-kb"})
	require.NoError(t, err)
	assert.Nil(t, scope)
	assert.Nil(t, wsAccess)
	assert.Same(t, ctx, got, "a nil scope must return the caller's context unchanged")
}

func TestKnowledgeScopeRejectsInvalidRequest(t *testing.T) {
	h, _ := webScopeFixture()
	ctx := webPrincipalContext("user-a", 1, types.TenantRoleOwner)
	for name, scope := range map[string]*types.KnowledgeScope{
		"unknown mode":   {Mode: "everything"},
		"empty selected": {Mode: types.KnowledgeScopeModeSelected},
		"tenant in all":  {Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces, TenantIDs: []uint64{2}},
		"zero tenant":    {Mode: types.KnowledgeScopeModeSelected, TenantIDs: []uint64{0}},
		"empty kb id": {
			Mode: types.KnowledgeScopeModeSelected, TenantIDs: []uint64{2}, KnowledgeBaseIDs: []string{""},
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, _, err := h.admitKnowledgeScope(ctx, &CreateKnowledgeQARequest{KnowledgeScope: scope}, nil)
			require.Error(t, err)
			assert.Equal(t, http.StatusBadRequest, mustAppError(t, err).HTTPCode)
		})
	}
}

func TestKnowledgeScopeRejectsNonWebPrincipal(t *testing.T) {
	h, _ := webScopeFixture()
	// An API-key principal is authenticated but not a direct Web user.
	ctx := context.Background()
	ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalAPITenant, ID: "key-1"})
	ctx = types.WithCaller(ctx, types.Caller{TenantID: 1, UserID: "key-1", Role: types.TenantRoleOwner})
	scope := &types.KnowledgeScope{Mode: types.KnowledgeScopeModeCurrentWorkspace}
	_, _, _, err := h.admitKnowledgeScope(ctx, &CreateKnowledgeQARequest{KnowledgeScope: scope}, nil)
	require.Error(t, err)
	assert.Equal(t, http.StatusUnauthorized, mustAppError(t, err).HTTPCode)
}

func TestKnowledgeScopeRejectsForgedWorkspaceAndKnowledgeBases(t *testing.T) {
	h, _ := webScopeFixture()
	ctx := webPrincipalContext("user-a", 1, types.TenantRoleOwner)
	all := &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces}

	t.Run("kb in non-member workspace", func(t *testing.T) {
		_, _, _, err := h.admitKnowledgeScope(ctx, &CreateKnowledgeQARequest{KnowledgeScope: all}, []string{"kb-c1"})
		require.Error(t, err)
		assert.Equal(t, http.StatusForbidden, mustAppError(t, err).HTTPCode)
	})
	t.Run("another user's private kb", func(t *testing.T) {
		request := &CreateKnowledgeQARequest{KnowledgeScope: all}
		_, _, _, err := h.admitKnowledgeScope(ctx, request, []string{"kb-a-foreign-private"})
		require.Error(t, err)
		assert.Equal(t, http.StatusForbidden, mustAppError(t, err).HTTPCode)
	})
	t.Run("temporary kb", func(t *testing.T) {
		request := &CreateKnowledgeQARequest{KnowledgeScope: all}
		_, _, _, err := h.admitKnowledgeScope(ctx, request, []string{"kb-a-temp"})
		require.Error(t, err)
		assert.Equal(t, http.StatusBadRequest, mustAppError(t, err).HTTPCode)
	})
	t.Run("unknown kb", func(t *testing.T) {
		_, _, _, err := h.admitKnowledgeScope(ctx, &CreateKnowledgeQARequest{KnowledgeScope: all}, []string{"nope"})
		require.Error(t, err)
		assert.Equal(t, http.StatusBadRequest, mustAppError(t, err).HTTPCode)
	})
	t.Run("kb filter outside workspaces", func(t *testing.T) {
		scope := &types.KnowledgeScope{
			Mode:             types.KnowledgeScopeModeCurrentWorkspace,
			KnowledgeBaseIDs: []string{"kb-b1"},
		}
		_, _, _, err := h.admitKnowledgeScope(ctx, &CreateKnowledgeQARequest{KnowledgeScope: scope}, nil)
		require.Error(t, err)
		assert.Equal(t, http.StatusForbidden, mustAppError(t, err).HTTPCode)
	})
	t.Run("resolved scope attaches and clones", func(t *testing.T) {
		scoped, normalized, wsAccess, err := h.admitKnowledgeScope(
			ctx, &CreateKnowledgeQARequest{KnowledgeScope: all}, []string{"kb-a1", "kb-b1"})
		require.NoError(t, err)
		require.NotNil(t, normalized)
		require.NotNil(t, wsAccess)
		assert.ElementsMatch(t, []uint64{1, 2}, wsAccess.TenantIDs())
		// The scope travels with the context for downstream retrieval wiring.
		fromCtx, err := access.WebWorkspaceAccessFromContext(scoped)
		require.NoError(t, err)
		assert.ElementsMatch(t, []uint64{1, 2}, fromCtx.TenantIDs())
		// Authorization never rewrites the authenticated Caller.
		assert.Equal(t, "user-a", types.CallerFromContext(scoped).UserID)
		assert.Equal(t, uint64(1), types.CallerFromContext(scoped).TenantID)
	})
}

func withScopedRetrievalWired(t *testing.T, enabled bool) {
	t.Helper()
	previous := scopedRetrievalWired
	scopedRetrievalWired = enabled
	t.Cleanup(func() { scopedRetrievalWired = previous })
}

type webScopeCatalogPayload struct {
	Success bool `json:"success"`
	Data    struct {
		Enabled    *bool             `json:"scoped_retrieval_enabled"`
		Workspaces []json.RawMessage `json:"workspaces"`
	} `json:"data"`
}

func serveKnowledgeScopeCatalog(ctx context.Context, h *Handler) *httptest.ResponseRecorder {
	router := gin.New()
	router.Use(middleware.ErrorHandler())
	router.GET("/catalog", h.KnowledgeScopeCatalog)
	request := httptest.NewRequest(http.MethodGet, "/catalog", nil).WithContext(ctx)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	return recorder
}

func TestKnowledgeScopeCatalogReportsServerRolloutCapability(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("enabled=%t", enabled), func(t *testing.T) {
			withScopedRetrievalWired(t, enabled)
			h, _ := webScopeFixture()
			recorder := serveKnowledgeScopeCatalog(webPrincipalContext("user-a", 1, types.TenantRoleOwner), h)
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			var payload webScopeCatalogPayload
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &payload))
			require.True(t, payload.Success)
			require.NotNil(t, payload.Data.Enabled, "false must be explicit for rollout compatibility")
			require.Equal(t, enabled, *payload.Data.Enabled)
			require.NotNil(t, payload.Data.Workspaces, "workspaces must be an explicit JSON array")
			if enabled {
				require.Len(t, payload.Data.Workspaces, 2)
			} else {
				require.Empty(t, payload.Data.Workspaces)
			}
		})
	}
}

type webScopeFailUsers struct {
	interfaces.UserService
	calls int
}

func (s *webScopeFailUsers) GetUserByID(context.Context, string) (*types.User, error) {
	s.calls++
	return nil, fmt.Errorf("metadata lookup must not run while rollout is disabled")
}

type webScopeFailMembers struct {
	interfaces.TenantMemberService
	getCalls  int
	listCalls int
}

func (s *webScopeFailMembers) GetMembership(context.Context, string, uint64) (*types.TenantMember, error) {
	s.getCalls++
	return nil, fmt.Errorf("membership lookup must not run while rollout is disabled")
}

func (s *webScopeFailMembers) ListByUser(context.Context, string) ([]*types.TenantMember, error) {
	s.listCalls++
	return nil, fmt.Errorf("membership listing must not run while rollout is disabled")
}

type webScopeFailTenants struct {
	interfaces.TenantService
	calls int
}

func (s *webScopeFailTenants) GetTenantsByIDs(context.Context, []uint64) (map[uint64]*types.Tenant, error) {
	s.calls++
	return nil, fmt.Errorf("tenant lookup must not run while rollout is disabled")
}

type webScopeFailKBs struct {
	interfaces.KnowledgeBaseService
	listCalls int
	byIDCalls int
}

func (s *webScopeFailKBs) ListKnowledgeBasesByTenantID(context.Context, uint64) ([]*types.KnowledgeBase, error) {
	s.listCalls++
	return nil, fmt.Errorf("KB listing must not run while rollout is disabled")
}

func (s *webScopeFailKBs) GetKnowledgeBasesByIDsOnly(context.Context, []string) ([]*types.KnowledgeBase, error) {
	s.byIDCalls++
	return nil, fmt.Errorf("KB lookup must not run while rollout is disabled")
}

func TestKnowledgeScopeCatalogDisabledReturnsEmptyCapabilityWithoutMetadataAccess(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withScopedRetrievalWired(t, false)
	ctx := webPrincipalContext("user-a", 1, types.TenantRoleOwner)

	t.Run("nil resolver and nil metadata services", func(t *testing.T) {
		recorder := serveKnowledgeScopeCatalog(ctx, &Handler{})
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		var payload webScopeCatalogPayload
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &payload))
		require.True(t, payload.Success)
		require.NotNil(t, payload.Data.Enabled)
		require.False(t, *payload.Data.Enabled)
		require.NotNil(t, payload.Data.Workspaces)
		require.Empty(t, payload.Data.Workspaces)
		assert.Contains(t, recorder.Body.String(), `"workspaces":[]`)
	})

	t.Run("failing resolver and metadata services are never called", func(t *testing.T) {
		users := &webScopeFailUsers{}
		members := &webScopeFailMembers{}
		tenants := &webScopeFailTenants{}
		kbs := &webScopeFailKBs{}
		h := &Handler{
			webWorkspaceAccess:   access.NewWebWorkspaceAccessResolver(users, members, tenants),
			tenantService:        tenants,
			knowledgebaseService: kbs,
		}
		recorder := serveKnowledgeScopeCatalog(ctx, h)
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		var payload webScopeCatalogPayload
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &payload))
		require.True(t, payload.Success)
		require.NotNil(t, payload.Data.Enabled)
		require.False(t, *payload.Data.Enabled)
		require.NotNil(t, payload.Data.Workspaces)
		require.Empty(t, payload.Data.Workspaces)
		assert.Zero(t, users.calls, "user metadata lookup")
		assert.Zero(t, members.getCalls, "membership lookup")
		assert.Zero(t, members.listCalls, "membership listing")
		assert.Zero(t, tenants.calls, "tenant lookup")
		assert.Zero(t, kbs.listCalls, "KB listing")
		assert.Zero(t, kbs.byIDCalls, "KB lookup")
	})

	t.Run("direct handler without authenticated principal still returns 401", func(t *testing.T) {
		recorder := serveKnowledgeScopeCatalog(context.Background(), &Handler{})
		assert.Equal(t, http.StatusUnauthorized, recorder.Code, recorder.Body.String())
	})

	t.Run("non-Web principal still returns 403", func(t *testing.T) {
		nonWeb := context.Background()
		nonWeb = types.WithPrincipal(nonWeb, types.Principal{Type: types.PrincipalAPITenant, ID: "key-1"})
		recorder := serveKnowledgeScopeCatalog(nonWeb, &Handler{})
		assert.Equal(t, http.StatusForbidden, recorder.Code, recorder.Body.String())
	})
}

func TestKnowledgeScopeCatalogExcludesNonMemberAndForeignPrivate(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withScopedRetrievalWired(t, true)
	h, _ := webScopeFixture()

	router := gin.New()
	router.Use(middleware.ErrorHandler())
	router.GET("/sessions/knowledge-scope/catalog", h.KnowledgeScopeCatalog)

	request := httptest.NewRequest(http.MethodGet, "/sessions/knowledge-scope/catalog", nil)
	request = request.WithContext(webPrincipalContext("user-a", 1, types.TenantRoleOwner))
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	var payload struct {
		Success bool `json:"success"`
		Data    struct {
			Workspaces []struct {
				TenantID       uint64 `json:"tenant_id"`
				TenantName     string `json:"tenant_name"`
				KnowledgeBases []struct {
					ID               string                 `json:"id"`
					Name             string                 `json:"name"`
					Type             string                 `json:"type"`
					TenantID         uint64                 `json:"tenant_id"`
					IndexingStrategy types.IndexingStrategy `json:"indexing_strategy"`
					Capabilities     types.KBCapabilities   `json:"capabilities"`
				} `json:"knowledge_bases"`
			} `json:"workspaces"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &payload))
	require.True(t, payload.Success)

	require.Len(t, payload.Data.Workspaces, 2, "only live member workspaces are advertised")
	byTenant := map[uint64]map[string]bool{}
	names := map[uint64]string{}
	for _, ws := range payload.Data.Workspaces {
		names[ws.TenantID] = ws.TenantName
		ids := map[string]bool{}
		for _, kb := range ws.KnowledgeBases {
			ids[kb.ID] = true
			require.Equal(t, ws.TenantID, kb.TenantID)
		}
		byTenant[ws.TenantID] = ids
	}
	assert.Equal(t, "Alpha", names[1])
	assert.Equal(t, "Beta", names[2])
	assert.True(t, byTenant[1]["kb-a1"])
	assert.True(t, byTenant[1]["kb-a-private"], "a user's own private KB stays selectable")
	assert.False(t, byTenant[1]["kb-a-foreign-private"], "another user's private KB must never appear")
	assert.False(t, byTenant[1]["kb-a-temp"], "temporary KBs are not catalog entries")
	assert.True(t, byTenant[2]["kb-b1"])
	assert.NotContains(t, byTenant, uint64(3), "a workspace the user is not a member of must not leak")

	// Optional metadata the frontend uses to preserve KB filters.
	var kbA1 *struct {
		IndexingStrategy types.IndexingStrategy `json:"indexing_strategy"`
		Capabilities     types.KBCapabilities   `json:"capabilities"`
	}
	for _, ws := range payload.Data.Workspaces {
		for i, kb := range ws.KnowledgeBases {
			if kb.ID == "kb-a1" {
				kbA1 = &struct {
					IndexingStrategy types.IndexingStrategy `json:"indexing_strategy"`
					Capabilities     types.KBCapabilities   `json:"capabilities"`
				}{ws.KnowledgeBases[i].IndexingStrategy, ws.KnowledgeBases[i].Capabilities}
			}
		}
	}
	require.NotNil(t, kbA1)
	assert.True(t, kbA1.IndexingStrategy.VectorEnabled)
	assert.True(t, kbA1.Capabilities.Vector)
	assert.True(t, kbA1.Capabilities.Keyword)
}

func TestKnowledgeScopeCatalogRejectsNonWebPrincipal(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("enabled=%t", enabled), func(t *testing.T) {
			withScopedRetrievalWired(t, enabled)
			ctx := context.Background()
			ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalEmbedVisitor, ID: "visitor-1"})
			recorder := serveKnowledgeScopeCatalog(ctx, &Handler{})
			assert.Equal(t, http.StatusForbidden, recorder.Code, recorder.Body.String())
		})
	}

	withScopedRetrievalWired(t, false)
	missing := serveKnowledgeScopeCatalog(context.Background(), &Handler{})
	assert.Equal(t, http.StatusUnauthorized, missing.Code, missing.Body.String())
}

func TestKnowledgeScopeRequestAndMemoRoundTrip(t *testing.T) {
	body := []byte(`{"query":"q","knowledge_scope":{"mode":"selected","tenant_ids":[2],"knowledge_base_ids":["kb-1"]}}`)
	var request CreateKnowledgeQARequest
	require.NoError(t, json.Unmarshal(body, &request))
	require.NotNil(t, request.KnowledgeScope)
	assert.Equal(t, types.KnowledgeScopeModeSelected, request.KnowledgeScope.Mode)
	assert.Equal(t, []uint64{2}, request.KnowledgeScope.TenantIDs)
	assert.Equal(t, []string{"kb-1"}, request.KnowledgeScope.KnowledgeBaseIDs)

	// An omitted field is nil, not a zero-valued scope.
	var legacy CreateKnowledgeQARequest
	require.NoError(t, json.Unmarshal([]byte(`{"query":"q"}`), &legacy))
	assert.Nil(t, legacy.KnowledgeScope)

	// Session memo round-trips through JSONB, and legacy rows without the
	// field still scan.
	state := &types.SessionLastRequestState{
		AgentEnabled:   true,
		KnowledgeScope: request.KnowledgeScope.Clone(),
	}
	encoded, err := state.Value()
	require.NoError(t, err)
	var decoded types.SessionLastRequestState
	require.NoError(t, decoded.Scan(encoded))
	require.NotNil(t, decoded.KnowledgeScope)
	assert.Equal(t, request.KnowledgeScope.Mode, decoded.KnowledgeScope.Mode)
	assert.Equal(t, request.KnowledgeScope.TenantIDs, decoded.KnowledgeScope.TenantIDs)

	var legacyState types.SessionLastRequestState
	require.NoError(t, legacyState.Scan([]byte(`{"agent_enabled":true}`)))
	assert.Nil(t, legacyState.KnowledgeScope)

	// The service request carries an independent copy: a later request mutation
	// must not rewrite an in-flight scope.
	rc := &qaRequestContext{
		session:                &types.Session{ID: "s"},
		assistantMessage:       &types.Message{ID: "m"},
		knowledgeScope:         request.KnowledgeScope,
		knowledgeScopeAdmitted: true,
	}
	qaReq := rc.buildQARequest()
	require.NotNil(t, qaReq.KnowledgeScope)
	assert.True(t, qaReq.KnowledgeScopeAdmitted, "admission proof must travel with the scope")
	request.KnowledgeScope.TenantIDs[0] = 99
	assert.Equal(t, []uint64{2}, qaReq.KnowledgeScope.TenantIDs)
}

func TestKnowledgeScopeLegacyQARequestStaysNil(t *testing.T) {
	rc := &qaRequestContext{session: &types.Session{ID: "s"}, assistantMessage: &types.Message{ID: "m"}}
	qaReq := rc.buildQARequest()
	assert.Nil(t, qaReq.KnowledgeScope)
	assert.False(t, qaReq.KnowledgeScopeAdmitted, "a legacy request carries no admission proof")
}
