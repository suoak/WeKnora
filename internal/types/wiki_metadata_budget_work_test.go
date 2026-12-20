package types

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWikiMetadataProofBoundsAtAndOver(t *testing.T) {
	ctx := context.Background()
	for _, test := range []struct {
		name         string
		count        int
		raw, encoded int64
		duration     time.Duration
	}{
		{"count", wikiMetadataCandidateLimit, 0, 0, 0},
		{"raw", 0, wikiMetadataRawLimit, 0, 0},
		{"encoded", 0, 0, wikiMetadataEncodedLimit, 0},
		{"time", 0, 0, 0, wikiMetadataProofDuration},
	} {
		t.Run(test.name, func(t *testing.T) {
			b := &wikiMetadataProofBudget{}
			require.NoError(t, b.consume(ctx, test.count, test.raw, test.encoded, test.duration))
			count, raw, encoded, duration := 0, int64(0), int64(0), time.Duration(0)
			switch test.name {
			case "count":
				count = 1
			case "raw":
				raw = 1
			case "encoded":
				encoded = 1
			case "time":
				duration = time.Nanosecond
			}
			require.True(t, WikiMetadataReadBudgetOnly(b.consume(ctx, count, raw, encoded, duration)))
			// Refusal must not advance/reinitialize or silently return a prefix.
			require.Equal(t, test.count, b.candidates)
			require.Equal(t, test.raw, b.raw)
			require.Equal(t, test.encoded, b.encoded)
			require.Equal(t, test.duration, b.work)
		})
	}
	for _, n := range []int64{-1, wikiMetadataRawLimit + 1, math.MaxInt64} {
		_, err := wikiMetadataHexTransportBytes(n)
		require.True(t, WikiMetadataReadBudgetOnly(err))
	}
	n, err := wikiMetadataHexTransportBytes(wikiMetadataRawLimit)
	require.NoError(t, err)
	require.EqualValues(t, wikiMetadataEncodedLimit, n)
}

func TestWikiMetadataProofCancellationWinsOverBudget(t *testing.T) {
	b := &wikiMetadataProofBudget{}
	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, b.consume(ctx, 64, 1024, 2048, time.Millisecond))
	cancel()
	err := b.consume(ctx, wikiMetadataCandidateLimit+1, math.MaxInt64, math.MaxInt64, time.Hour)
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, WikiMetadataReadBudgetOnly(err))
	require.Equal(t, 64, b.candidates)
}
