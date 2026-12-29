package repository

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWebPendingBodyProofBatchesOnlyWithinOneOutputPhase(t *testing.T) {
	batch := &WebPendingWikiBodyBatch{}
	var calls atomic.Int32
	live := &webBodyBatchAuthorization{entries: map[string]string{"doc": "version"}}
	load := func() *webBodyBatchAuthorization { calls.Add(1); return live }
	ctx := WithFreshWebPendingWikiBodyProof(context.Background())
	phase := ctx.Value(webBodyOutputProofKey{}).(*webBodyOutputProof)
	var workers sync.WaitGroup
	for range 20 {
		workers.Add(1)
		go func() { defer workers.Done(); phase.authorize(batch, load) }()
	}
	workers.Wait()
	require.EqualValues(t, 1, calls.Load(), "one source batch shared by all hits in a phase")
	// Permission/version loss after metadata I/O cannot reuse earlier authority.
	live = &webBodyBatchAuthorization{entries: map[string]string{}}
	next := WithFreshWebPendingWikiBodyProof(ctx).Value(webBodyOutputProofKey{}).(*webBodyOutputProof)
	require.Empty(t, next.authorize(batch, load).entries)
	require.EqualValues(t, 2, calls.Load())
	// A failed proof stays failed for the phase; no successful retry bypass.
	live = &webBodyBatchAuthorization{entries: map[string]string{"doc": "version"}}
	require.Empty(t, next.authorize(batch, load).entries)
	require.EqualValues(t, 2, calls.Load())
	other := &WebPendingWikiBodyBatch{}
	require.NotEmpty(t, next.authorize(other, load).entries)
	require.EqualValues(t, 3, calls.Load(), "distinct target batches never share authority")
}

func TestWebPendingBodyRevalidateHonorsEffectiveContext(t *testing.T) {
	ctx, cancel := context.WithCancel(WithFreshWebPendingWikiBodyProof(context.Background()))
	cancel()
	fence, err := (&WebPendingWikiBodyBatch{}).Revalidate(ctx, "doc")
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, fence)
}
