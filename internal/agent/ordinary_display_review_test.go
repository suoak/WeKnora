package agent

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestOrdinaryReviewConfirmedPrefixTimer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, window := ordinaryCoalesceContext(t.Context())
		defer window.Close()
		model := &synthesisTimerChat{mockChat: &mockChat{}, stream: make(chan types.StreamResponse)}
		e := newTestEngine(t, model)
		var body strings.Builder
		e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, ev event.Event) error {
			body.WriteString(ev.Data.(event.AgentFinalAnswerData).Content)
			return nil
		})
		result := make(chan error, 1)
		go func() { _, err := e.streamThinkingToEventBus(ctx, emptyMessages(), nil, 0, "s"); result <- err }()
		model.stream <- types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Content: "first"}
		model.stream <- types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Content: "before"}
		model.stream <- types.StreamResponse{
			ResponseType: types.ResponseTypeThinking, Content: "thought",
		}
		time.Sleep(81 * time.Millisecond)
		require.Equal(t, "firstbefo", body.String(), "only confirmed prose may flush while re remains undecided")
		model.stream <- types.StreamResponse{
			ResponseType: types.ResponseTypeAnswer, Content: "after", Done: true, FinishReason: "stop",
		}
		close(model.stream)
		require.NoError(t, <-result)
		require.Equal(t, "firstbeforeafter", body.String())
	})
}

func TestOrdinaryReviewProgressAndLeadingSpace(t *testing.T) {
	for _, mode := range []string{"progress", "leading_space"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				frames := []types.StreamResponse{
					{ResponseType: types.ResponseTypeAnswer, Content: "first"},
					{ResponseType: types.ResponseTypeAnswer, Content: "before"},
				}
				want := "firstbeforeafter"
				if mode == "progress" {
					for range 40 {
						frames = append(frames, types.StreamResponse{
							ResponseType: types.ResponseTypeThinking, Content: "thought",
						})
					}
					frames = append(frames, types.StreamResponse{
						ResponseType: types.ResponseTypeAnswer, Content: "after", Done: true, FinishReason: "stop",
					})
				} else {
					want = "  <b>ok</b>!"
					frames = []types.StreamResponse{{
						ResponseType: types.ResponseTypeAnswer, Content: want, Done: true, FinishReason: "stop",
					}}
				}
				e := newTestEngine(t, &mockChat{responses: []mockResponse{{chunks: frames}}})
				ctx, window := ordinaryCoalesceContext(t.Context())
				defer window.Close()
				var body strings.Builder
				e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, ev event.Event) error {
					body.WriteString(ev.Data.(event.AgentFinalAnswerData).Content)
					return nil
				})
				response, err := e.streamThinkingToEventBus(ctx, emptyMessages(), nil, 0, "s")
				require.NoError(t, err)
				require.Equal(t, want, body.String())
				require.Equal(t, want, response.Content)
			})
		})
	}
}

func TestOrdinaryReviewInlineTailKeepsCandidate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		model := &ordinaryBoundaryChat{
			started: start, finished: make(chan struct{}),
			frames: []ordinaryBoundaryFrame{
				{150 * time.Second, types.StreamResponse{
					ResponseType: types.ResponseTypeAnswer, Content: "first",
				}},
				{160 * time.Second, types.StreamResponse{
					ResponseType: types.ResponseTypeAnswer, Content: "<thi",
				}},
				{170 * time.Second, types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Content: " "}},
			},
		}
		e := newTestEngine(t, model)
		e.config.LLMCallTimeout = 300
		ctx, window := ordinaryCoalesceContext(t.Context())
		defer window.Close()
		var body strings.Builder
		e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, ev event.Event) error {
			body.WriteString(ev.Data.(event.AgentFinalAnswerData).Content)
			return nil
		})
		_, err := e.streamThinkingToEventBus(ctx, emptyMessages(), nil, 0, "s")
		<-model.finished
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, start.Add(220*time.Second), model.closedAt)
		require.Equal(t, "first<thi ", body.String())
	})
}

func TestOrdinaryReviewInlineMixedThoughtTailSource(t *testing.T) {
	for _, visible := range []bool{false, true} {
		t.Run(map[bool]string{false: "hidden_only", true: "new_visible"}[visible], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				suffix := " <think>hidden</think>"
				limit := 220 * time.Second
				want := "first<thi "
				if visible {
					suffix += "new"
					limit = 230 * time.Second
					want += "new"
				}
				model := &ordinaryBoundaryChat{
					started: start, finished: make(chan struct{}),
					frames: []ordinaryBoundaryFrame{
						{150 * time.Second, types.StreamResponse{
							ResponseType: types.ResponseTypeAnswer, Content: "first",
						}},
						{160 * time.Second, types.StreamResponse{
							ResponseType: types.ResponseTypeAnswer, Content: "<thi",
						}},
						{170 * time.Second, types.StreamResponse{
							ResponseType: types.ResponseTypeAnswer, Content: suffix,
						}},
					},
				}
				e := newTestEngine(t, model)
				e.config.LLMCallTimeout = 300
				ctx, window := ordinaryCoalesceContext(t.Context())
				defer window.Close()
				var body strings.Builder
				e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, ev event.Event) error {
					body.WriteString(ev.Data.(event.AgentFinalAnswerData).Content)
					return nil
				})
				_, err := e.streamThinkingToEventBus(ctx, emptyMessages(), nil, 0, "s")
				<-model.finished
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.Equal(t, start.Add(limit), model.closedAt)
				require.Equal(t, want, body.String())
			})
		})
	}
}

func TestOrdinaryReviewSameFeedVisibleLeadingSpace(t *testing.T) {
	for _, windowed := range []bool{true, false} {
		for _, mode := range []string{"visible", "whitespace_only", "separate_feed"} {
			whitespaceOnly := mode == "whitespace_only"
			t.Run(map[bool]string{true: "window", false: "no_window"}[windowed]+"/"+
				mode, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					input, want := "  <think>hidden</think>new", "  new"
					if whitespaceOnly {
						input = "  <think>hidden</think>"
						want = ""
					}
					if mode == "separate_feed" {
						input = "new"
						want = "new"
					}
					frames := []types.StreamResponse{{
						ResponseType: types.ResponseTypeAnswer,
						Content:      input, Done: true, FinishReason: "stop",
					}}
					if mode == "separate_feed" {
						frames = append([]types.StreamResponse{{
							ResponseType: types.ResponseTypeAnswer,
							Content:      "  <think>hidden</think>",
						}}, frames...)
					}
					model := &mockChat{responses: []mockResponse{{chunks: frames}}}
					e := newTestEngine(t, model)
					ctx := t.Context()
					if windowed {
						phase, window := ordinaryCoalesceContext(ctx)
						ctx = phase
						defer window.Close()
					}
					var published strings.Builder
					e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, ev event.Event) error {
						published.WriteString(ev.Data.(event.AgentFinalAnswerData).Content)
						return nil
					})
					response, err := e.streamThinkingToEventBus(ctx, emptyMessages(), nil, 0, "s")
					require.NoError(t, err)
					require.Equal(t, want, response.Content)
					if whitespaceOnly {
						require.Empty(t, published.String())
					} else {
						require.Equal(t, want, published.String())
					}
				})
			})
		}
	}
}
