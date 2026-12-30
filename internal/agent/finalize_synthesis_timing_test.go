package agent

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

type synthesisTimingLog struct {
	mu      sync.Mutex
	entries []*logrus.Entry
}

func (*synthesisTimingLog) Levels() []logrus.Level { return logrus.AllLevels }
func (h *synthesisTimingLog) Fire(entry *logrus.Entry) error {
	if !strings.Contains(entry.Message, "action=synthesis_timing ") {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	snapshot := *entry
	snapshot.Data = logrus.Fields{}
	for k, v := range entry.Data {
		snapshot.Data[k] = v
	}
	h.entries = append(h.entries, &snapshot)
	return nil
}

func captureSynthesisTiming(t *testing.T) *synthesisTimingLog {
	t.Helper()
	h := &synthesisTimingLog{}
	app := logger.GetLogger(context.Background()).Logger
	oldHooks, oldLevel := app.Hooks, app.GetLevel()
	// Do not mutate the saved hook slices when appending our local observer.
	hooks := make(logrus.LevelHooks)
	for level, list := range oldHooks {
		hooks[level] = append([]logrus.Hook(nil), list...)
	}
	app.ReplaceHooks(hooks)
	app.AddHook(h)
	app.SetLevel(logrus.InfoLevel)
	t.Cleanup(func() { app.ReplaceHooks(oldHooks); app.SetLevel(oldLevel) })
	return h
}

func (h *synthesisTimingLog) snapshot() []*logrus.Entry {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]*logrus.Entry(nil), h.entries...)
}

func synthesisTimingField(t *testing.T, entry *logrus.Entry, field, want string) {
	t.Helper()
	for _, word := range strings.Fields(entry.Message) {
		if strings.HasPrefix(word, field+"=") {
			require.Equal(t, field+"="+want, word)
			return
		}
	}
	t.Fatalf("missing fixed field %s", field)
}

func TestFinalSynthesisTimingSummaryFailurePrivacyAndOrdinary(t *testing.T) {
	for _, kind := range []string{"success", "publication_denied", "canceled", "no_space", "start_failed", "ordinary"} {
		t.Run(kind, func(t *testing.T) {
			logs := captureSynthesisTiming(t)
			e, model := finalInputFixture(t)
			ctx := logger.WithFields(t.Context(), logrus.Fields{
				"request_id": "PRIVATE_REQUEST", "private_field": "PRIVATE_FIELD",
			})
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			denied := errors.New("PRIVATE_PUBLICATION_ERROR")
			if kind == "publication_denied" {
				e.eventBus.On(event.EventAgentFinalAnswer, func(context.Context, event.Event) error { return denied })
			}
			if kind == "canceled" {
				cancel()
			}
			if kind == "no_space" {
				e.config.MaxContextTokens = 1
			}
			if kind == "start_failed" {
				model.responses = nil
			}
			state := &types.AgentState{}
			if kind == "ordinary" {
				_, err := e.streamLLMToEventBus(ctx, emptyMessages(), nil, nil)
				require.NoError(t, err)
				require.Empty(t, logs.snapshot(), "ordinary calls must not create a synthesis summary")
				return
			}
			err := e.streamFinalAnswerToEventBus(ctx, "PRIVATE_QUERY", state, "PRIVATE_SESSION", emptyMessages())
			if kind == "success" {
				require.NoError(t, err)
				require.True(t, state.IsComplete)
			} else {
				require.Error(t, err)
				require.False(t, state.IsComplete)
				require.Empty(t, state.FinalAnswer)
				if kind == "publication_denied" {
					require.ErrorIs(t, err, denied)
				}
				if kind == "canceled" {
					require.ErrorIs(t, err, context.Canceled)
				}
			}
			entries := logs.snapshot()
			require.Len(t, entries, 1, "success and every early exit emit exactly one summary")
			entry := entries[0]
			for _, secret := range []string{
				"PRIVATE_REQUEST", "PRIVATE_FIELD", "PRIVATE_QUERY", "PRIVATE_SESSION", "PRIVATE_PUBLICATION_ERROR",
				"verified final evidence",
			} {
				require.NotContains(t, entry.Message, secret)
			}
			require.NotContains(t, entry.Data, "request_id")
			require.NotContains(t, entry.Data, "private_field")
			failed := "true"
			if kind == "success" {
				failed = "false"
			}
			synthesisTimingField(t, entry, "failed", failed)
			synthesisTimingField(t, entry, "guard_validate_frame_started", "0")
			calls := "1"
			if kind == "canceled" || kind == "no_space" {
				calls = "0"
				require.Zero(t, model.logicalCalls)
			}
			synthesisTimingField(t, entry, "chat_stream_finished", calls)
			if kind == "publication_denied" {
				synthesisTimingField(t, entry, "publication_failed", "1")
			}
			if kind == "start_failed" {
				synthesisTimingField(t, entry, "chat_stream_failed", "1")
			}
		})
	}
}

func TestFinalSynthesisTimingSynchronousPublicationGate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := captureSynthesisTiming(t)
		e, _ := finalInputFixture(t)
		entered, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		e.eventBus.On(event.EventAgentFinalAnswer, func(context.Context, event.Event) error {
			once.Do(func() { close(entered); <-release })
			return nil
		})
		state := &types.AgentState{}
		done := make(chan error, 1)
		go func() {
			done <- e.streamFinalAnswerToEventBus(t.Context(), "synthetic", state, "s", emptyMessages())
		}()
		<-entered
		synctest.Wait()
		require.Empty(t, logs.snapshot(), "summary must not precede the synchronous publication result")
		time.Sleep(13 * time.Millisecond)
		close(release)
		require.NoError(t, <-done)
		entries := logs.snapshot()
		require.Len(t, entries, 1)
		synthesisTimingField(t, entries[0], "publication_total_ns", "13000000")
		synthesisTimingField(t, entries[0], "publication_max_ns", "13000000")
		synthesisTimingField(t, entries[0], "publication_finished", "2") // Body plus committed Done.
		synthesisTimingField(t, entries[0], "chat_stream_finished", "1")
		synthesisTimingField(t, entries[0], "answer_complete", "true")
	})
}

func TestFinalSynthesisTimingSeparateAttempts(t *testing.T) {
	logs := captureSynthesisTiming(t)
	e, model := finalInputFixture(t)
	model.responses = append(model.responses, model.responses[0])
	for range 2 {
		require.NoError(t, e.streamFinalAnswerToEventBus(
			t.Context(), "synthetic", &types.AgentState{}, "s", emptyMessages()))
	}
	entries := logs.snapshot()
	require.Len(t, entries, 2)
	for _, entry := range entries {
		synthesisTimingField(t, entry, "chat_stream_finished", "1")
		synthesisTimingField(t, entry, "publication_finished", "2")
	}
}

func TestFinalSynthesisTimingAdmittedRetrievalContext(t *testing.T) {
	logs := captureSynthesisTiming(t)
	e, model := finalInputFixture(t)
	state := &types.AgentState{}
	parent := t.Context()
	turn := &turnExecution{parent: parent, state: state, retrieval: &retrievalProgress{started: time.Now()}}
	ctx := context.WithValue(parent, turnExecutionKey{}, turn)
	require.NoError(t, e.streamFinalAnswerToEventBus(ctx, "synthetic", state, "s", emptyMessages()))
	entries := logs.snapshot()
	require.Len(t, entries, 1)
	synthesisTimingField(t, entries[0], "chat_stream_finished", "1")
	synthesisTimingField(t, entries[0], "publication_finished", "2")
	synthesisTimingField(t, entries[0], "answer_complete", "true")
	require.Equal(t, 1, model.logicalCalls)
	require.Same(t, parent, turn.parent, "observation never replaces the authorization root")
}
