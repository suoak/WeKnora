package access

import (
	"context"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestWebRankSQLStagesAreFixedAndPreserveContext(t *testing.T) {
	ctx, cancel := context.WithTimeout(webUserContext("user-a", 1, types.TenantRoleViewer), time.Second)
	defer cancel()
	caller := types.CallerFromContext(ctx)
	deadline, _ := ctx.Deadline()
	var labels []string
	finishes := 0
	observed := WithWebRankSQLStages(ctx, func(current context.Context, label string) (context.Context, func()) {
		require.Equal(t, caller, types.CallerFromContext(current))
		currentDeadline, _ := current.Deadline()
		require.Equal(t, deadline, currentDeadline)
		labels = append(labels, label)
		return current, func() { finishes++ }
	})
	for _, label := range []string{"rank_indexed", "rank_dimension", "rank_keyword", "rank_vector"} {
		current, finish := BeginWebRankSQLStage(observed, label)
		require.Equal(t, caller, types.CallerFromContext(current))
		finish()
	}
	require.Equal(t, []string{"rank_indexed", "rank_dimension", "rank_keyword", "rank_vector"}, labels)
	require.Equal(t, 4, finishes)
	current, finish := BeginWebRankSQLStage(observed, "untrusted-query-text")
	require.Same(t, observed, current)
	finish()
	require.Len(t, labels, 4, "unknown labels never reach the observer")
	current, finish = BeginWebRankSQLStage(ctx, "rank_indexed")
	require.Same(t, ctx, current)
	finish()
}
