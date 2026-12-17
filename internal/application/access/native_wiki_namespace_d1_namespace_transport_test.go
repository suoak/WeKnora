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

func TestD1ReleasedGrammarFailureSettlesExactOwnedCall(t *testing.T) {
	h, b, pool := d1AdmissionFixtureWithSources(t, true, []string{"public-doc"})
	b.armed.Store(false)
	require.NoError(t, h.CaptureForReleased())
	b.counts.begins.Store(0)
	b.counts.commits.Store(0)
	b.counts.rollbacks.Store(0)
	b.queries.Store(0)
	b.armed.Store(true)
	result := make(chan error, 1)
	go func() { result <- h.CheckReleased() }()
	waitN1Signal(t, b.entered)
	raw := <-b.life
	require.NoError(t, raw.Err())
	require.True(t, h.CorruptReleasedSequence())
	require.Zero(t, b.counts.rollbacks.Load())
	require.Zero(t, b.queries.Load())
	b.unblock()
	select {
	case err := <-result:
		require.ErrorIs(t, err, access.ErrNativeWikiNamespaceUnsupportedTerminal)
	case <-time.After(5 * time.Second):
		t.Fatal("poisoned real helper did not settle its exact owned call")
	}
	require.Error(t, raw.Err())
	require.EqualValues(t, 1, b.counts.begins.Load())
	require.EqualValues(t, 1, b.counts.rollbacks.Load())
	require.Zero(t, b.counts.commits.Load())
	require.Zero(t, b.queries.Load(), "grammar refusal precedes data SQL")
	require.Zero(t, h.OriginalObservedCount(), "failed released phase never merges observations")
	s := h.Snapshot()
	require.False(t, s.Current)
	require.False(t, s.Tx)
	require.False(t, s.Busy)
	require.False(t, s.Pending)
	require.Zero(t, s.NamespaceUses)
	require.False(t, s.OriginalUse)
	row, err := h.User(h.Context(), "B")
	require.Nil(t, row)
	require.ErrorIs(t, err, access.ErrNativeWikiNamespaceUnsupportedTerminal)
	require.EqualValues(t, 1, b.counts.begins.Load(), "poison cannot admit another Tx")
	require.Zero(t, b.queries.Load())
	require.ErrorIs(t, h.Abort(err), access.ErrNativeWikiNamespaceUnsupportedTerminal)
	waitN1Signal(t, h.Done())
	require.Zero(t, pool.Stats().InUse)
}
