package repository

import (
	"context"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// KnowHubWebUserEmployeeVerifier verifies live active account eligibility for
// keyless first-party Web principals. Unlike KnowHubPersonalUserVerifier, it
// explicitly rejects API keys (including UserMCP keys) so keyless Web Portal
// reads never fabricate or reuse MCP credentials.
type KnowHubWebUserEmployeeVerifier struct {
	DB *gorm.DB
}

// IsEnterpriseEmployee checks the current active account and employee membership.
func (v *KnowHubWebUserEmployeeVerifier) IsEnterpriseEmployee(ctx context.Context, user string) (bool, error) {
	if v == nil || v.DB == nil || user == "" {
		return false, access.ErrForbidden
	}
	p, ok := ctx.Value(types.PrincipalContextKey).(types.Principal)
	if !ok || p.Type != types.PrincipalWebUser || p.ID == "" || p.ID != user ||
		types.IsSyntheticUserID(p.ID) || types.CallerFromContext(ctx).UserID != user {
		return false, access.ErrForbidden
	}
	if _, keyed := types.TenantAPIKeyScopeFromContext(ctx); keyed ||
		ctx.Value(types.TenantAPIKeyScopeContextKey) != nil {
		return false, access.ErrForbidden
	}
	if _, audited := types.AuditAPIKeyFromContext(ctx); audited {
		return false, access.ErrForbidden
	}
	active, err := access.ReadPortalAccountActive(ctx, v.DB.ConnPool, user, func() (bool, error) {
		var count int64
		err := v.DB.WithContext(ctx).Table("users").
			Where("id = ? AND is_active = true AND deleted_at IS NULL", user).
			Count(&count).Error
		return count == 1, err
	})
	if err != nil {
		return false, err
	}
	return active, nil
}
