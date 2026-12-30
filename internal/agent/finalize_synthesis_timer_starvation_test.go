package agent

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

// TestSynthesisTimerNotStarvedByReadyFrames proves that an expired timer is
// checked after a processed ready frame even while the provider queue stays
// continuously readable with empty Answer and usage-only frames. The timer
// callback must run synchronously on the stream consumer before the queue is
// drained or EOF is reached, and must not lose terminal usage.
func TestSynthesisTimerNotStarvedByReadyFrames(t *testing.T) {
	const emptyFrames = 24
	chunks := []types.StreamResponse{
		{ResponseType: types.ResponseTypeAnswer, Content: "first"},
		{ResponseType: types.ResponseTypeAnswer, Content: "second"},
	}
	for i := 0; i < emptyFrames; i++ {
		chunk := types.StreamResponse{ResponseType: types.ResponseTypeAnswer}
		if i%6 == 5 {
			chunk.Usage = &types.TokenUsage{TotalTokens: 5 + i}
		}
		chunks = append(chunks, chunk)
	}
	chunks = append(chunks, types.StreamResponse{
		ResponseType: types.ResponseTypeAnswer,
		Done:         true,
		FinishReason: "stop",
		Usage:        &types.TokenUsage{TotalTokens: 137},
	})
	model := &mockChat{responses: []mockResponse{{chunks: chunks}}}
	engine := newTestEngine(t, model)

	ready := make(chan time.Time, 1)
	var armed atomic.Bool
	var processed atomic.Int32
	var fired atomic.Int32
	var firedAt atomic.Int32
	var fireAfterReturn atomic.Bool
	var returned atomic.Bool
	wait := &synthesisStreamWait{
		timer: func() <-chan time.Time {
			if armed.Load() {
				return ready
			}
			return nil
		},
		fire: func() error {
			fired.Add(1)
			firedAt.Store(processed.Load())
			if returned.Load() {
				fireAfterReturn.Store(true)
			}
			return nil
		},
	}
	result, err := engine.streamLLMToEventBusWithWait(
		event.CapturePublications(context.Background()),
		emptyMessages(),
		nil,
		func(chunk *types.StreamResponse, _ string) {
			n := processed.Add(1)
			if n == 2 {
				ready <- time.Now()
				armed.Store(true)
			}
			_ = chunk
		},
		wait,
	)
	returned.Store(true)
	require.NoError(t, err)
	require.Equal(t, int32(1), fired.Load(), "expired timer fires exactly once")
	require.False(t, fireAfterReturn.Load(), "timer flush is synchronous on the stream consumer")
	at := firedAt.Load()
	require.GreaterOrEqual(t, at, int32(2), "the armed frame is processed before the timer check")
	require.Less(t, at, int32(len(chunks)),
		"timer flush happens while ready empty/usage frames remain, before EOF")
	require.Equal(t, "firstsecond", result.Content)
	require.NotNil(t, result.Usage)
	require.Equal(t, 137, result.Usage.TotalTokens, "terminal usage is not lost")
}

// TestSynthesisTimerProcessesReadyFrameBeforeExpiry covers a timer that is
// already ready before the first ready frame arrives. The frame's usage is
// applied before the synchronous flush, and a flush error still preserves the
// processed usage and stops consuming the queue.
func TestSynthesisTimerProcessesReadyFrameBeforeExpiry(t *testing.T) {
	ready := make(chan time.Time, 1)
	ready <- time.Now()
	chunks := make([]types.StreamResponse, 0, 13)
	chunks = append(chunks, types.StreamResponse{
		ResponseType: types.ResponseTypeAnswer,
		Usage:        &types.TokenUsage{TotalTokens: 41},
	})
	for i := 0; i < 11; i++ {
		chunks = append(chunks, types.StreamResponse{
			ResponseType: types.ResponseTypeAnswer,
			Usage:        &types.TokenUsage{TotalTokens: 42 + i},
		})
	}
	chunks = append(chunks, types.StreamResponse{
		ResponseType: types.ResponseTypeAnswer,
		Done:         true, FinishReason: "stop",
		Usage: &types.TokenUsage{TotalTokens: 99},
	})
	model := &mockChat{responses: []mockResponse{{chunks: chunks}}}
	engine := newTestEngine(t, model)
	var processed, fired, firedAt atomic.Int32
	flushErr := errors.New("synthetic timer publication rejected")
	wait := &synthesisStreamWait{
		timer: func() <-chan time.Time { return ready },
		fire: func() error {
			fired.Add(1)
			firedAt.Store(processed.Load())
			return flushErr
		},
	}
	result, err := engine.streamLLMToEventBusWithWait(
		event.CapturePublications(context.Background()),
		emptyMessages(),
		nil,
		func(*types.StreamResponse, string) {
			processed.Add(1)
		},
		wait,
	)
	require.ErrorIs(t, err, flushErr)
	require.Equal(t, int32(1), fired.Load())
	require.GreaterOrEqual(t, firedAt.Load(), int32(1),
		"a ready frame and its usage are processed before the expiry check")
	require.Less(t, firedAt.Load(), int32(len(chunks)),
		"the flush stops before draining the remaining queue")
	require.Equal(t, int32(firedAt.Load()), processed.Load(),
		"no further frames are consumed after the synchronous flush fails")
	require.NotNil(t, result.Usage)
	require.GreaterOrEqual(t, result.Usage.TotalTokens, 41,
		"usage reported by a processed frame before the failed flush is preserved")
	require.Less(t, result.Usage.TotalTokens, 99,
		"the terminal frame beyond the bounded ready quota is not consumed")
	require.LessOrEqual(t, firedAt.Load(), int32(9),
		"ready frames are processed under a finite quota before the flush")
}
