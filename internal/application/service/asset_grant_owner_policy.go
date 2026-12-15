package service

import (
	"context"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
)

// strippedRequestContext keeps the incoming request's cancellation and
// deadline while discarding every request-carried value. Redemption is
// unauthenticated transport: the persisted grant row and live stores are the
// only authority, so requester-supplied identity, credential scope, legacy
// read markers or portal cache entries must neither help nor block a decision.
type strippedRequestContext struct {
	parent context.Context
}

func (s strippedRequestContext) Deadline() (time.Time, bool) { return s.parent.Deadline() }
func (s strippedRequestContext) Done() <-chan struct{}       { return s.parent.Done() }
func (s strippedRequestContext) Err() error                  { return s.parent.Err() }
func (s strippedRequestContext) Value(any) any               { return nil }

func withoutRequestValues(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return strippedRequestContext{parent: ctx}
}

// freshGrantPolicyContext starts a policy phase with no inherited request
// values, no cached portal snapshot and no legacy read scope.
func freshGrantPolicyContext(ctx context.Context) context.Context {
	fresh := types.WithPrivateKBOwnerReadFactLoader(types.WithLegacyReadScope(withoutRequestValues(ctx)), nil)
	return access.WithoutPortalReadFactReuse(access.WithoutPortalSnapshotReads(fresh))
}

// withWebGrantIdentity installs a complete server-side web identity built from
// persisted evidence: caller, explicit principal, legacy user id, tenant role
// and execution tenant all agree, so PrivateKBReadUser and DocumentReader see
// the same subject.
func withWebGrantIdentity(ctx context.Context, userID string, tenantID uint64, role types.TenantRole) context.Context {
	caller := types.Caller{TenantID: tenantID, UserID: userID, Role: role}.Normalize()
	ctx = types.WithCaller(ctx, caller)
	ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: userID})
	ctx = context.WithValue(ctx, types.UserIDContextKey, userID)
	ctx = context.WithValue(ctx, types.TenantRoleContextKey, caller.Role)
	return types.WithExecutionTenant(ctx, tenantID)
}
