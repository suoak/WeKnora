package session

import (
	"context"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestScopedStreamServerParentCheckpointKeepsDeadlineCause(t *testing.T) {
	h, root, stream, messages, base, _, _ := scopedStreamFixture(t)
	parent, cancel := context.WithTimeout(root, 100*time.Millisecond)
	defer cancel()
	stream.cancel = cancel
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
