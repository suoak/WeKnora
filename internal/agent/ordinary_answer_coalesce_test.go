package agent

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/answerwindow"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

// The channel retains the guard's bounded sixteen-frame queue. This synthetic
// adapter measures raw-frame checks independently of real synchronous EventBus
// subscribers; it does not claim to run the service's Web guard or storage.
type ordinaryCoalesceChat struct {
	mockChat
	frames []types.StreamResponse
	raw    atomic.Int64
	checks atomic.Int64
	closed chan struct{}
}

func (m *ordinaryCoalesceChat) ChatStream(ctx context.Context, _ []chat.Message,
	_ *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	out := make(chan types.StreamResponse, 16)
	go func() {
		defer close(out)
		defer close(m.closed)
		for _, frame := range m.frames {
			m.raw.Add(1)
			m.checks.Add(1)
			if err := answerwindow.CheckContext(ctx); err != nil {
				return
			}
			select {
			case out <- frame:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out, nil
}

func ordinaryCoalesceFrames() (string, []types.StreamResponse) {
	// This performance-only input is visible prose, not an unregistered private
	// citation handle. Protocol filtering has its own exact-text regression.
	body := []rune(strings.Repeat("合", 514))
	body = append(body, []rune(strings.Repeat("。", 524-len(body)))...)
	frames := make([]types.StreamResponse, 0, 25)
	for i := 0; i < 24; i++ {
		a, b := i*len(body)/24, (i+1)*len(body)/24
		frames = append(frames, types.StreamResponse{
			ResponseType: types.ResponseTypeAnswer, Content: string(body[a:b]),
		})
	}
	frames = append(frames, types.StreamResponse{
		ResponseType: types.ResponseTypeAnswer, Done: true, FinishReason: "stop",
		Usage: &types.TokenUsage{TotalTokens: 27},
	})
	return string(body), frames
}

func TestOrdinaryAnswerCoalescesSlowPublicationWithinOverall(t *testing.T) {
	for _, windowed := range []bool{false, true} {
		name := "legacy_control"
		if windowed {
			name = "ordinary_window"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				body, frames := ordinaryCoalesceFrames()
				require.Len(t, []rune(body), 524)
				start := time.Now()
				parent, cancel := context.WithDeadline(t.Context(), start.Add(240*time.Second))
				defer cancel()
				ctx := parent
				if windowed {
					var window *answerwindow.Window
					ctx, window = answerwindow.New(parent, parent, start.Add(180*time.Second),
						start.Add(240*time.Second), 60*time.Second, true,
						func(context.Context) (bool, error) { return false, nil })
					defer window.Close()
				}
				ctx = event.CapturePublications(ctx)
				model := &ordinaryCoalesceChat{frames: frames, closed: make(chan struct{})}
				e := newTestEngine(t, model)
				var published strings.Builder
				var firstCandidate, firstWrite time.Time
				calls, proof, writes := 0, 0, 0
				e.eventBus.On(event.EventAgentFinalAnswer, func(work context.Context, evt event.Event) error {
					data := evt.Data.(event.AgentFinalAnswerData)
					calls++
					proof++
					if firstCandidate.IsZero() {
						firstCandidate = time.Now()
					}
					// Two nested authorization/write stages on the real synchronous
					// callback. Their wall time is counted once, never added twice.
					if err := event.CheckPublication(work); err != nil {
						return err
					}
					time.Sleep(4 * time.Second)
					if err := work.Err(); err != nil {
						return err
					}
					writes++
					published.WriteString(data.Content)
					if firstWrite.IsZero() {
						firstWrite = time.Now()
					}
					return nil
				})
				time.Sleep(149 * time.Second) // Same admitted ordinary round as the measured final round.
				response, err := e.streamThinkingToEventBus(ctx, emptyMessages(), nil, 0, "synthetic")
				<-model.closed
				t.Logf("window=%t elapsed=%s raw=%d checks=%d publications=%d proofs=%d writes=%d chars=%d err=%v",
					windowed, time.Since(start), model.raw.Load(), model.checks.Load(), calls, proof, writes,
					len([]rune(published.String())), err)
				if !windowed {
					require.Error(t, err)
					require.GreaterOrEqual(t, time.Since(start), 240*time.Second)
					return
				}
				require.NoError(t, err, "same stream must finish before 240s without extending the budget")
				require.Less(t, time.Since(start), 240*time.Second)
				require.Equal(t, body, response.Content)
				require.Equal(t, "stop", response.FinishReason)
				require.Equal(t, body, published.String())
				require.Equal(t, int64(len(frames)), model.raw.Load())
				require.Equal(t, model.raw.Load(), model.checks.Load(), "no raw-frame check may be coalesced away")
				require.Less(t, calls, 12)
				require.Equal(t, calls, proof)
				require.Equal(t, calls, writes)
				require.Equal(t, start.Add(149*time.Second), firstCandidate, "first body is never buffered")
				require.Equal(t, firstCandidate.Add(4*time.Second), firstWrite)
				require.True(t, response.AnswerStreamed)
				require.Equal(t, 27, response.Usage.TotalTokens)
			})
		})
	}
}
