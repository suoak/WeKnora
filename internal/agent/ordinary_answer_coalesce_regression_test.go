package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/answerwindow"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestOrdinaryAnswerCoalesceDecoderEOFThreshold(t *testing.T) {
	for _, size := range []int{510, 511, 512} {
		for _, done := range []bool{false, true} {
			t.Run(fmt.Sprintf("bytes_%d_done_%t", size, done), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx, window := ordinaryCoalesceContext(t.Context())
					defer window.Close()
					frames := []types.StreamResponse{
						{ResponseType: types.ResponseTypeAnswer, Content: "first"},
						{ResponseType: types.ResponseTypeAnswer, Content: strings.Repeat("x", size) + "r"},
					}
					if done {
						frames = append(frames, types.StreamResponse{
							ResponseType: types.ResponseTypeAnswer, Done: true, FinishReason: "stop",
						})
					}
					e := newTestEngine(t, &mockChat{responses: []mockResponse{{chunks: frames}}})
					var body strings.Builder
					e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
						body.WriteString(evt.Data.(event.AgentFinalAnswerData).Content)
						return nil
					})
					response, err := e.streamThinkingToEventBus(ctx, emptyMessages(), nil, 0, "s")
					if done {
						require.NoError(t, err)
						require.Equal(t, "first"+strings.Repeat("x", size)+"r", body.String())
						require.Equal(t, body.String(), response.Content)
					} else {
						require.Error(t, err)
						require.Nil(t, response)
						want := "first"
						if size >= 512 {
							want += strings.Repeat("x", size) // Already successfully published before EOF.
						}
						require.Equal(t, want, body.String(), "abnormal EOF must not publish a decoder flush")
						time.Sleep(time.Second)
						require.Equal(t, want, body.String(), "a rejected decoder tail cannot be replayed")
					}
				})
			})
		}
	}
}

func TestOrdinaryAnswerCoalescePerPublicationCandidate(t *testing.T) {
	for _, failure := range []error{access.ErrForbidden, errors.New("synthetic ACK unknown")} {
		t.Run(failure.Error(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				ctx, window := ordinaryCoalesceContext(t.Context())
				defer window.Close()
				var candidates []time.Time
				var bodies []string
				var remaining []any
				c := newOrdinaryAnswerCoalescer(ctx, func(part string, candidate time.Time) {
					candidates = append(candidates, candidate)
					bodies = append(bodies, part)
					if strings.Contains(part, "new-body") {
						window.Reject(failure) // No append or acknowledgement for this publication.
						return
					}
					if strings.TrimSpace(part) != "" {
						require.NoError(t, window.AuthorizedBody(candidate))
					}
					remaining = append(remaining, window.DiagnosticFields(time.Now())["answer_window_remaining_ms"])
				})
				defer c.body.discard()
				time.Sleep(150 * time.Second)
				c.feed("first", time.Now())
				time.Sleep(10 * time.Second)
				old := time.Now()
				c.feed(strings.Repeat("o", 511), old)
				// Do not advance the timer while waiting: simulate a synchronous
				// callback/guard occupying this same driver before its next feed.
				time.Sleep(10 * time.Second)
				c.feed(strings.Repeat(" ", 4096)+"new-body", time.Now())
				require.ErrorIs(t, c.body.err, failure)
				require.Len(t, candidates, 4)
				require.Equal(t, start.Add(150*time.Second), candidates[0])
				require.Equal(t, old, candidates[1], "old text cannot borrow a later unacknowledged candidate")
				require.True(t, candidates[2].IsZero(), "an all-whitespace publication has no body candidate")
				require.EqualValues(t, 50000, remaining[1], "only old successfully written text may renew to 220s")
				require.EqualValues(t, remaining[1], remaining[2], "whitespace never renews the window")
				calls := len(bodies)
				c.feed("replay", time.Now())
				require.Equal(t, calls, len(bodies), "failure is absorbing, including an unknown acknowledgement")
			})
		})
	}
}
