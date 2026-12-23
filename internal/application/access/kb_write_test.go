package access

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestKBWriteConsumesOperationGrant(t *testing.T) {
	ctx := callerContext()
	kb := &types.KnowledgeBase{ID: "kb", TenantID: types.CallerFromContext(ctx).TenantID}
	read, err := ResolveKB(ctx, KBRequest{Caller: types.CallerFromContext(ctx)}, kb, types.OrgRoleViewer, nil, nil)
	require.NoError(t, err)
	require.Equal(t, types.OrgRoleAdmin, read.Permission, "owner permission projection remains unchanged")
	require.ErrorIs(t, RequireKBWrite(read.Context(ctx), kb), ErrForbidden, "an owner read does not grant mutation")
	require.ErrorIs(t, RequireKBWrite(types.WithExecutionTenant(ctx, kb.TenantID), kb), ErrForbidden)
	write, err := ResolveKB(ctx, KBRequest{Caller: types.CallerFromContext(ctx)}, kb, types.OrgRoleEditor, nil, nil)
	require.NoError(t, err)
	ctx = logger.CloneContext(write.Context(ctx))
	require.NoError(t, RequireKBWrite(ctx, kb))
	require.ErrorIs(t, RequireKBWrite(ctx, &types.KnowledgeBase{ID: "other", TenantID: kb.TenantID}), ErrForbidden)
	require.ErrorIs(t, RequireKBWrite(ctx, &types.KnowledgeBase{ID: kb.ID, TenantID: kb.TenantID + 1}), ErrForbidden)
	for _, tt := range []struct {
		name    string
		scope   types.TenantAPIKeyScope
		allowed bool
	}{
		{"retrieve only", types.TenantAPIKeyScope{Capabilities: types.StringArray{"retrieve"}}, false},
		{
			"ingest",
			types.TenantAPIKeyScope{
				Capabilities:     types.StringArray{"ingest"},
				KnowledgeBaseIDs: types.StringArray{"kb"},
			},
			true,
		},

		{
			"wrong KB",
			types.TenantAPIKeyScope{
				Capabilities:     types.StringArray{"ingest"},
				KnowledgeBaseIDs: types.StringArray{"other"},
			},
			false,
		},

		{"full access", types.TenantAPIKeyScope{FullAccess: true}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := RequireKBWrite(types.WithTenantAPIKeyScope(ctx, tt.scope), kb)
			require.Equal(t, tt.allowed, err == nil)
		})
	}
}

func TestKBTaskWriteIsExplicitAndBounded(t *testing.T) {
	kb := &types.KnowledgeBase{ID: "kb", TenantID: 7}
	base := context.Background()
	ctx, err := WithKBTaskWrite(base, kb, 7)
	require.NoError(t, err)
	ctx = logger.CloneContext(ctx)
	require.Zero(t, types.CallerFromContext(ctx).TenantID, "a worker must not impersonate the tenant owner")
	require.NoError(t, RequireKBWrite(ctx, kb))
	allowed, err := NewKBPermissions(ctx, nil).Check("kb", 7, types.OrgRoleViewer)
	require.NoError(t, err)
	require.True(t, allowed, "a scoped write task can read its KB")
	allowed, err = NewKBPermissions(ctx, nil).Check("other", 7, types.OrgRoleViewer)
	require.NoError(t, err)
	require.False(t, allowed)
	require.ErrorIs(t, RequireKBWrite(ctx, &types.KnowledgeBase{ID: "other", TenantID: 7}), ErrForbidden)
	_, err = WithKBTaskWrite(base, kb, 8)
	require.ErrorIs(t, err, ErrForbidden)
	_, err = WithKBTaskWrite(base, kb, 0)
	require.ErrorIs(t, err, ErrForbidden)
	require.False(t, HasKBGrant(base, "kb", 7, types.OrgRoleEditor), "the parent context stays unmodified")
	request := callerContext()
	task, err := WithKBTaskWrite(request, kb, 7)
	require.NoError(t, err)
	require.Equal(t, types.CallerFromContext(request), types.CallerFromContext(task))
	changed := types.WithCaller(task, types.Caller{TenantID: 99, UserID: "another"})
	require.ErrorIs(t, RequireKBWrite(changed, kb), ErrForbidden)
}

func TestRequireKBDeleteContentWriteIsExplicitAndKeyBound(t *testing.T) {
	kb := &types.KnowledgeBase{ID: "kb", TenantID: 1, Type: types.KnowledgeBaseTypeDocument}
	base := types.WithTenantAPIKeyScope(callerContext(), types.TenantAPIKeyScope{
		KeyID: 9, ScopeType: types.APIKeyScopeUserMCP, Capabilities: types.StringArray{"delete_content"},
		KnowledgeBaseIDs: types.StringArray{"kb"},
	})
	withGrant := func(ctx context.Context) context.Context {
		grant, err := ResolveKB(ctx, KBRequest{Caller: types.CallerFromContext(ctx)}, kb, types.OrgRoleEditor, nil, nil)
		require.NoError(t, err)
		return logger.CloneContext(grant.Context(ctx))
	}
	require.NoError(t, RequireKBDeleteContentWrite(withGrant(base), kb))
	personalCaps := func(caps ...string) types.StringArray { return types.StringArray(caps) }
	for name, scope := range map[string]types.TenantAPIKeyScope{
		"full access": {FullAccess: true, Capabilities: personalCaps("delete_content")},
		"ingest only": {
			KeyID: 9, ScopeType: types.APIKeyScopeUserMCP, Capabilities: personalCaps("ingest"),
		},
		"add only": {
			KeyID: 9, ScopeType: types.APIKeyScopeUserMCP, Capabilities: personalCaps("add_content"),
		},
		"retrieve only": {
			KeyID: 9, ScopeType: types.APIKeyScopeUserMCP, Capabilities: personalCaps("retrieve"),
		},
		"tenant key": {
			KeyID: 9, ScopeType: types.APIKeyScopeTenant,
			Capabilities: personalCaps("delete_content", "ingest"),
		},
		"platform key": {
			KeyID: 9, ScopeType: types.APIKeyScopePlatform, Capabilities: personalCaps("delete_content"),
		},
		"missing key id": {
			ScopeType: types.APIKeyScopeUserMCP, Capabilities: personalCaps("delete_content"),
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := types.WithTenantAPIKeyScope(callerContext(), scope)
			require.ErrorIs(t, RequireKBDeleteContentWrite(withGrant(ctx), kb), ErrForbidden)
		})
	}
	require.ErrorIs(t, RequireKBDeleteContentWrite(types.WithTenantAPIKeyScope(callerContext(),
		types.TenantAPIKeyScope{
			KeyID: 9, ScopeType: types.APIKeyScopeUserMCP,
			Capabilities: types.StringArray{"delete_content"},
		}), kb), ErrForbidden,
		"an operation grant is still required")
	// Other KB scope stays bounded.
	granted := withGrant(base)
	other := types.WithTenantAPIKeyScope(granted, types.TenantAPIKeyScope{
		KeyID: 9, ScopeType: types.APIKeyScopeUserMCP, Capabilities: types.StringArray{"delete_content"},
		KnowledgeBaseIDs: types.StringArray{"other"},
	})
	require.ErrorIs(t, RequireKBDeleteContentWrite(other, kb), ErrForbidden)
	// delete_content is never treated as ingest: ordinary content write refuses it.
	require.ErrorIs(t, RequireKBWrite(withGrant(base), kb), ErrForbidden)
}
