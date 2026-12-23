package service

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	apperrors "github.com/Tencent/WeKnora/internal/errors"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestPersonalKBRecoveryForbiddenKeepsContractAndAddsReason(t *testing.T) {
	for _, reason := range []assetlifecycle.PersonalKBReason{
		assetlifecycle.KBReasonNotPersonalHome,
		assetlifecycle.KBReasonNotSolePersonalOwner,
	} {
		err := personalKBRecycleForbidden(reason)
		require.ErrorIs(t, err, access.ErrForbidden)
		mapped := PersonalKBRecoveryHTTPError(err)
		var appErr *apperrors.AppError
		require.True(t, errors.As(mapped, &appErr))
		require.Equal(t, apperrors.ErrForbidden, appErr.Code)
		require.Equal(t, http.StatusForbidden, appErr.HTTPCode)
		require.Equal(t, "当前无权操作此个人知识库", appErr.Message)
		require.Equal(t, map[string]any{"reason": string(reason)}, appErr.Details)
	}
	// Generic forbidden errors (for example API key principals) keep the bare
	// 403 contract without an applicability reason.
	mapped := PersonalKBRecoveryHTTPError(access.ErrForbidden)
	var appErr *apperrors.AppError
	require.True(t, errors.As(mapped, &appErr))
	require.Equal(t, apperrors.ErrForbidden, appErr.Code)
	require.Equal(t, http.StatusForbidden, appErr.HTTPCode)
	require.Equal(t, "当前无权操作此个人知识库", appErr.Message)
	require.Nil(t, appErr.Details)
}

func TestPersonalKBRecycleListForbiddenBranchesSQLite(t *testing.T) {
	for _, tc := range []struct {
		name       string
		userTenant uint64
		caller     uint64
		members    []string
		reason     string
	}{
		{
			name: "home workspace mismatch", userTenant: 2, caller: 1,
			members: []string{
				"INSERT INTO tenant_members(user_id,tenant_id,role,status) VALUES('owner-u',1,'owner','active')",
			},
			reason: string(assetlifecycle.KBReasonNotPersonalHome),
		},
		{
			name: "second membership row", userTenant: 1, caller: 1,
			members: []string{
				"INSERT INTO tenant_members(user_id,tenant_id,role,status) VALUES('owner-u',1,'owner','active')",
				"INSERT INTO tenant_members(user_id,tenant_id,role,status) VALUES('other-u',1,'contributor','active')",
			},
			reason: string(assetlifecycle.KBReasonNotSolePersonalOwner),
		},
		{
			name: "owner role revoked", userTenant: 1, caller: 1,
			members: []string{
				"INSERT INTO tenant_members(user_id,tenant_id,role,status) VALUES('owner-u',1,'viewer','active')",
			},
			reason: string(assetlifecycle.KBReasonNotSolePersonalOwner),
		},
		{
			name: "owner status inactive", userTenant: 1, caller: 1,
			members: []string{
				"INSERT INTO tenant_members(user_id,tenant_id,role,status) VALUES('owner-u',1,'owner','inactive')",
			},
			reason: string(assetlifecycle.KBReasonNotSolePersonalOwner),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{
				Logger: logger.Default.LogMode(logger.Silent),
			})
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			t.Cleanup(func() { _ = sqlDB.Close() })
			require.NoError(t, db.Exec(
				`CREATE TABLE users(id TEXT, tenant_id INTEGER, is_active BOOLEAN, deleted_at DATETIME)`,
			).Error)
			require.NoError(t, db.Exec(
				`CREATE TABLE tenant_members(id INTEGER PRIMARY KEY AUTOINCREMENT, user_id TEXT, `+
					`tenant_id INTEGER, role TEXT, status TEXT, deleted_at DATETIME)`,
			).Error)
			require.NoError(t, db.Exec(
				`INSERT INTO users(id,tenant_id,is_active) VALUES('owner-u',?,TRUE)`,
				tc.userTenant,
			).Error)
			for _, member := range tc.members {
				require.NoError(t, db.Exec(member).Error)
			}
			svc := &AssetLifecycleService{db: db}
			ctx := types.WithPrincipal(
				types.WithCaller(
					context.Background(),
					types.Caller{UserID: "owner-u", TenantID: tc.caller, Role: types.TenantRoleOwner},
				),
				types.Principal{Type: types.PrincipalWebUser, ID: "owner-u"},
			)
			_, err = svc.PersonalKBRecycleList(ctx, 1, 20)
			require.ErrorIs(t, err, access.ErrForbidden)
			mapped := PersonalKBRecoveryHTTPError(err)
			var appErr *apperrors.AppError
			require.True(t, errors.As(mapped, &appErr))
			require.Equal(t, apperrors.ErrForbidden, appErr.Code)
			require.Equal(t, http.StatusForbidden, appErr.HTTPCode)
			require.Equal(t, "当前无权操作此个人知识库", appErr.Message)
			require.Equal(t, map[string]any{"reason": tc.reason}, appErr.Details)
		})
	}
}
