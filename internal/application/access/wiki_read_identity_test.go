package access

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestWikiReadIdentityActualKBGrantValuesAndRawMutation(t *testing.T) {
	caller := types.Caller{TenantID: 1, UserID: "reader", Role: types.TenantRoleViewer}
	ctx := types.WithCaller(context.Background(), caller)
	resolved := &KBAccess{
		Caller: caller, EffectiveTenantID: 2, Permission: types.OrgRoleViewer,
		KnowledgeBase: &types.KnowledgeBase{ID: "kb", TenantID: 2},
	}
	ctx = resolved.Context(ctx)
	identity, err := WikiReadIdentity(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(2), identity.KB[0].Tenant, "use actual resource owner, not caller tenant")
	forced, err := WikiReadIdentity(types.WithExecutionTenant(ctx, 777))
	require.NoError(t, err)
	require.Equal(t, uint64(2), forced.KB[0].Tenant, "execution tenant cannot rewrite a grant's owner")
	snapshot, err := types.CaptureWikiReadAuthority(ctx, WikiReadIdentity)
	require.NoError(t, err)
	require.True(t, snapshot.Matches(ctx))
	for _, field := range []string{"caller", "role", "tenant", "kb", "permission", "task"} {
		t.Run(field, func(t *testing.T) {
			grants := append([]kbGrant(nil), ctx.Value(types.KBGrantsContextKey).([]kbGrant)...)
			switch field {
			case "caller":
				grants[0].caller.UserID = "other"
			case "role":
				grants[0].caller.Role = types.TenantRoleAdmin
			case "tenant":
				grants[0].tenantID = 3
			case "kb":
				grants[0].kbID = "other"
			case "permission":
				grants[0].permission = types.OrgRoleEditor
			case "task":
				grants[0].task = true
			}
			require.False(t, snapshot.Matches(context.WithValue(ctx, types.KBGrantsContextKey, grants)))
		})
	}
	// A stale separately supplied identity cannot conceal raw grant mutation.
	ctx.Value(types.KBGrantsContextKey).([]kbGrant)[0].permission = types.OrgRoleEditor
	require.False(t, snapshot.Matches(ctx))
	for _, malformed := range []any{"kb", []string{"kb"}, new(int)} {
		_, err := WikiReadIdentity(context.WithValue(ctx, types.KBGrantsContextKey, malformed))
		require.Error(t, err)
	}
}

func TestWikiReadIdentitySharedOwnerAllSelectionOrderAndCaller(t *testing.T) {
	caller := types.Caller{TenantID: 1, UserID: "reader", Role: types.TenantRoleViewer}
	agent := &types.CustomAgent{TenantID: 9}
	agent.Config.KBSelectionMode = "selected"
	agent.Config.KnowledgeBases = []string{"a", "b"}
	ctx := WithSharedAgent(types.WithCaller(context.Background(), caller), agent)
	identity, err := WikiReadIdentity(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(9), identity.AgentScope.Tenant)
	require.Equal(t, []string{"a", "b"}, identity.AgentScope.IDs)
	forced, err := WikiReadIdentity(types.WithExecutionTenant(ctx, 777))
	require.NoError(t, err)
	require.Equal(t, uint64(9), forced.AgentScope.Tenant, "execution tenant cannot rewrite shared agent owner")
	snapshot, err := types.CaptureWikiReadAuthority(ctx, WikiReadIdentity)
	require.NoError(t, err)
	require.True(t, snapshot.Matches(ctx), "legitimate exact shared grant must remain usable")
	for _, field := range []string{"owner", "all", "ids", "order", "caller", "role"} {
		t.Run(field, func(t *testing.T) {
			copyAgent := &types.CustomAgent{TenantID: 9}
			copyAgent.Config.KBSelectionMode, copyAgent.Config.KnowledgeBases = "selected", []string{"a", "b"}
			grant := ctx.Value(types.SharedAgentGrantContextKey).(agentGrant)
			switch field {
			case "owner":
				copyAgent.TenantID = 8
			case "all":
				copyAgent.Config.KBSelectionMode = "all"
			case "ids":
				copyAgent.Config.KnowledgeBases = []string{"a", "c"}
			case "order":
				copyAgent.Config.KnowledgeBases = []string{"b", "a"}
			case "caller":
				grant.caller.UserID = "other"
			case "role":
				grant.caller.Role = types.TenantRoleAdmin
			}
			grant.scope = types.NewSharedAgentKBScope(copyAgent)
			require.False(t, snapshot.Matches(context.WithValue(ctx, types.SharedAgentGrantContextKey, grant)))
		})
	}
	_, err = WikiReadIdentity(context.WithValue(ctx, types.SharedAgentGrantContextKey, "malformed"))
	require.Error(t, err)
}
