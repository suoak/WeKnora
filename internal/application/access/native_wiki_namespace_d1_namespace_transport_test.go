package access_test

import (
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"testing"
	"time"
)

func TestD1RealLocalNamespaceAtomicCompletion(t *testing.T) {
	f := n1Real(t, true)
	pool, err := f.db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	started := time.Now()
	h, err := access.NewNativeWikiD1ForTest(f.db, f.ctx, "public-kb", []string{"public-doc"})
	if h != nil {
		defer func() { _ = h.Abort(err) }()
		t.Logf("prefix result=%+v", h.D1Result())
	}
	require.NoError(t, err, "real prefix including released legacy checks")
	require.Zero(t, h.OriginalObservedCount())
	require.NoError(t, h.Check(), "real frame namespace check")
	require.Zero(t, h.OriginalObservedCount(), "no observation merge before fresh completion")
	require.NoError(t, h.Complete(), "real fresh checks and atomic observation merge")
	require.True(t, h.Released())
	require.Equal(t, 1, h.OriginalObservedCount())
	require.Zero(t, pool.Stats().InUse)
	r := h.D1Result()
	require.Equal(t, uint8(3), r.Lifetimes)
	require.Equal(t, r.Queries, r.DriverQueries)
	require.Equal(t, r.DriverQueries, r.RegisteredRows)
	require.Equal(t, uint64(3), r.Profiles[types.NativeWikiNamespaceD1ProfileEncoding])
	require.Equal(t, uint64(3), r.Profiles[types.NativeWikiNamespaceD1ProfileOctetLength])
	require.Positive(t, r.Headers[types.NativeWikiNamespaceD1ObservedAssetVersions])
	require.Positive(t, r.Materials[types.NativeWikiNamespaceD1LegacyInvalidSourceUnion])
	require.Less(t, time.Since(started), 2*time.Second)
	t.Logf("FULL LOCAL NAMESPACE queries=%d driver=%d registered=%d reserved_rows=%d raw=%d lifetimes=%d elapsed=%s", r.Queries, r.DriverQueries, r.RegisteredRows, r.Rows, r.Raw, r.Lifetimes, time.Since(started))
}
