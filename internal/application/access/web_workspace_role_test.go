package access

import (
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestWebWorkspaceAccessRejectsStaleCallerRole(t *testing.T) {
	resolver, _, members, _ := newWebWorkspaceFixture()
	ctx := webUserContext("user-a", 1, types.TenantRoleAdmin)
	selection := &types.KnowledgeScope{Mode: types.KnowledgeScopeModeSelected, TenantIDs: []uint64{2}}
	grant, err := resolver.Resolve(ctx, selection)
	require.NoError(t, err)
	members.members["user-a"][0].Role = types.TenantRoleViewer
	require.ErrorIs(t, grant.Revalidate(ctx), ErrForbidden)
	_, err = resolver.Resolve(ctx, selection)
	require.ErrorIs(t, err, ErrForbidden, "re-resolving must not retain a stale role outside selected spaces")
	fresh := webUserContext("user-a", 1, types.TenantRoleViewer)
	grant, err = resolver.Resolve(fresh, selection)
	require.NoError(t, err)
	require.Equal(t, types.TenantRoleViewer, grant.Caller().Role)
	members.members["user-a"][1].Role = types.TenantRoleViewer
	require.ErrorIs(t, grant.Revalidate(fresh), ErrForbidden, "source role changes invalidate an in-flight grant")
}
