package repository

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Adapt the persisted membership API without fabricating a caller or role.
type webWorkspaceMemberRepository struct {
	interfaces.TenantMemberRepository
}

func (r webWorkspaceMemberRepository) GetMembership(
	ctx context.Context,
	user string,
	tenant uint64,
) (*types.TenantMember, error) {
	return r.Get(ctx, user, tenant)
}

// PostgreSQL uses userStatusBackends' unique schema and an explicit test DSN.
// No existing application tables or production data are modified.
func TestWebWorkspaceAccessPersistedMemberships(t *testing.T) {
	userStatusBackends(t, func(t *testing.T, db *gorm.DB) {
		require.NoError(t, db.AutoMigrate(&types.Tenant{}, &types.TenantMember{}))
		ctx := context.Background()
		users := NewUserRepository(db)
		members := NewTenantMemberRepository(db)
		tenants := NewTenantRepository(db)
		user := &types.User{
			ID:           "scope-user",
			Username:     "scope-user",
			Email:        "scope@example.invalid",
			PasswordHash: "not-a-login",
			IsActive:     true,
		}
		require.NoError(t, users.CreateUser(ctx, user))
		for _, id := range []uint64{1, 2, 3, 4} {
			require.NoError(t, tenants.CreateTenant(ctx, &types.Tenant{
				ID: id, Name: "controlled-space", Status: "active",
			}))
			if id < 4 {
				require.NoError(t, members.Create(ctx, &types.TenantMember{
					UserID: user.ID, TenantID: id, Role: types.TenantRoleViewer,
				}))
			}
		}
		ctx = types.WithCaller(ctx, types.Caller{UserID: user.ID, TenantID: 1, Role: types.TenantRoleViewer})
		ctx = context.WithValue(
			ctx, types.PrincipalContextKey, types.Principal{Type: types.PrincipalWebUser, ID: user.ID},
		)
		resolver := access.NewWebWorkspaceAccessResolver(users, webWorkspaceMemberRepository{members}, tenants)
		all := &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces}
		grant, err := resolver.Resolve(ctx, all)
		require.NoError(t, err)
		require.ElementsMatch(t, []uint64{1, 2, 3}, grant.TenantIDs())
		require.False(t, grant.AllowsTenant(4), "a non-member space must never be included by public/share policy")
		_, err = resolver.Resolve(ctx, &types.KnowledgeScope{
			Mode:      types.KnowledgeScopeModeSelected,
			TenantIDs: []uint64{1, 4},
		})
		require.ErrorIs(t, err, access.ErrForbidden)

		// A real membership insert, rather than a client selector, adds D.
		require.NoError(t, members.Create(ctx, &types.TenantMember{
			UserID: user.ID, TenantID: 4, Role: types.TenantRoleViewer,
		}))
		grant, err = resolver.Resolve(ctx, all)
		require.NoError(t, err)
		require.ElementsMatch(t, []uint64{1, 2, 3, 4}, grant.TenantIDs())

		// Revocation invalidates a previously issued selection and the next round.
		require.NoError(t, members.SoftDelete(ctx, user.ID, 2))
		require.ErrorIs(t, grant.Revalidate(ctx), access.ErrForbidden)
		fresh, err := resolver.Resolve(ctx, all)
		require.NoError(t, err)
		require.ElementsMatch(t, []uint64{1, 3, 4}, fresh.TenantIDs())
		_, err = resolver.Resolve(ctx, &types.KnowledgeScope{
			Mode:      types.KnowledgeScopeModeSelected,
			TenantIDs: []uint64{2},
		})
		require.ErrorIs(t, err, access.ErrForbidden)

		require.NoError(t, db.Model(&types.TenantMember{}).
			Where("user_id = ? AND tenant_id = ?", user.ID, 3).
			Update("status", types.TenantMemberStatusSuspended).Error)
		fresh, err = resolver.Resolve(ctx, all)
		require.NoError(t, err)
		require.ElementsMatch(t, []uint64{1, 4}, fresh.TenantIDs())
		require.NoError(t, db.Model(&types.Tenant{}).Where("id = ?", 4).Update("status", "suspended").Error)
		require.ErrorIs(t, fresh.Revalidate(ctx), access.ErrForbidden)
		fresh, err = resolver.Resolve(ctx, all)
		require.NoError(t, err)
		require.Equal(t, []uint64{1}, fresh.TenantIDs())

		require.NoError(t, db.Model(&types.User{}).Where("id = ?", user.ID).Update("is_active", false).Error)
		require.ErrorIs(t, fresh.Revalidate(ctx), access.ErrForbidden)
		_, err = resolver.Resolve(ctx, all)
		require.ErrorIs(t, err, access.ErrForbidden)
		require.Equal(t, uint64(1), types.CallerFromContext(ctx).TenantID)
	})
}
