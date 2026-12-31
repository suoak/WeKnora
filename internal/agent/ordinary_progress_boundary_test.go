package agent

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/answerwindow"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

type ordinaryBoundaryFrame struct {
	at    time.Duration
	frame types.StreamResponse
}

type ordinaryBoundaryChat struct {
	started  time.Time
	frames   []ordinaryBoundaryFrame
	finished chan struct{}
	closedAt time.Time
	calls    int
}

func (*ordinaryBoundaryChat) GetModelName() string { return "ordinary-boundary-fixture" }
func (*ordinaryBoundaryChat) GetModelID() string   { return "ordinary-boundary-fixture" }
func (*ordinaryBoundaryChat) Chat(context.Context, []chat.Message, *chat.ChatOptions) (*types.ChatResponse, error) {
	panic("unexpected non-stream request")
}

func (m *ordinaryBoundaryChat) ChatStream(ctx context.Context, _ []chat.Message,
	_ *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	m.calls++
	out := make(chan types.StreamResponse)
	go func() {
		defer close(out)
		defer close(m.finished)
		defer func() { m.closedAt = time.Now() }()
		for _, row := range m.frames {
			select {
			case <-time.After(time.Until(m.started.Add(row.at))):
			case <-ctx.Done():
				return
			}
			select {
			case out <- row.frame:
			case <-ctx.Done():
				return
			}
		}
		<-ctx.Done()
	}()
	return out, nil
}

func TestOrdinaryMixedChunkCandidatePrecedesAssociatedThoughtWrites(t *testing.T) {
	for _, mode := range []string{"thought_frame", "thought_done", "slow_first"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				root := t.Context()
				start := time.Now()
				model := &ordinaryBoundaryChat{started: start, finished: make(chan struct{})}
				mixed := types.StreamResponse{
					ResponseType: types.ResponseTypeAnswer, Content: "<think>associated thought</think>known body",
				}
				model.frames = []ordinaryBoundaryFrame{
					{150 * time.Second, types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Content: "first body"}},
					{170 * time.Second, mixed},
				}
				limit := 230 * time.Second
				if mode == "slow_first" {
					model.frames = []ordinaryBoundaryFrame{{150 * time.Second, mixed}}
					limit = 210 * time.Second
				}
				e := newTestEngine(t, model)
				phase, window := answerwindow.New(root, root, start.Add(180*time.Second),
					start.Add(240*time.Second), 60*time.Second, true,
					func(context.Context) (bool, error) { return false, nil })
				defer window.Close()
				phase = event.CapturePublications(phase)
				blocked := 0
				var published []time.Duration
				e.eventBus.On(event.EventAgentThought, func(ctx context.Context, evt event.Event) error {
					data := evt.Data.(event.AgentThoughtData)
					if data.Content != "" && mode != "thought_done" || data.Done && mode == "thought_done" {
						blocked++
						time.Sleep(5 * time.Second)
					}
					return ctx.Err()
				})
				e.eventBus.On(event.EventAgentFinalAnswer, func(ctx context.Context, evt event.Event) error {
					data := evt.Data.(event.AgentFinalAnswerData)
					require.False(t, data.Done)
					frame, stop := event.PublicationContext(ctx, root)
					defer stop()
					return event.CommitPublication(frame, func() error {
						published = append(published, time.Since(start))
						return nil
					})
				})
				_, err := e.streamThinkingToEventBus(phase, emptyMessages(), nil, 0, "s")
				<-model.finished
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.Equal(t, 1, blocked, "the associated thought write must actually block")
				require.Equal(t, 1, model.calls)
				if mode == "slow_first" {
					require.Equal(t, []time.Duration{155 * time.Second}, published)
				} else {
					require.Equal(t, []time.Duration{150 * time.Second, 175 * time.Second}, published)
				}
				require.Equal(t, start.Add(limit), model.closedAt,
					"known body time precedes related thought/proof writes; acknowledgement must not renew it")
			})
		})
	}
}

func TestOrdinaryBlockedSummaryCannotChangeFollowingRound(t *testing.T) {
	logs := &ordinaryTimingLog{}
	app := logger.GetLogger(context.Background()).Logger
	oldHooks, oldLevel := app.Hooks, app.GetLevel()
	hooks := make(logrus.LevelHooks)
	for level, list := range oldHooks {
		hooks[level] = append([]logrus.Hook(nil), list...)
	}
	app.ReplaceHooks(hooks)
	app.AddHook(logs)
	app.SetLevel(logrus.InfoLevel)
	t.Cleanup(func() { app.ReplaceHooks(oldHooks); app.SetLevel(oldLevel) })
	synctest.Test(t, func(t *testing.T) {
		var model *ordinaryWindowChat
		var entered, returned time.Time
		var once sync.Once
		logs.onLog = func() {
			once.Do(func() {
				entered = time.Now()
				time.Sleep(20 * time.Second)
				returned = time.Now()
			})
		}
		// Reuse the unchanged contract, including successful required read,
		// third ordinary model request and zero forced-synthesis assertions.
		runOrdinaryAnswerWindow(t, "before_tool", func(e *AgentEngine) {
			model = e.chatModel.(*ordinaryWindowChat)
		})
		require.NotNil(t, model)
		cutoff := model.started.Add(180 * time.Second)
		require.True(t, entered.Before(cutoff))
		require.False(t, returned.Before(cutoff), "the real logger hook crosses the original cutoff")
		require.Equal(t, 3, model.calls)
		require.Zero(t, model.forced)
	})
}
