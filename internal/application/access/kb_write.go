package access

import (
	"context"

	"github.com/Tencent/WeKnora/internal/types"
)

// RequireKBWrite consumes an explicit operation grant. Tenant ownership and
// role checks belong to the entry point that resolved the grant; an execution
// tenant alone, or a shared-agent/read grant, never authorizes a mutation.
func RequireKBWrite(ctx context.Context, kb *types.KnowledgeBase) error {
	if kb == nil || kb.ID == "" || kb.TenantID == 0 {
		return ErrNotFound
	}
	if kb.PrivateOwnerID != "" && kb.PrivateOwnerID != types.CallerFromContext(ctx).UserID {
		return ErrForbidden
	}
	if scope, ok := types.TenantAPIKeyScopeFromContext(ctx); ok && !scope.FullAccess &&
		!scope.HasCapability(types.APIKeyCapabilityIngest) {
		return ErrForbidden
	}
	if !HasKBGrant(ctx, kb.ID, kb.TenantID, types.OrgRoleEditor) {
		return ErrForbidden
	}
	return nil
}

// RequireKBDeleteContentWrite consumes the explicit personal delete grant.
// It never derives deletion from full-access, ingest, add_content or a legacy
// credential; tenant/platform keys are rejected.
func RequireKBDeleteContentWrite(ctx context.Context, kb *types.KnowledgeBase) error {
	if kb == nil || kb.ID == "" || kb.TenantID == 0 {
		return ErrNotFound
	}
	if kb.PrivateOwnerID != "" && kb.PrivateOwnerID != types.CallerFromContext(ctx).UserID {
		return ErrForbidden
	}
	scope, ok := types.TenantAPIKeyScopeFromContext(ctx)
	if !ok || scope.FullAccess || scope.ScopeType != types.APIKeyScopeUserMCP || scope.KeyID == 0 ||
		!scope.HasCapability(types.APIKeyCapabilityDeleteContent) {
		return ErrForbidden
	}
	if !HasKBGrant(ctx, kb.ID, kb.TenantID, types.OrgRoleEditor) {
		return ErrForbidden
	}
	return nil
}

// WithKBTaskWrite is for trusted workers continuing an admitted operation.
// The worker supplies a server-loaded KB and verifies its child-resource
// bindings before any side effects. It grants only this KB, preserves the
// original caller (including an absent caller), and never creates an Admin.
// This is a task execution grant, not a way to authorize an incoming request.
func WithKBTaskWrite(ctx context.Context, kb *types.KnowledgeBase, expectedTenant uint64) (context.Context, error) {
	if kb == nil || kb.ID == "" || expectedTenant == 0 || kb.TenantID != expectedTenant {
		return ctx, ErrForbidden
	}
	ctx = types.WithExecutionTenant(ctx, expectedTenant)
	grant := kbGrant{
		caller:     types.CallerFromContext(ctx),
		kbID:       kb.ID,
		tenantID:   expectedTenant,
		permission: types.OrgRoleEditor,
		task:       true,
	}
	// A worker gets exactly one scope, without inheriting another task's KBs.
	return context.WithValue(ctx, types.KBGrantsContextKey, []kbGrant{grant}), nil
}
