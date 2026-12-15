package access

import (
	"context"
	"errors"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

var (
	_ WebUserLookup       = (interfaces.UserService)(nil)
	_ WebMembershipLookup = (interfaces.TenantMemberService)(nil)
	_ WebTenantLookup     = (interfaces.TenantService)(nil)
)

type stubWebUsers struct {
	users map[string]*types.User
	err   error
}

func (s *stubWebUsers) GetUserByID(_ context.Context, id string) (*types.User, error) {
	if s.err != nil {
		return nil, s.err
	}
	u := s.users[id]
	if u == nil {
		return nil, nil
	}
	userCopy := *u
	return &userCopy, nil
}

type stubWebMembers struct {
	members map[string][]*types.TenantMember
	getErr  error
	listErr error
}

func (s *stubWebMembers) GetMembership(_ context.Context, userID string, tenantID uint64) (*types.TenantMember, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	for _, m := range s.members[userID] {
		if m != nil && m.TenantID == tenantID && !m.DeletedAt.Valid {
			memberCopy := *m
			return &memberCopy, nil
		}
	}
	return nil, nil
}

func (s *stubWebMembers) ListByUser(_ context.Context, userID string) ([]*types.TenantMember, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	rows := s.members[userID]
	out := make([]*types.TenantMember, 0, len(rows))
	for _, m := range rows {
		if m == nil || m.DeletedAt.Valid {
			continue
		}
		memberCopy := *m
		out = append(out, &memberCopy)
	}
	return out, nil
}

type stubWebTenants struct {
	tenants map[uint64]*types.Tenant
	err     error
}

func (s *stubWebTenants) GetTenantsByIDs(_ context.Context, ids []uint64) (map[uint64]*types.Tenant, error) {
	if s.err != nil {
		return nil, s.err
	}
	out := make(map[uint64]*types.Tenant, len(ids))
	for _, id := range ids {
		if t := s.tenants[id]; t != nil {
			tenantCopy := *t
			out[id] = &tenantCopy
		}
	}
	return out, nil
}

func webUserContext(userID string, tenantID uint64, role types.TenantRole) context.Context {
	ctx := context.Background()
	ctx = context.WithValue(ctx, types.UserIDContextKey, userID)
	ctx = context.WithValue(ctx, types.TenantIDContextKey, tenantID)
	ctx = context.WithValue(ctx, types.TenantRoleContextKey, role)
	ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: userID})
	ctx = types.WithCaller(ctx, types.Caller{TenantID: tenantID, UserID: userID, Role: role})
	return ctx
}

func newWebWorkspaceFixture() (*WebWorkspaceAccessResolver, *stubWebUsers, *stubWebMembers, *stubWebTenants) {
	users := &stubWebUsers{
		users: map[string]*types.User{
			"user-a": {
				ID:                  "user-a",
				TenantID:            1,
				IsActive:            true,
				CanAccessAllTenants: true, // Must never bypass membership checks
				IsSystemAdmin:       true, // Must never bypass membership checks
			},
		},
	}
	members := &stubWebMembers{
		members: map[string][]*types.TenantMember{
			"user-a": {
				{
					UserID: "user-a", TenantID: 1, Role: types.TenantRoleAdmin,
					Status: types.TenantMemberStatusActive,
				},
				{
					UserID: "user-a", TenantID: 2, Role: types.TenantRoleContributor,
					Status: types.TenantMemberStatusActive,
				},
				{
					UserID: "user-a", TenantID: 3, Role: types.TenantRoleViewer,
					Status: types.TenantMemberStatusActive,
				},
			},
		},
	}
	tenants := &stubWebTenants{
		tenants: map[uint64]*types.Tenant{
			1: {ID: 1, Name: "Workspace A", Status: "active"},
			2: {ID: 2, Name: "Workspace B", Status: "active"},
			3: {ID: 3, Name: "Workspace C", Status: "active"},
			4: {ID: 4, Name: "Workspace D Public", Status: "active"},
		},
	}
	return NewWebWorkspaceAccessResolver(users, members, tenants), users, members, tenants
}

func TestWebWorkspaceAccess_ModesAndUnauthorizedRejectionWithoutMetadataLeak(t *testing.T) {
	resolver, _, _, _ := newWebWorkspaceFixture()
	ctx := webUserContext("user-a", 1, types.TenantRoleAdmin)
	// SystemAdminContextKey must not grant cross-tenant bypass.
	ctx = context.WithValue(ctx, types.SystemAdminContextKey, true)

	// A/B/C accessible, D public/active without membership is NOT accessible.
	allAccess, err := resolver.Resolve(ctx, &types.KnowledgeScope{
		Mode:             types.KnowledgeScopeModeAllAccessibleWorkspaces,
		KnowledgeBaseIDs: []string{"kb-1", "kb-2"},
	})
	require.NoError(t, err)
	require.False(t, allAccess.IsLegacy())
	require.Equal(t, types.KnowledgeScopeModeAllAccessibleWorkspaces, allAccess.Mode())
	require.True(t, allAccess.ReadOnly())
	require.Equal(t, []uint64{1, 2, 3}, allAccess.TenantIDs())
	require.False(t, allAccess.AllowsTenant(4))
	require.Equal(t, []string{"kb-1", "kb-2"}, allAccess.KnowledgeBaseFilter())
	require.True(t, allAccess.AllowsKnowledgeBaseFilter("kb-1"))
	require.False(t, allAccess.AllowsKnowledgeBaseFilter("kb-999"))
	require.Equal(t, types.Caller{TenantID: 1, UserID: "user-a", Role: types.TenantRoleAdmin}, allAccess.Caller())

	// current_workspace returns only current tenant 1.
	currAccess, err := resolver.Resolve(ctx, &types.KnowledgeScope{
		Mode: types.KnowledgeScopeModeCurrentWorkspace,
	})
	require.NoError(t, err)
	require.Equal(t, []uint64{1}, currAccess.TenantIDs())
	require.False(t, currAccess.AllowsTenant(2))
	require.False(t, currAccess.HasKnowledgeBaseFilter())
	require.True(t, currAccess.AllowsKnowledgeBaseFilter("any-kb"))

	// selected [2, 3] succeeds while preserving immutable Caller in tenant 1.
	selAccess, err := resolver.Resolve(ctx, &types.KnowledgeScope{
		Mode:      types.KnowledgeScopeModeSelected,
		TenantIDs: []uint64{2, 3},
	})
	require.NoError(t, err)
	require.Equal(t, []uint64{2, 3}, selAccess.TenantIDs())
	require.False(t, selAccess.AllowsTenant(1))
	require.Equal(
		t,
		types.Caller{TenantID: 1, UserID: "user-a", Role: types.TenantRoleAdmin},
		types.CallerFromContext(ctx),
	)

	// KB filter does not mint KB or write grants.
	scopedCtx, err := allAccess.Context(ctx)
	require.NoError(t, err)
	require.Equal(
		t,
		types.Caller{TenantID: 1, UserID: "user-a", Role: types.TenantRoleAdmin},
		types.CallerFromContext(scopedCtx),
	)
	require.False(t, HasKBGrant(scopedCtx, "kb-1", 1, types.OrgRoleViewer))
	require.False(t, HasKBGrant(scopedCtx, "kb-1", 2, types.OrgRoleEditor))

	gotFromCtx, err := WebWorkspaceAccessFromContext(scopedCtx)
	require.NoError(t, err)
	require.Equal(t, []uint64{1, 2, 3}, gotFromCtx.TenantIDs())

	// Unauthorized D (active public) and nonexistent workspace 999 reject the entire
	// selection with the exact same opaque ErrForbidden without leaking metadata.
	_, errPublicD := resolver.Resolve(ctx, &types.KnowledgeScope{
		Mode:      types.KnowledgeScopeModeSelected,
		TenantIDs: []uint64{1, 4},
	})
	_, errMissing := resolver.Resolve(ctx, &types.KnowledgeScope{
		Mode:      types.KnowledgeScopeModeSelected,
		TenantIDs: []uint64{1, 999},
	})
	require.ErrorIs(t, errPublicD, ErrForbidden)
	require.ErrorIs(t, errMissing, ErrForbidden)
	require.Equal(t, errMissing.Error(), errPublicD.Error())
	require.NotContains(t, errPublicD.Error(), "Workspace D")
	require.NotContains(t, errPublicD.Error(), "4")
}

func TestWebWorkspaceAccess_NilLegacyCompatibilityAndSelectedEmpty(t *testing.T) {
	resolver, _, _, _ := newWebWorkspaceFixture()
	ctx := webUserContext("user-a", 1, types.TenantRoleAdmin)

	legacyAccess, err := resolver.Resolve(ctx, nil)
	require.NoError(t, err)
	require.True(t, legacyAccess.IsLegacy())
	require.Equal(t, types.KnowledgeScopeMode(""), legacyAccess.Mode())
	require.Equal(t, []uint64{1}, legacyAccess.TenantIDs())
	require.False(t, legacyAccess.AllowsTenant(2))
	require.False(t, legacyAccess.AllowsTenant(3))
	require.NoError(t, legacyAccess.Revalidate(ctx))

	// Non-nil empty mode must fail closed, never act as legacy or all.
	_, err = resolver.Resolve(ctx, &types.KnowledgeScope{})
	require.ErrorIs(t, err, ErrForbidden)
	require.ErrorIs(t, err, types.ErrInvalidKnowledgeScope)

	// selected with empty tenant_ids fails closed.
	for _, ids := range [][]uint64{nil, {}} {
		_, err = resolver.Resolve(ctx, &types.KnowledgeScope{
			Mode:      types.KnowledgeScopeModeSelected,
			TenantIDs: ids,
		})
		require.ErrorIs(t, err, ErrForbidden)
		require.ErrorIs(t, err, types.ErrInvalidKnowledgeScope)
	}
}

func TestWebWorkspaceAccess_GrantsAddedAndRevoked(t *testing.T) {
	resolver, _, members, tenants := newWebWorkspaceFixture()
	ctx := webUserContext("user-a", 1, types.TenantRoleAdmin)

	accessBefore, err := resolver.Resolve(ctx, &types.KnowledgeScope{
		Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces,
	})
	require.NoError(t, err)
	require.Equal(t, []uint64{1, 2, 3}, accessBefore.TenantIDs())
	require.NoError(t, accessBefore.Revalidate(ctx))

	// Grant added for workspace 4 -> new Resolve includes 4; stale grant must not silently widen.
	members.members["user-a"] = append(members.members["user-a"], &types.TenantMember{
		UserID: "user-a", TenantID: 4, Role: types.TenantRoleViewer, Status: types.TenantMemberStatusActive,
	})
	accessWith4, err := resolver.Resolve(ctx, &types.KnowledgeScope{
		Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces,
	})
	require.NoError(t, err)
	require.Equal(t, []uint64{1, 2, 3, 4}, accessWith4.TenantIDs())
	require.NoError(t, accessBefore.Revalidate(ctx))
	require.Equal(t, []uint64{1, 2, 3}, accessBefore.TenantIDs())
	require.False(t, accessBefore.AllowsTenant(4))
	// Query order changes do not change resource authorization.
	memberRows := members.members["user-a"]
	memberRows[0], memberRows[1] = memberRows[1], memberRows[0]
	require.NoError(t, accessBefore.Revalidate(ctx))
	memberRows[0], memberRows[1] = memberRows[1], memberRows[0]

	sel4, err := resolver.Resolve(ctx, &types.KnowledgeScope{
		Mode:      types.KnowledgeScopeModeSelected,
		TenantIDs: []uint64{4},
	})
	require.NoError(t, err)
	require.NoError(t, sel4.Revalidate(ctx))

	// Grant revoked for workspace 4 -> Resolve and Revalidate fail closed.
	members.members["user-a"] = members.members["user-a"][:3]
	_, err = resolver.Resolve(ctx, &types.KnowledgeScope{
		Mode:      types.KnowledgeScopeModeSelected,
		TenantIDs: []uint64{4},
	})
	require.ErrorIs(t, err, ErrForbidden)
	require.ErrorIs(t, sel4.Revalidate(ctx), ErrForbidden)

	// Revoke workspace 2 while workspace 2 was in selected [1, 2].
	sel12, err := resolver.Resolve(ctx, &types.KnowledgeScope{
		Mode:      types.KnowledgeScopeModeSelected,
		TenantIDs: []uint64{1, 2},
	})
	require.NoError(t, err)
	tenants.tenants[2].Status = "disabled"
	require.ErrorIs(t, sel12.Revalidate(ctx), ErrForbidden)
}

func TestWebWorkspaceAccess_DisabledUserTenantAndSuspendedDeletedMemberships(t *testing.T) {
	t.Run("disabled or deleted user", func(t *testing.T) {
		resolver, users, _, _ := newWebWorkspaceFixture()
		ctx := webUserContext("user-a", 1, types.TenantRoleAdmin)

		users.users["user-a"].IsActive = false
		for _, sc := range []*types.KnowledgeScope{
			nil,
			{Mode: types.KnowledgeScopeModeCurrentWorkspace},
			{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces},
			{Mode: types.KnowledgeScopeModeSelected, TenantIDs: []uint64{1}},
		} {
			_, err := resolver.Resolve(ctx, sc)
			require.ErrorIs(t, err, ErrForbidden)
		}

		users.users["user-a"].IsActive = true
		users.users["user-a"].DeletedAt = gorm.DeletedAt{Valid: true}
		_, err := resolver.Resolve(ctx, &types.KnowledgeScope{Mode: types.KnowledgeScopeModeCurrentWorkspace})
		require.ErrorIs(t, err, ErrForbidden)
	})

	t.Run("disabled or deleted current workspace blocks all modes", func(t *testing.T) {
		resolver, _, _, tenants := newWebWorkspaceFixture()
		ctx := webUserContext("user-a", 1, types.TenantRoleAdmin)

		tenants.tenants[1].Status = "disabled"
		for _, sc := range []*types.KnowledgeScope{
			nil,
			{Mode: types.KnowledgeScopeModeCurrentWorkspace},
			{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces},
			{Mode: types.KnowledgeScopeModeSelected, TenantIDs: []uint64{2}},
		} {
			_, err := resolver.Resolve(ctx, sc)
			require.ErrorIs(t, err, ErrForbidden)
		}

		tenants.tenants[1].Status = "active"
		tenants.tenants[1].DeletedAt = gorm.DeletedAt{Valid: true}
		_, err := resolver.Resolve(ctx, &types.KnowledgeScope{
			Mode:      types.KnowledgeScopeModeSelected,
			TenantIDs: []uint64{2},
		})
		require.ErrorIs(t, err, ErrForbidden)
	})

	t.Run("disabled or deleted secondary workspace", func(t *testing.T) {
		resolver, _, _, tenants := newWebWorkspaceFixture()
		ctx := webUserContext("user-a", 1, types.TenantRoleAdmin)

		tenants.tenants[2].Status = "inactive"
		tenants.tenants[3].DeletedAt = gorm.DeletedAt{Valid: true}

		_, err := resolver.Resolve(ctx, &types.KnowledgeScope{
			Mode:      types.KnowledgeScopeModeSelected,
			TenantIDs: []uint64{1, 2},
		})
		require.ErrorIs(t, err, ErrForbidden)

		allAccess, err := resolver.Resolve(ctx, &types.KnowledgeScope{
			Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces,
		})
		require.NoError(t, err)
		require.Equal(t, []uint64{1}, allAccess.TenantIDs())
	})

	t.Run("suspended invited or deleted memberships", func(t *testing.T) {
		resolver, _, members, _ := newWebWorkspaceFixture()
		ctx := webUserContext("user-a", 1, types.TenantRoleAdmin)

		// Secondary workspace suspended/invited/deleted rejects selected, excludes from all.
		members.members["user-a"][1].Status = types.TenantMemberStatusSuspended
		members.members["user-a"][2].DeletedAt = gorm.DeletedAt{Valid: true}
		_, err := resolver.Resolve(ctx, &types.KnowledgeScope{
			Mode:      types.KnowledgeScopeModeSelected,
			TenantIDs: []uint64{2},
		})
		require.ErrorIs(t, err, ErrForbidden)
		_, err = resolver.Resolve(ctx, &types.KnowledgeScope{
			Mode:      types.KnowledgeScopeModeSelected,
			TenantIDs: []uint64{3},
		})
		require.ErrorIs(t, err, ErrForbidden)

		allAccess, err := resolver.Resolve(ctx, &types.KnowledgeScope{
			Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces,
		})
		require.NoError(t, err)
		require.Equal(t, []uint64{1}, allAccess.TenantIDs())

		// Current workspace membership suspended/invited/deleted blocks every mode.
		for _, status := range []types.TenantMemberStatus{
			types.TenantMemberStatusSuspended,
			types.TenantMemberStatusInvited,
		} {
			members.members["user-a"][0].Status = status
			for _, sc := range []*types.KnowledgeScope{
				nil,
				{Mode: types.KnowledgeScopeModeCurrentWorkspace},
				{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces},
				{Mode: types.KnowledgeScopeModeSelected, TenantIDs: []uint64{2}},
			} {
				_, err := resolver.Resolve(ctx, sc)
				require.ErrorIs(t, err, ErrForbidden)
			}
		}

		members.members["user-a"][0].Status = types.TenantMemberStatusActive
		members.members["user-a"][0].DeletedAt = gorm.DeletedAt{Valid: true}
		_, err = resolver.Resolve(ctx, nil)
		require.ErrorIs(t, err, ErrForbidden)
	})
}

func TestWebWorkspaceAccess_IdentityMismatchAPIKeyRejectionAndForgedIDs(t *testing.T) {
	resolver, users, members, tenants := newWebWorkspaceFixture()
	base := webUserContext("user-a", 1, types.TenantRoleAdmin)

	t.Run("identity mismatches", func(t *testing.T) {
		missingCaller := types.WithPrincipal(
			context.Background(),
			types.Principal{Type: types.PrincipalWebUser, ID: "user-a"},
		)
		missingCaller = context.WithValue(missingCaller, types.UserIDContextKey, "user-a")
		missingCaller = context.WithValue(missingCaller, types.TenantIDContextKey, uint64(1))
		_, err := resolver.Resolve(missingCaller, &types.KnowledgeScope{
			Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces,
		})
		require.ErrorIs(t, err, ErrUnauthorized)
		_, err = WebWorkspaceAccessFromContext(base)
		require.ErrorIs(t, err, ErrForbidden)

		noPrincipal := context.WithValue(context.Background(), types.UserIDContextKey, "user-a")
		noPrincipal = types.WithCaller(
			noPrincipal,
			types.Caller{TenantID: 1, UserID: "user-a", Role: types.TenantRoleAdmin},
		)
		_, err = resolver.Resolve(noPrincipal, nil)
		require.ErrorIs(t, err, ErrUnauthorized)

		for _, pType := range []string{
			types.PrincipalAPITenant,
			types.PrincipalAPIPlatform,
			types.PrincipalAPIExternalUser,
			types.PrincipalIMUser,
			types.PrincipalEmbedSession,
			types.PrincipalMCPEndpoint,
		} {
			ctx := types.WithPrincipal(base, types.Principal{Type: pType, ID: "user-a"})
			_, err := resolver.Resolve(ctx, nil)
			require.ErrorIs(t, err, ErrUnauthorized)
		}

		swappedCaller := types.WithCaller(
			base,
			types.Caller{TenantID: 1, UserID: "user-b", Role: types.TenantRoleAdmin},
		)
		_, err = resolver.Resolve(swappedCaller, nil)
		require.ErrorIs(t, err, ErrUnauthorized)

		swappedUID := context.WithValue(base, types.UserIDContextKey, "user-b")
		_, err = resolver.Resolve(swappedUID, nil)
		require.ErrorIs(t, err, ErrUnauthorized)

		swappedUserObj := context.WithValue(base, types.UserContextKey, &types.User{ID: "user-b"})
		_, err = resolver.Resolve(swappedUserObj, nil)
		require.ErrorIs(t, err, ErrUnauthorized)

		zeroCallerTenant := types.WithCaller(
			base,
			types.Caller{TenantID: 0, UserID: "user-a", Role: types.TenantRoleAdmin},
		)
		_, err = resolver.Resolve(zeroCallerTenant, nil)
		require.ErrorIs(t, err, ErrUnauthorized)

		// Context / Revalidate fail if Caller or Principal changes later.
		validAccess, err := resolver.Resolve(base, &types.KnowledgeScope{
			Mode:      types.KnowledgeScopeModeSelected,
			TenantIDs: []uint64{2},
		})
		require.NoError(t, err)
		scopedCtx, err := validAccess.Context(base)
		require.NoError(t, err)
		hijacked := types.WithCaller(
			scopedCtx,
			types.Caller{TenantID: 2, UserID: "user-a", Role: types.TenantRoleAdmin},
		)
		_, err = WebWorkspaceAccessFromContext(hijacked)
		require.ErrorIs(t, err, ErrUnauthorized)
		require.ErrorIs(t, validAccess.Revalidate(hijacked), ErrUnauthorized)
	})

	t.Run("API key credentials rejected including user_mcp", func(t *testing.T) {
		for _, scopeType := range []types.APIKeyScopeType{
			types.APIKeyScopeUserMCP,
			types.APIKeyScopeTenant,
			types.APIKeyScopePlatform,
		} {
			ctx := types.WithTenantAPIKeyScope(base, types.TenantAPIKeyScope{
				KeyID:        7,
				ScopeType:    scopeType,
				Capabilities: types.StringArray{string(types.APIKeyCapabilityRetrieve)},
			})
			_, err := resolver.Resolve(ctx, nil)
			require.ErrorIs(t, err, ErrForbidden, "scopeType=%s", scopeType)
		}

		zeroKeyCtx := context.WithValue(base, types.TenantAPIKeyScopeContextKey, &types.TenantAPIKeyScope{})
		_, err := resolver.Resolve(zeroKeyCtx, nil)
		require.ErrorIs(t, err, ErrForbidden)

		auditKeyCtx := types.WithAuditAPIKey(base, types.AuditAPIKey{ID: 9, Name: "mcp"})
		_, err = resolver.Resolve(auditKeyCtx, nil)
		require.ErrorIs(t, err, ErrForbidden)
	})

	t.Run("forged identifiers", func(t *testing.T) {
		paddedPrincipal := context.WithValue(
			base,
			types.PrincipalContextKey,
			types.Principal{Type: types.PrincipalWebUser, ID: " user-a "},
		)
		_, err := resolver.Resolve(paddedPrincipal, nil)
		require.ErrorIs(t, err, ErrUnauthorized)

		forgedRoleCaller := context.WithValue(
			base,
			types.CallerContextKey,
			types.Caller{TenantID: 1, UserID: "user-a", Role: types.TenantRole("superuser")},
		)
		_, err = resolver.Resolve(forgedRoleCaller, nil)
		require.ErrorIs(t, err, ErrUnauthorized)

		synthetic := webUserContext("system-1", 1, types.TenantRoleAdmin)
		_, err = resolver.Resolve(synthetic, nil)
		require.ErrorIs(t, err, ErrUnauthorized)

		_, err = resolver.Resolve(base, &types.KnowledgeScope{
			Mode:      types.KnowledgeScopeModeSelected,
			TenantIDs: []uint64{1, 0},
		})
		require.ErrorIs(t, err, ErrForbidden)
		require.ErrorIs(t, err, types.ErrInvalidKnowledgeScope)

		_, err = resolver.Resolve(base, &types.KnowledgeScope{
			Mode:             types.KnowledgeScopeModeCurrentWorkspace,
			KnowledgeBaseIDs: []string{""},
		})
		require.ErrorIs(t, err, ErrForbidden)
		require.ErrorIs(t, err, types.ErrInvalidKnowledgeScope)

		// Tampered store records must fail closed.
		users.users["user-a"].ID = "user-other"
		_, err = resolver.Resolve(base, nil)
		require.ErrorIs(t, err, ErrForbidden)
		users.users["user-a"].ID = "user-a"

		members.members["user-a"][0].UserID = "user-other"
		_, err = resolver.Resolve(base, &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces})
		require.ErrorIs(t, err, ErrForbidden)
		members.members["user-a"][0].UserID = "user-a"

		tenants.tenants[1].ID = 999
		_, err = resolver.Resolve(base, nil)
		require.ErrorIs(t, err, ErrForbidden)
	})
}

func TestWebWorkspaceAccess_ServiceErrorsAndImmutability(t *testing.T) {
	t.Run("service errors fail closed and propagate", func(t *testing.T) {
		ctx := webUserContext("user-a", 1, types.TenantRoleAdmin)
		dbErr := errors.New("database unavailable")

		var nilResolver *WebWorkspaceAccessResolver
		_, err := nilResolver.Resolve(ctx, nil)
		require.ErrorIs(t, err, ErrForbidden)

		resolver, users, members, tenants := newWebWorkspaceFixture()
		users.err = dbErr
		_, err = resolver.Resolve(ctx, nil)
		require.ErrorIs(t, err, dbErr)
		users.err = nil

		members.getErr = dbErr
		_, err = resolver.Resolve(ctx, nil)
		require.ErrorIs(t, err, dbErr)
		members.getErr = nil

		members.listErr = dbErr
		_, err = resolver.Resolve(ctx, &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces})
		require.ErrorIs(t, err, dbErr)
		members.listErr = nil

		tenants.err = dbErr
		_, err = resolver.Resolve(ctx, &types.KnowledgeScope{
			Mode:      types.KnowledgeScopeModeSelected,
			TenantIDs: []uint64{1, 2},
		})
		require.ErrorIs(t, err, dbErr)
	})

	t.Run("scope mutation and aliasing cannot alter authorization", func(t *testing.T) {
		resolver, _, _, _ := newWebWorkspaceFixture()
		ctx := webUserContext("user-a", 1, types.TenantRoleAdmin)

		reqTenants := []uint64{1, 2}
		reqKBs := []string{"kb-1", "kb-2"}
		reqScope := &types.KnowledgeScope{
			Mode:             types.KnowledgeScopeModeSelected,
			TenantIDs:        reqTenants,
			KnowledgeBaseIDs: reqKBs,
		}

		access, err := resolver.Resolve(ctx, reqScope)
		require.NoError(t, err)

		// Mutate caller-owned request slices after Resolve.
		reqTenants[0] = 4
		reqTenants[1] = 4
		reqKBs[0] = "kb-evil"
		reqScope.Mode = types.KnowledgeScopeModeAllAccessibleWorkspaces

		require.Equal(t, types.KnowledgeScopeModeSelected, access.Mode())
		require.Equal(t, []uint64{1, 2}, access.TenantIDs())
		require.False(t, access.AllowsTenant(4))
		require.Equal(t, []string{"kb-1", "kb-2"}, access.KnowledgeBaseFilter())
		require.NoError(t, access.Revalidate(ctx))

		// Mutate slices returned by WebWorkspaceAccess getters.
		gotTenants := access.TenantIDs()
		gotTenants[0] = 4
		gotKBs := access.KnowledgeBaseFilter()
		gotKBs[0] = "kb-tamper"
		gotGrants := access.Workspaces()
		gotGrants[0].tenantID = 4
		gotGrants[0].role = types.TenantRoleOwner

		require.Equal(t, []uint64{1, 2}, access.TenantIDs())
		require.Equal(t, []string{"kb-1", "kb-2"}, access.KnowledgeBaseFilter())
		require.Equal(t, uint64(1), access.Workspaces()[0].TenantID())
		require.True(t, access.Workspaces()[0].ReadOnly())
	})
}
