package agent

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/Tencent/WeKnora/internal/answerwindow"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func ordinaryCoalesceContext(parent context.Context) (context.Context, *answerwindow.Window) {
	start := time.Now()
	ctx, window := answerwindow.New(parent, parent, start.Add(180*time.Second), start.Add(240*time.Second),
		60*time.Second, true, func(context.Context) (bool, error) { return false, nil })
	return event.CapturePublications(ctx), window
}

func TestOrdinaryAnswerCoalesceTimerAndRejection(t *testing.T) {
	for _, mode := range []string{"idle", "stop", "revoked", "unknown_write", "pending_input"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				parent, stop := context.WithCancel(t.Context())
				defer stop()
				ctx, window := ordinaryCoalesceContext(parent)
				defer window.Close()
				model := &synthesisTimerChat{mockChat: &mockChat{}, stream: make(chan types.StreamResponse)}
				e := newTestEngine(t, model)
				var body strings.Builder
				calls := 0
				var rejected error
				if mode == "revoked" {
					rejected = access.ErrForbidden
				} else if mode == "unknown_write" {
					rejected = errors.New("synthetic write acknowledgement unknown")
				}
				e.eventBus.On(event.EventAgentFinalAnswer, func(work context.Context, evt event.Event) error {
					calls++
					if calls == 2 && rejected != nil {
						return rejected
					}
					if err := work.Err(); err != nil {
						return err
					}
					body.WriteString(evt.Data.(event.AgentFinalAnswerData).Content)
					return nil
				})
				result := make(chan error, 1)
				go func() {
					_, err := e.streamThinkingToEventBus(ctx, emptyMessages(), nil, 0, "s")
					result <- err
				}()
				model.stream <- types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Content: "first"}
				model.stream <- types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Content: "pending"}
				synctest.Wait()
				require.Equal(t, "first", body.String())
				require.Equal(t, 1, calls)
				if mode == "stop" {
					stop()
				} else if mode == "pending_input" {
					window.Reject(answerwindow.ErrPendingInput)
				}
				time.Sleep(81 * time.Millisecond)
				synctest.Wait()
				if mode == "idle" {
					require.Equal(t, "firstpending", body.String(), "flush while next frame is absent")
					require.Equal(t, 2, calls)
					stop()
				} else {
					require.Equal(t, "first", body.String(), "failed/stopped tails cannot publish")
				}
				err := <-result
				require.Error(t, err)
				if rejected != nil {
					require.ErrorIs(t, err, rejected)
				}
				settled := calls
				time.Sleep(time.Second)
				require.Equal(t, settled, calls, "no timer callback can publish after the stream returns")
			})
		})
	}
}

func TestOrdinaryAnswerCoalesceRejectsUnvalidatedTail(t *testing.T) {
	for _, mode := range []string{"eof", "error", "incomplete"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				frames := []types.StreamResponse{
					{ResponseType: types.ResponseTypeAnswer, Content: "first"},
					{ResponseType: types.ResponseTypeAnswer, Content: "uncommitted"},
				}
				switch mode {
				case "error":
					frames = append(frames, types.StreamResponse{
						ResponseType: types.ResponseTypeError, Content: "synthetic",
					})
				case "incomplete":
					frames = append(frames, types.StreamResponse{
						ResponseType: types.ResponseTypeAnswer, Done: true, FinishReason: types.FinishReasonIncomplete,
					})
				}
				e := newTestEngine(t, &mockChat{responses: []mockResponse{{chunks: frames}}})
				ctx, window := ordinaryCoalesceContext(t.Context())
				defer window.Close()
				var body strings.Builder
				e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
					body.WriteString(evt.Data.(event.AgentFinalAnswerData).Content)
					return nil
				})
				response, err := e.streamThinkingToEventBus(ctx, emptyMessages(), nil, 0, "s")
				require.Error(t, err)
				require.Nil(t, response)
				require.Equal(t, "first", body.String())
				time.Sleep(time.Second)
				require.Equal(t, "first", body.String())
			})
		})
	}
}

func TestOrdinaryAnswerCoalesceLeadingWhitespaceKeepsFirstImmediate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, window := ordinaryCoalesceContext(t.Context())
		defer window.Close()
		start := time.Now()
		model := &mockChat{responses: []mockResponse{{chunks: []types.StreamResponse{
			{ResponseType: types.ResponseTypeAnswer, Content: " \n"},
			{ResponseType: types.ResponseTypeAnswer, Content: "first"},
			{ResponseType: types.ResponseTypeAnswer, Done: true, FinishReason: "stop"},
		}}}}
		e := newTestEngine(t, model)
		calls := 0
		e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
			calls++
			require.Equal(t, "first", evt.Data.(event.AgentFinalAnswerData).Content)
			require.Equal(t, start, time.Now(), "leading whitespace must not add the coalescing hold")
			return nil
		})
		_, err := e.streamThinkingToEventBus(ctx, emptyMessages(), nil, 0, "s")
		require.NoError(t, err)
		require.Equal(t, 1, calls)
	})
}

func TestOrdinaryAnswerCoalesceSegmentOrderAndUTF8(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		large := strings.Repeat("字", 1000)
		frames := []types.StreamResponse{
			{ResponseType: types.ResponseTypeAnswer, Content: "first"},
			{ResponseType: types.ResponseTypeAnswer, Content: "before"},
			{ResponseType: types.ResponseTypeThinking, Content: "thought"},
			{ResponseType: types.ResponseTypeAnswer, Content: "after"},
			{ResponseType: types.ResponseTypeToolCall, Data: map[string]any{
				"tool_call_id": "tool", "tool_name": "read_document",
			}},
			{ResponseType: types.ResponseTypeAnswer, Content: large},
			{ResponseType: types.ResponseTypeAnswer, Done: true, FinishReason: "stop"},
		}
		e := newTestEngine(t, &mockChat{responses: []mockResponse{{chunks: frames}}})
		ctx, window := ordinaryCoalesceContext(t.Context())
		defer window.Close()
		var body strings.Builder
		var order []string
		var publications []string
		var answerID string
		lastAnswer := false
		e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
			data := evt.Data.(event.AgentFinalAnswerData)
			require.LessOrEqual(t, len(data.Content), 2048)
			require.True(t, utf8.ValidString(data.Content))
			if answerID == "" {
				answerID = evt.ID
			}
			require.Equal(t, answerID, evt.ID)
			publications = append(publications, data.Content)
			body.WriteString(data.Content)
			// A decoder-held res:// prefix can split a source's prose into
			// several writes. Compare complete body segments between displays,
			// while keeping every actual publication's bounds checked above.
			if lastAnswer {
				order[len(order)-1] += data.Content
			} else {
				order = append(order, data.Content)
			}
			lastAnswer = true
			return nil
		})
		e.eventBus.On(event.EventAgentThought, func(_ context.Context, evt event.Event) error {
			if evt.Data.(event.AgentThoughtData).Content != "" {
				order = append(order, "thought")
				lastAnswer = false
			}
			return nil
		})
		e.eventBus.On(event.EventAgentToolCall, func(context.Context, event.Event) error {
			order = append(order, "tool")
			lastAnswer = false
			return nil
		})
		response, err := e.streamThinkingToEventBus(ctx, emptyMessages(), nil, 0, "s")
		require.NoError(t, err)
		require.Equal(t, "firstbeforeafter"+large, body.String())
		require.Equal(t, body.String(), response.Content)
		require.Equal(t, answerID, response.AnswerEventID)
		require.GreaterOrEqual(t, len(publications), 2)
		require.Equal(t, []string{"first", "before"}, publications[:2])
		require.Equal(t, []string{"firstbefore", "thought", "after", "tool", large}, order)
	})
}

func TestOrdinaryAnswerCoalesceReauthorizesBufferedBody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root, scope, _, members, _, _, _, _ := answerRefsScopedFixture(t)
		parent, cancel := context.WithCancel(root)
		defer cancel()
		ctx, window := ordinaryCoalesceContext(parent)
		defer window.Close()
		model := &synthesisTimerChat{mockChat: &mockChat{}, stream: make(chan types.StreamResponse)}
		e := newTestEngine(t, model)
		var body strings.Builder
		attempts, writes := 0, 0
		e.eventBus.On(event.EventAgentFinalAnswer, func(phase context.Context, evt event.Event) error {
			attempts++
			work, stop := event.PublicationContext(phase, root)
			defer stop()
			if err := scope.ValidateOutput(work); err != nil {
				return err
			}
			return event.CommitPublication(work, func() error {
				writes++
				body.WriteString(evt.Data.(event.AgentFinalAnswerData).Content)
				return nil
			})
		})
		result := make(chan error, 1)
		go func() {
			_, err := e.streamThinkingToEventBus(ctx, emptyMessages(), nil, 0, "s")
			result <- err
		}()
		model.stream <- types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Content: "authorized"}
		model.stream <- types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Content: "revoked tail"}
		synctest.Wait()
		require.Equal(t, "authorized", body.String())
		delete(members, 2) // The real strict scope must observe live revocation at the timer publication.
		time.Sleep(81 * time.Millisecond)
		err := <-result
		require.ErrorIs(t, err, access.ErrForbidden)
		require.Equal(t, 2, attempts)
		require.Equal(t, 1, writes)
		require.Equal(t, "authorized", body.String())
		time.Sleep(time.Second)
		require.Equal(t, 2, attempts, "rejected buffered text must never be replayed")
	})
}
