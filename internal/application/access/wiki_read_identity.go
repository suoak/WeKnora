package access

import (
	"context"

	"github.com/Tencent/WeKnora/internal/types"
)

// WikiReadIdentity reads actual private grant values. It creates no grant,
// performs no access fallback, and never derives owner tenant from execution.
func WikiReadIdentity(ctx context.Context) (types.WikiReadGrantIdentity, error) {
	if ctx == nil {
		return types.WikiReadGrantIdentity{}, ErrForbidden
	}
	if err := ctx.Err(); err != nil {
		return types.WikiReadGrantIdentity{}, err
	}
	var identity types.WikiReadGrantIdentity
	if raw := ctx.Value(types.KBGrantsContextKey); raw != nil {
		grants, ok := raw.([]kbGrant)
		if !ok || len(grants) > 4096 {
			return identity, ErrForbidden
		}
		identity.KBPresent, identity.KBNil = true, grants == nil
		if grants != nil {
			identity.KB = make([]types.WikiReadKBGrantIdentity, 0, len(grants))
		}
		for _, grant := range grants {
			identity.KB = append(identity.KB, types.WikiReadKBGrantIdentity{
				Caller: grant.caller,
				KB:     grant.kbID, Tenant: grant.tenantID, Permission: grant.permission, Task: grant.task,
			})
		}
	}
	if raw := ctx.Value(types.SharedAgentGrantContextKey); raw != nil {
		grant, ok := raw.(agentGrant)
		if !ok {
			return identity, ErrForbidden
		}
		scope, err := grant.scope.WikiReadIdentity()
		if err != nil {
			return identity, err
		}
		identity.AgentPresent, identity.AgentCaller, identity.AgentScope = true, grant.caller, scope
	}
	return identity, nil
}
