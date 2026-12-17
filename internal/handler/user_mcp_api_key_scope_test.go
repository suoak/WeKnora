package handler

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	apperrors "github.com/Tencent/WeKnora/internal/errors"
	"github.com/Tencent/WeKnora/internal/middleware"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type scopeTestMembers struct {
	interfaces.TenantMemberService
	get    func(ctx context.Context, userID string, tenantID uint64) (*types.TenantMember, error)
	byUser func(ctx context.Context, userID string) ([]*types.TenantMember, error)
}

func (s *scopeTestMembers) GetMembership(
	ctx context.Context, userID string, tenantID uint64,
) (*types.TenantMember, error) {
	return s.get(ctx, userID, tenantID)
}

func (s *scopeTestMembers) ListByUser(ctx context.Context, userID string) ([]*types.TenantMember, error) {
	return s.byUser(ctx, userID)
}

type scopeTestTenants struct {
	interfaces.TenantService
	byID func(ctx context.Context, id uint64) (*types.Tenant, error)
}

func (s *scopeTestTenants) GetTenantByID(ctx context.Context, id uint64) (*types.Tenant, error) {
	return s.byID(ctx, id)
}

type scopeTestKBs struct {
	interfaces.KnowledgeBaseService
	owned func(ctx context.Context, tenantID uint64) ([]*types.KnowledgeBase, error)
	byID  func(ctx context.Context, id string) (*types.KnowledgeBase, error)
}

func (s *scopeTestKBs) ListKnowledgeBasesByTenantID(
	ctx context.Context, tenantID uint64,
) ([]*types.KnowledgeBase, error) {
	if s.owned == nil {
		return nil, nil
	}
	return s.owned(ctx, tenantID)
}

func (s *scopeTestKBs) GetKnowledgeBaseByIDOnly(ctx context.Context, id string) (*types.KnowledgeBase, error) {
	if s.byID == nil {
		return nil, nil
	}
	return s.byID(ctx, id)
}

func activeMember(tenantID uint64) *types.TenantMember {
	return &types.TenantMember{
		UserID: "tenantless-user", TenantID: tenantID,
		Role: types.TenantRoleContributor, Status: types.TenantMemberStatusActive,
	}
}

func activeTenant(id uint64) *types.Tenant {
	return &types.Tenant{ID: id, Name: "Active Space", Status: "active"}
}

func scopeRequest(tenantID uint64) []userMCPTenantScopeRequest {
	return []userMCPTenantScopeRequest{{TenantID: tenantID, KBScopeMode: types.APIKeyKBScopeAll}}
}

func newScopeOptionsEngine(h *TenantHandler) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(middleware.ErrorHandler())
	r.GET("/scope-options", h.UserMCPAPIKeyScopeOptions)
	return r
}

func TestValidateUserMCPScopesTenantlessActiveMembership(t *testing.T) {
	members := &scopeTestMembers{get: func(context.Context, string, uint64) (*types.TenantMember, error) {
		return activeMember(10015), nil
	}}
	tenants := &scopeTestTenants{byID: func(_ context.Context, id uint64) (*types.Tenant, error) {
		return activeTenant(id), nil
	}}
	h := &TenantHandler{memberService: members, service: tenants, kbService: &scopeTestKBs{}}
	c, _ := scopeTestContext("tenantless-user")

	scopes, err := h.validateUserMCPScopes(c, "tenantless-user", scopeRequest(10015))
	if err != nil {
		t.Fatalf("validateUserMCPScopes error = %v", err)
	}
	if len(scopes) != 1 || scopes[0].TenantID != 10015 || scopes[0].KBScopeMode != types.APIKeyKBScopeAll {
		t.Fatalf("scopes = %+v, want tenant 10015 all-scope", scopes)
	}
}

func scopeTestContext(userID string) (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/mcp-api-keys/scope-options", nil)
	c.Set(types.UserIDContextKey.String(), userID)
	return c, rec
}

func TestValidateUserMCPScopesRejectsMissingOrInactiveMembership(t *testing.T) {
	deletedAt := gorm.DeletedAt{Time: time.Now(), Valid: true}
	cases := map[string]struct {
		member *types.TenantMember
		err    error
	}{
		"no membership":    {member: nil},
		"membership error": {err: stderrors.New("lookup failed")},
		"deleted membership": {member: &types.TenantMember{
			UserID: "tenantless-user", TenantID: 1, Role: types.TenantRoleContributor,
			Status: types.TenantMemberStatusActive, DeletedAt: deletedAt,
		}},
		"suspended membership": {member: &types.TenantMember{
			UserID: "tenantless-user", TenantID: 1,
			Role: types.TenantRoleContributor, Status: types.TenantMemberStatusSuspended,
		}},
		"invited membership": {member: &types.TenantMember{
			UserID: "tenantless-user", TenantID: 1,
			Role: types.TenantRoleContributor, Status: types.TenantMemberStatusInvited,
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			members := &scopeTestMembers{get: func(context.Context, string, uint64) (*types.TenantMember, error) {
				return tc.member, tc.err
			}}
			tenants := &scopeTestTenants{byID: func(_ context.Context, id uint64) (*types.Tenant, error) {
				return activeTenant(id), nil
			}}
			h := &TenantHandler{memberService: members, service: tenants, kbService: &scopeTestKBs{}}
			c, _ := scopeTestContext("tenantless-user")

			_, err := h.validateUserMCPScopes(c, "tenantless-user", scopeRequest(1))
			if err == nil {
				t.Fatal("inactive membership was accepted")
			}
			appErr, ok := err.(*apperrors.AppError)
			if !ok || appErr.Code != apperrors.ErrForbidden || appErr.HTTPCode != http.StatusForbidden {
				t.Fatalf("error = %#v, want forbidden AppError", err)
			}
			if !strings.Contains(err.Error(), "active membership") {
				t.Fatalf("error = %v, want active membership message", err)
			}
		})
	}
}

func TestValidateUserMCPScopesRejectsInactiveOrDeletedTenant(t *testing.T) {
	deletedAt := gorm.DeletedAt{Time: time.Now(), Valid: true}
	cases := map[string]struct {
		tenant *types.Tenant
		err    error
	}{
		"suspended tenant":    {tenant: &types.Tenant{ID: 1, Name: "Suspended", Status: "suspended"}},
		"inactive tenant":     {tenant: &types.Tenant{ID: 1, Name: "Inactive", Status: "inactive"}},
		"blank tenant status": {tenant: &types.Tenant{ID: 1, Name: "Blank", Status: " "}},
		"deleted tenant":      {tenant: &types.Tenant{ID: 1, Name: "Deleted", Status: "active", DeletedAt: deletedAt}},
		"missing tenant":      {tenant: nil},
		"tenant lookup error": {err: stderrors.New("lookup failed")},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			members := &scopeTestMembers{get: func(context.Context, string, uint64) (*types.TenantMember, error) {
				return activeMember(1), nil
			}}
			tenants := &scopeTestTenants{byID: func(context.Context, uint64) (*types.Tenant, error) {
				return tc.tenant, tc.err
			}}
			h := &TenantHandler{memberService: members, service: tenants, kbService: &scopeTestKBs{}}
			c, _ := scopeTestContext("tenantless-user")

			_, err := h.validateUserMCPScopes(c, "tenantless-user", scopeRequest(1))
			if err == nil {
				t.Fatal("inactive tenant was accepted")
			}
			appErr, ok := err.(*apperrors.AppError)
			if !ok || appErr.Code != apperrors.ErrForbidden || appErr.HTTPCode != http.StatusForbidden {
				t.Fatalf("error = %#v, want forbidden AppError", err)
			}
			if !strings.Contains(err.Error(), "not active") {
				t.Fatalf("error = %v, want workspace not active message", err)
			}
		})
	}
}

func TestValidateUserMCPScopesRejectsMissingServices(t *testing.T) {
	cases := map[string]*TenantHandler{
		"missing member service": {service: &scopeTestTenants{}, kbService: &scopeTestKBs{}},
		"missing tenant service": {memberService: &scopeTestMembers{}, kbService: &scopeTestKBs{}},
		"missing kb service":     {memberService: &scopeTestMembers{}, service: &scopeTestTenants{}},
	}
	for name, h := range cases {
		t.Run(name, func(t *testing.T) {
			c, _ := scopeTestContext("tenantless-user")
			_, err := h.validateUserMCPScopes(c, "tenantless-user", scopeRequest(1))
			appErr, ok := err.(*apperrors.AppError)
			if !ok || appErr.Code != apperrors.ErrInternalServer || appErr.HTTPCode != http.StatusInternalServerError {
				t.Fatalf("error = %#v, want internal server AppError", err)
			}
		})
	}
}

func TestUserMCPAPIKeyScopeOptionsFiltersLiveMembershipsAndTenants(t *testing.T) {
	deletedAt := gorm.DeletedAt{Time: time.Now(), Valid: true}
	members := &scopeTestMembers{byUser: func(context.Context, string) ([]*types.TenantMember, error) {
		return []*types.TenantMember{
			nil,
			{TenantID: 0, Role: types.TenantRoleOwner, Status: types.TenantMemberStatusActive},
			{TenantID: 1, Role: types.TenantRoleContributor, Status: types.TenantMemberStatusActive},
			{TenantID: 2, Role: types.TenantRoleContributor, Status: types.TenantMemberStatusSuspended},
			activeMember(3),
			activeMember(4),
			{TenantID: 5, Role: types.TenantRoleViewer, Status: types.TenantMemberStatusActive, DeletedAt: deletedAt},
			activeMember(6),
		}, nil
	}}
	tenants := &scopeTestTenants{byID: func(_ context.Context, id uint64) (*types.Tenant, error) {
		switch id {
		case 1:
			return &types.Tenant{ID: 1, Name: "Active Space", Status: "ACTIVE"}, nil
		case 3:
			return &types.Tenant{ID: 3, Name: "Suspended Space", Status: "suspended"}, nil
		case 4:
			return &types.Tenant{ID: 4, Name: "Deleted Space", Status: "active", DeletedAt: deletedAt}, nil
		case 6:
			return nil, stderrors.New("tenant missing")
		default:
			return &types.Tenant{ID: id, Name: "Unexpected", Status: "active"}, nil
		}
	}}
	kbs := &scopeTestKBs{owned: func(_ context.Context, tenantID uint64) ([]*types.KnowledgeBase, error) {
		if tenantID != 1 {
			return nil, stderrors.New("unexpected tenant KB lookup")
		}
		return []*types.KnowledgeBase{{ID: "kb-1", TenantID: 1, Name: "Private KB"}}, nil
	}}
	h := &TenantHandler{memberService: members, service: tenants, kbService: kbs}
	rec := httptest.NewRecorder()

	newScopeOptionsEngine(h).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/scope-options", nil))
	body := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, body)
	}
	var payload struct {
		Success bool             `json:"success"`
		Data    []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !payload.Success || len(payload.Data) != 1 {
		t.Fatalf("payload = %+v, want one eligible tenant", payload)
	}
	item := payload.Data[0]
	if got := item["tenant_id"]; got != float64(1) {
		t.Fatalf("tenant_id = %v, want 1", got)
	}
	if got := item["tenant_name"]; got != "Active Space" {
		t.Fatalf("tenant_name = %v, want Active Space", got)
	}
	if got := item["role"]; got != string(types.TenantRoleContributor) {
		t.Fatalf("role = %v", got)
	}
	if !strings.Contains(body, "Private KB") {
		t.Fatalf("owned KB missing from response: %s", body)
	}
}

func TestUserMCPAPIKeyScopeOptionsReturnsServerErrorOnDependencyFailures(t *testing.T) {
	cases := map[string]struct {
		members *scopeTestMembers
		tenants *scopeTestTenants
		kbs     *scopeTestKBs
	}{
		"membership list error": {
			members: &scopeTestMembers{byUser: func(context.Context, string) ([]*types.TenantMember, error) {
				return nil, stderrors.New("list failed")
			}},
			tenants: &scopeTestTenants{},
			kbs:     &scopeTestKBs{},
		},
		"owned KB list error": {
			members: &scopeTestMembers{byUser: func(context.Context, string) ([]*types.TenantMember, error) {
				return []*types.TenantMember{activeMember(1)}, nil
			}},
			tenants: &scopeTestTenants{byID: func(context.Context, uint64) (*types.Tenant, error) {
				return activeTenant(1), nil
			}},
			kbs: &scopeTestKBs{owned: func(context.Context, uint64) ([]*types.KnowledgeBase, error) {
				return nil, stderrors.New("kb lookup failed")
			}},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := &TenantHandler{memberService: tc.members, service: tc.tenants, kbService: tc.kbs}
			rec := httptest.NewRecorder()
			newScopeOptionsEngine(h).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/scope-options", nil))
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("status = %d body = %s, want 500", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestUserMCPAPIKeyScopeOptionsRejectsMissingServices(t *testing.T) {
	cases := map[string]*TenantHandler{
		"missing member service": {service: &scopeTestTenants{}, kbService: &scopeTestKBs{}},
		"missing tenant service": {memberService: &scopeTestMembers{}, kbService: &scopeTestKBs{}},
		"missing kb service":     {memberService: &scopeTestMembers{}, service: &scopeTestTenants{}},
	}
	for name, h := range cases {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			newScopeOptionsEngine(h).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/scope-options", nil))
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("status = %d body = %s, want 500", rec.Code, rec.Body.String())
			}
		})
	}
}
