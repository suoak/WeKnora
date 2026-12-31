package session

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/synthesistiming"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

type ordinaryReportsQA struct{ *pendingLifecycleSession }

func (s ordinaryReportsQA) AgentQA(ctx context.Context, req *types.QARequest, bus *event.EventBus) error {
	s.calls.Add(1)
	// The engine's report call is independently exercised by the actual loop
	// regression. Here the real QA teardown must own delivery after storage.
	synthesistiming.RecordOrdinaryReport(ctx, map[string]interface{}{
		"answer_complete": true, "timing_version": 1,
	})
	if err := bus.Emit(ctx, event.Event{
		Type: event.EventAgentFinalAnswer,
		Data: event.AgentFinalAnswerData{Content: "persisted before diagnostics", Done: true},
	}); err != nil {
		return err
	}
	return bus.Emit(ctx, event.Event{
		Type: event.EventAgentComplete,
		Data: event.AgentCompleteData{
			MessageID: req.AssistantMessageID, FinalAnswer: "persisted before diagnostics",
		},
	})
}

type ordinaryPersistenceLog struct{ observe func() }

func (*ordinaryPersistenceLog) Levels() []logrus.Level { return logrus.AllLevels }
func (h *ordinaryPersistenceLog) Fire(entry *logrus.Entry) error {
	if strings.Contains(entry.Message, "action=ordinary_window_timing ") {
		h.observe()
	}
	return nil
}

func TestOrdinarySummaryBlockedSinkCannotDelayRealQAPersistence(t *testing.T) {
	h, root, previous, source, store, queue, session := pendingLifecycleFixture(t, "ordinary_summary")
	seedPendingChain(root, t, previous, source, store, queue, "",
		steerEventWithDelivery("first", "save before log", steerDeliveryInject))
	follow := h.finishAgentQATurn(root, previous, source)
	require.NotNil(t, follow)
	defer follow.pendingHandoffCancel()
	h.sessionService = ordinaryReportsQA{session}
	entered, release, exited := make(chan bool, 1), make(chan struct{}), make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	app := logger.GetLogger(context.Background()).Logger
	oldHooks, oldLevel := app.Hooks, app.GetLevel()
	hooks := make(logrus.LevelHooks)
	for level, list := range oldHooks {
		hooks[level] = append([]logrus.Hook(nil), list...)
	}
	app.ReplaceHooks(hooks)
	app.AddHook(&ordinaryPersistenceLog{observe: func() {
		row, err := store.GetMessage(root, "s", follow.assistantMessage.ID)
		entered <- err == nil && row != nil && row.IsCompleted && row.Content == "persisted before diagnostics"
		<-release
		close(exited)
	}})
	app.SetLevel(logrus.InfoLevel)
	t.Cleanup(func() { app.ReplaceHooks(oldHooks); app.SetLevel(oldLevel) })
	h.startSteerFollowUp(root, follow)
	select {
	case saved := <-entered:
		require.True(t, saved, "SQL-shaped store confirmation must precede diagnostic delivery")
	case <-time.After(5 * time.Second):
		t.Fatal("ordinary summary did not reach its detached sink")
	}
	require.EqualValues(t, 1, session.calls.Load())
	// No test cancellation releases the turn. The real follow-up owner exits
	// while the diagnostic hook remains blocked on its separate process worker.
	waitForPendingExitSignal(t, follow.ctx.Done(), "real QA teardown before diagnostic completion")
	once.Do(func() { close(release) })
	<-exited
	row, err := store.GetMessage(root, "s", follow.assistantMessage.ID)
	require.NoError(t, err)
	require.Equal(t, "persisted before diagnostics", row.Content)
	require.Nil(t, row.ExecutionContext.ExecutionTerminal)
}
