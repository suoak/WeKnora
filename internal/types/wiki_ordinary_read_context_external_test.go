package types_test

import (
	"testing"

	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestWikiOrdinaryReadContextOriginalWeb(t *testing.T) {
	ctx := types.WithLocalSourceContentRead(types.WithLegacyReadScope(documentaccess.Web("A", 1)))
	require.Equal(t, uint64(1), types.WorkspaceWebReadTenant(ctx))
	require.Nil(t, ctx.Value(types.WebWorkspaceAccessContextKey))
	require.Nil(t, ctx.Value(types.WebKnowledgeAccessContextKey))
	require.NoError(t, types.CheckWikiOrdinaryReadContext(ctx))
}
