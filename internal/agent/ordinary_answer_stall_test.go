package agent

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type ordinarySilentProvider struct{ mockChat }

func (*ordinarySilentProvider) ChatStream(context.Context, []chat.Message,
	*chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	return make(chan types.StreamResponse), nil // Deliberately ignores cancellation and never closes.
}

func TestOrdinaryAnswerStallWatchdogExitsUnresponsiveProvider(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newTestEngine(t, &ordinarySilentProvider{})
		start := time.Now()
		_, err := e.streamLLMToEventBus(t.Context(), emptyMessages(), nil, nil)
		require.ErrorIs(t, err, errLLMStreamStalled)
		require.NoError(t, t.Context().Err())
		require.Equal(t, defaultLLMStallTimeout, time.Since(start))
	})
}
