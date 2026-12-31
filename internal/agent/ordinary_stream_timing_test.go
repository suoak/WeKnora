package agent

import (
	"context"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/answerwindow"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

type ordinaryTimingLog struct {
	mu        sync.Mutex
	entries   []*logrus.Entry
	syntheses int
	onLog     func()
}

func (*ordinaryTimingLog) Levels() []logrus.Level { return logrus.AllLevels }
func (h *ordinaryTimingLog) Fire(entry *logrus.Entry) error {
	if strings.Contains(entry.Message, "action=synthesis_timing ") {
		h.mu.Lock()
		h.syntheses++
		h.mu.Unlock()
	}
	if !strings.Contains(entry.Message, "action=ordinary_window_timing ") {
		return nil
	}
	if h.onLog != nil {
		h.onLog()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	copyEntry := *entry
	copyEntry.Data = logrus.Fields{}
	for key, value := range entry.Data {
		copyEntry.Data[key] = value
	}
	h.entries = append(h.entries, &copyEntry)
	return nil
}

func TestOrdinaryWindowTimingReportsOneSummaryWithoutSynthesis(t *testing.T) {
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
	synctest.Test(t, func(t *testing.T) { runOrdinaryAnswerWindow(t, "continuous") })
	logs.mu.Lock()
	defer logs.mu.Unlock()
	require.Len(t, logs.entries, 1, "only the evidence-qualified ordinary stream owns this summary")
	require.Zero(t, logs.syntheses, "the ordinary stream must not emit a forced-synthesis summary")
	entry := logs.entries[0]
	for _, field := range []string{
		"durations_overlap=true", `answer_window_context_cause="none"`, "chat_stream_finished=1",
	} {
		require.Contains(t, entry.Message, field, "inspect PipelineLog encoding before output formatting")
	}
	for _, forbidden := range []string{
		"Verified", "chunk-a", "doc-a", "kb-a", "session_id=", "request_id=", "user_id=",
	} {
		require.NotContains(t, entry.Message, forbidden)
	}
	for _, field := range []string{"request_id", "user_id", "session_id", "content"} {
		require.NotContains(t, entry.Data, field)
	}
}

func TestOrdinaryWindowTimingRunsAfterControlTeardown(t *testing.T) {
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
		var window *answerwindow.Window
		closedBeforeLog := false
		logs.onLog = func() {
			if window != nil {
				closedBeforeLog = window.DiagnosticFields(time.Now())["answer_window_close_observed"] == true
			}
			// A synchronous log sink may block. It must not own timer teardown
			// or decide whether this stream consumed the synthesis opportunity.
			time.Sleep(time.Second)
		}
		runOrdinaryAnswerWindow(t, "continuous", func(e *AgentEngine) {
			e.eventBus.On(event.EventAgentFinalAnswer, func(ctx context.Context, _ event.Event) error {
				if candidate := answerwindow.FromContext(ctx); candidate != nil {
					window = candidate
				}
				return nil
			})
		})
		require.True(t, closedBeforeLog)
	})
}
