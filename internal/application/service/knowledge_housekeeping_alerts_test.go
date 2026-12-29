package service

import (
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestWikiHoldAlertCountsUseLatestKnownProgress(t *testing.T) {
	now := time.Now()
	held := []types.Knowledge{
		{ID: "recent", UpdatedAt: now.Add(-time.Hour)},
		{ID: "delayed", UpdatedAt: now.Add(-2 * time.Hour)},
		{ID: "stalled", UpdatedAt: now.Add(-24 * time.Hour)},
		{ID: "review", UpdatedAt: now.Add(-48 * time.Hour)},
		{ID: "progressing", UpdatedAt: now.Add(-72 * time.Hour)},
		{ID: "unknown"},
		{ID: "future", UpdatedAt: now.Add(time.Hour)},
	}
	beats := map[string]time.Time{"progressing": now.Add(-time.Minute)}
	before := append([]types.Knowledge(nil), held...)
	delayed, stalled, review := wikiHoldAlertCounts(held, beats, now, 70*time.Minute)
	require.Equal(t, 1, delayed)
	require.Equal(t, 1, stalled)
	require.Equal(t, 1, review)
	require.Equal(t, before, held, "alerts cannot modify document or Wiki state")
	delayed, stalled, review = wikiHoldAlertCounts(held, nil, now, 70*time.Minute)
	require.Zero(t, delayed)
	require.Zero(t, stalled)
	require.Zero(t, review, "probe failure is unknown, never evidence for automatic recovery")
}
