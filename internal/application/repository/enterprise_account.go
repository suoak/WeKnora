package repository

import (
	"context"
	"errors"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// KnowHubPersonalUserVerifier checks existing account eligibility, not current
// employment. SID/JIT and account lifecycle remain owned by the existing login
// system. Key owner, capabilities, revocation and scopes are rechecked by the
// existing live credential and Grant components on every request.
type KnowHubPersonalUserVerifier struct{ DB *gorm.DB }

func (v *KnowHubPersonalUserVerifier) IsEnterpriseEmployee(ctx context.Context, user string) (bool, error) {
	return v.isEnterpriseEmployee(ctx, nil, user)
}

// isEnterpriseEmployee preserves the original verification body and error
// mapping. Ordinary callers pass nil and retain v.DB.WithContext(ctx); only
// the private native account facade supplies its one issued view.
func (v *KnowHubPersonalUserVerifier) isEnterpriseEmployee(ctx context.Context, issued *gorm.DB, user string) (bool, error) {
	p, ok := ctx.Value(types.PrincipalContextKey).(types.Principal)
	scope, keyed := types.TenantAPIKeyScopeFromContext(ctx)
	if v == nil || v.DB == nil || !ok || p.Type != types.PrincipalWebUser || p.ID == "" || p.ID != user ||
		types.CallerFromContext(ctx).UserID != user || !keyed || scope.KeyID == 0 ||
		scope.ScopeType != types.APIKeyScopeUserMCP || scope.FullAccess {
		return false, access.ErrForbidden
	}
	work := v.DB.WithContext(ctx)
	if issued != nil {
		work = issued
	}
	selected, selectionErr := types.BeginNativeEnabledStep(work, types.NativeEnabledAccount)
	if selectionErr != nil {
		return false, selectionErr
	}
	if selected {
		rows, cause := work.Raw("SELECT count(*) FROM users WHERE id=? AND is_active=true AND deleted_at IS NULL", user).Rows()
		var count, consumed int64
		if cause == nil {
			if rows.Next() {
				consumed = 1
				cause = rows.Scan(&count)
			} else {
				cause = errors.Join(rows.Err(), types.ErrNativeWikiNamespaceN)
			}
			if cause == nil && rows.Next() {
				cause = types.ErrNativeWikiNamespaceN
			}
			cause = errors.Join(cause, rows.Close(), rows.Err())
		}
		cause = errors.Join(cause, types.CompleteNativeEnabledStepMaterial(work, types.NativeEnabledAccount, consumed, cause))
		return count == 1 && cause == nil, cause
	}
	active, err := access.ReadPortalAccountActive(ctx, v.DB.ConnPool, user, func() (bool, error) {
		var count int64
		err := v.DB.WithContext(ctx).Table("users").
			Where("id=? AND is_active=true AND deleted_at IS NULL", user).Count(&count).Error
		return count == 1, err
	})
	if err != nil {
		return false, err
	}
	return active, nil
}
