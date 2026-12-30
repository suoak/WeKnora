package session

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

func TestScopedStreamEarlyParentDeadlinePreservesCommittedReplay(t *testing.T) {
	h, root, stream, messages, base, user, refs := scopedStreamFixture(t)
	messages.row.IsCompleted = true
	messages.row.Content = "committed answer"
	messages.row.ExecutionContext.KnowledgeEvidenceVerified = true
	messages.row.ExecutionContext.KnowledgeEvidence = refs
	base.events = []interfaces.StreamEvent{
		{Type: types.ResponseTypeAnswer, Content: messages.row.Content},
		{Type: types.ResponseTypeComplete, Done: true},
	}
	parent, cancel := context.WithDeadline(root, time.Now().Add(-time.Second))
	defer cancel()
	manager := &scopedProofStreamManager{StreamManager: base, handler: h, stream: stream, tenant: 1}
	handler := NewAgentStreamHandler(parent, "s", "m", "r", 1, time.Time{}, stream.assistantMessage,
		manager, nil, nil, nil, nil)

	require.False(t, stream.proofFinished, "this producer has not observed the persisted completion")
	err := handler.handleFinalAnswer(parent, event.Event{
		ID: "late", Type: event.EventAgentFinalAnswer,
		Data: event.AgentFinalAnswerData{Content: "late private candidate"},
	})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Empty(t, handler.finalAnswer)
	require.Equal(t, "committed answer", messages.row.Content)
	require.True(t, messages.row.ExecutionContext.KnowledgeEvidenceVerified, "repository clear is a no-op on completed rows")

	replay := continueScopedFixture(root, t, h, "")
	require.Equal(t, http.StatusOK, replay.Code)
	require.Contains(t, replay.Body.String(), "committed answer")
	require.NotContains(t, replay.Body.String(), "late private candidate")
	require.NotContains(t, replay.Body.String(), `"response_type":"error"`)
	require.Len(t, base.events, 2)
	require.Zero(t, messages.clears)
	require.Nil(t, stream.getFailureTerminal())
	require.False(t, stream.proofSealed)

	user.IsActive = false
	replay = continueScopedFixture(root, t, h, "")
	require.Equal(t, http.StatusForbidden, replay.Code)
	require.NotContains(t, replay.Body.String(), "committed answer")
	require.NotContains(t, replay.Body.String(), "late private candidate")
}

// The controlled request clock expires only after the callback enters its gate.
// No wall-clock race is needed to reach the deadline checkpoint under test.
type publicationDeadlineGate struct {
	context.Context
	done     chan struct{}
	once     sync.Once
	deadline time.Time
}

func (c *publicationDeadlineGate) Deadline() (time.Time, bool) { return c.deadline, true }
func (c *publicationDeadlineGate) Done() <-chan struct{}       { return c.done }
func (c *publicationDeadlineGate) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return c.Context.Err()
	}
}
func (c *publicationDeadlineGate) expire() { c.once.Do(func() { close(c.done) }) }

func TestScopedStreamServerParentCheckpointKeepsDeadlineCause(t *testing.T) {
	h, root, stream, messages, base, _, _ := scopedStreamFixture(t)
	parent := &publicationDeadlineGate{Context: root, done: make(chan struct{}), deadline: time.Now().Add(time.Hour)}
	defer parent.expire()
	stream.cancel = parent.expire
	entered := make(chan struct{})
	stream.setKnowledgeEvidenceProvider(func(ctx context.Context) (types.References, error) {
		close(entered)
		<-ctx.Done()
		// This is an explicit trusted server checkpoint, not a DB error.
		return nil, event.CheckPublication(ctx)
	})
	manager := &scopedProofStreamManager{StreamManager: base, handler: h, stream: stream, tenant: 1}
	bus := event.NewEventBus()
	handler := NewAgentStreamHandler(parent, "s", "m", "r", 1, time.Time{}, stream.assistantMessage,
		manager, bus, nil, nil, nil)
	bus.On(event.EventAgentFinalAnswer, handler.handleFinalAnswer)
	finished := make(chan error, 1)
	go func() {
		finished <- bus.Emit(parent, event.Event{
			ID: "synthetic-pending", Type: event.EventAgentFinalAnswer,
			Data: event.AgentFinalAnswerData{Content: "synthetic candidate"},
		})
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("real synchronous callback did not reach the controlled gate")
	}
	parent.expire()
	var err error
	select {
	case err = <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("deadline callback did not settle")
	}
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NotErrorIs(t, err, access.ErrForbidden, "known server deadline is not evidence of a grant denial")
	require.True(t, stream.proofSealed)
	require.Equal(t, 1, messages.clears)
	terminal := stream.getFailureTerminal()
	require.NotNil(t, terminal)
	require.Equal(t, "deadline_exceeded", terminal.Code)
	require.Equal(t, "parent", terminal.DeadlineOrigin)
	require.Empty(t, handler.finalAnswer)
	for _, frame := range base.events {
		require.NotEqual(t, types.ResponseTypeAnswer, frame.Type)
		require.NotEqual(t, types.ResponseTypeComplete, frame.Type)
	}
}
