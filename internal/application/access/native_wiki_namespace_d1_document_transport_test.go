package access_test

import (
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestD1DocumentNamespaceBodyAcrossOwnedLifetimes(t *testing.T) {
	f := n1Real(t, true)
	pool, err := f.db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	started := time.Now()
	h, err := access.NewNativeD1SourcesPrefixForTest(f.db, f.ctx, []string{"public-doc"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.Abort(nil) })
	result, err := h.DocumentNamespaceBody()
	t.Logf("PARTIAL NAMESPACE BODY only elapsed=%s queries=%d driver=%d rows=%d reserved_rows=%d raw=%d doc_headers=%d doc_material=%d asset_headers=%d asset_material=%d", time.Since(started), result.Queries, result.DriverQueries, result.RegisteredRows, result.Rows, result.Raw, result.Headers[types.NativeWikiNamespaceD1Document], result.Materials[types.NativeWikiNamespaceD1Document], result.Headers[types.NativeWikiNamespaceD1AssetVersion], result.Materials[types.NativeWikiNamespaceD1AssetVersion])
	require.NoError(t, err)
	require.Equal(t, uint8(3), result.Lifetimes)
	require.Equal(t, result.Queries, result.DriverQueries)
	require.Equal(t, result.DriverQueries, result.RegisteredRows)
	require.GreaterOrEqual(t, result.Materials[types.NativeWikiNamespaceD1Document], uint64(3))
	require.Equal(t, result.Materials[types.NativeWikiNamespaceD1Document], result.Materials[types.NativeWikiNamespaceD1AssetVersion])
	require.Equal(t, result.Headers[types.NativeWikiNamespaceD1Document], result.Materials[types.NativeWikiNamespaceD1Document])
	require.Equal(t, result.Headers[types.NativeWikiNamespaceD1AssetVersion], result.Materials[types.NativeWikiNamespaceD1AssetVersion])
	require.Less(t, time.Since(started), 2*time.Second)
	require.Zero(t, h.OriginalObservedCount(), "no final merge is manufactured by this partial body control")
	require.Zero(t, pool.Stats().InUse)
}
