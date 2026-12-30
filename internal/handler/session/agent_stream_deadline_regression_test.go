package session

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type publicationReadGate struct {
	*streamProofMessages
	once    sync.Once
	entered chan context.Context
	release chan struct{}
}

func (g *publicationReadGate) GetMessageStreamAuth(
	ctx context.Context, session, message string,
) (*types.Message, error) {
	g.once.Do(func() {
		g.entered <- ctx
		select {
		case <-ctx.Done():
		case <-g.release:
		}
	})
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return g.streamProofMessages.GetMessageStreamAuth(ctx, session, message)
}

// This control exercises the proposed context-only replacement without
// changing production code. It preserves fail-closed assertions and records
// why simply substituting the child context also changes the parent outcome.
func TestScopedStreamPhaseDeadlineContextReplacementKeepsFailureSealed(t *testing.T) {
	h, root, stream, messages, base, _, _ := scopedStreamFixture(t)
	parent, cancelParent := context.WithCancel(root)
	defer cancelParent()
	stream.cancel = cancelParent
	phase, cancelPhase := context.WithTimeout(parent, 100*time.Millisecond)
	defer cancelPhase()
	entered := make(chan struct{})
	stream.setKnowledgeEvidenceProvider(func(ctx context.Context) (types.References, error) {
		close(entered)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	wrapped := &scopedProofStreamManager{StreamManager: base, handler: h, stream: stream, tenant: 1}
	bus := event.NewEventBus()
	// Deliberately give the real handler the child rather than the parent.
	// This is a fixture control, not a production context propagation patch.
	handler := NewAgentStreamHandler(phase, "s", "m", "r", 1, time.Time{}, stream.assistantMessage,
		wrapped, bus, nil, nil, nil)
	bus.On(event.EventAgentFinalAnswer, handler.handleFinalAnswer)
	finished := make(chan error, 1)
	go func() {
		finished <- bus.Emit(phase, event.Event{
			ID: "context-control", Type: event.EventAgentFinalAnswer,
			SessionID: "s", Data: event.AgentFinalAnswerData{Content: "must remain uncommitted"},
		})
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("evidence provider was not reached")
	}
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("child-context control did not settle")
	}
	require.True(t, stream.proofSealed)
	require.Equal(t, 1, messages.clears)
	require.NotNil(t, stream.getFailureTerminal())
	for _, frame := range base.events {
		require.NotEqual(t, types.ResponseTypeAnswer, frame.Type)
		require.NotEqual(t, types.ResponseTypeComplete, frame.Type)
	}
	t.Logf("child_deadline=%v parent_error=%v terminal_code=%s proof_sealed=%v",
		phase.Err(), parent.Err(), stream.getFailureTerminal().Code, stream.proofSealed)
}

func TestScopedStreamPhaseDeadlineBoundsSynchronousAnswerPublication(t *testing.T) {
	h, root, stream, messages, base, _, refs := scopedStreamFixture(t)
	parent, cancelParent := context.WithCancel(root)
	defer cancelParent()
	stream.cancel = cancelParent
	stream.setKnowledgeEvidenceProvider(func(context.Context) (types.References, error) { return refs, nil })
	gate := &publicationReadGate{
		streamProofMessages: messages,
		entered:             make(chan context.Context, 1), release: make(chan struct{}),
	}
	h.messageService = gate
	wrapped := &scopedProofStreamManager{StreamManager: base, handler: h, stream: stream, tenant: 1}
	bus := event.NewEventBus()
	handler := NewAgentStreamHandler(parent, "s", "m", "r", 1, time.Time{}, stream.assistantMessage,
		wrapped, bus, nil, nil, nil)
	bus.On(event.EventAgentFinalAnswer, handler.handleFinalAnswer)
	phase, cancelPhase := context.WithTimeout(parent, 100*time.Millisecond)
	defer cancelPhase()
	finished := make(chan error, 1)
	go func() {
		finished <- bus.Emit(phase, event.Event{
			ID: "partial", Type: event.EventAgentFinalAnswer,
			SessionID: "s", Data: event.AgentFinalAnswerData{Content: "synthetic provisional body"},
		})
	}()
	var publication context.Context
	select {
	case publication = <-gate.entered:
	case <-time.After(5 * time.Second):
		close(gate.release)
		t.Fatal("synchronous publication did not enter the controlled read")
	}
	<-phase.Done()
	require.NoError(t, parent.Err(), "the authorization parent is deliberately still live")
	deadline, hasDeadline := publication.Deadline()
	wantDeadline, _ := phase.Deadline()
	publicationErr := publication.Err()
	stillBlocked := false
	select {
	case err := <-finished:
		finished <- err
	default:
		stillBlocked = true
	}
	t.Logf("phase_expired=%v parent_live=%v publication_deadline=%v publication_error=%v blocked=%v",
		phase.Err() != nil, parent.Err() == nil, hasDeadline, publicationErr, stillBlocked)
	// Release our own gate even on the known-bad implementation. A regression
	// must produce assertions, never strand a request or a test goroutine.
	close(gate.release)
	var emitErr error
	select {
	case emitErr = <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("publication did not settle after the controlled read was released")
	}
	assert.True(t, hasDeadline, "source publication must retain the admitted child deadline")
	if hasDeadline {
		assert.Equal(t, wantDeadline, deadline)
	}
	assert.ErrorIs(t, publicationErr, context.DeadlineExceeded)
	assert.ErrorIs(t, emitErr, context.DeadlineExceeded, "deadline errors must reach the synchronous emitter")
	for _, frame := range base.events {
		assert.NotEqual(t, types.ResponseTypeAnswer, frame.Type, "expired child must not publish a late answer")
		assert.NotEqual(t, types.ResponseTypeComplete, frame.Type, "expired child must not publish success")
	}
}

func TestScopedStreamSynchronousPublicationParentAndAuthorityControls(t *testing.T) {
	for _, mode := range []string{"normal", "parent_cancel", "revocation"} {
		t.Run(mode, func(t *testing.T) {
			h, root, stream, messages, base, user, refs := scopedStreamFixture(t)
			parent, cancelParent := context.WithCancel(root)
			defer cancelParent()
			stream.cancel = cancelParent
			stream.setKnowledgeEvidenceProvider(func(context.Context) (types.References, error) { return refs, nil })
			gate := &publicationReadGate{
				streamProofMessages: messages,
				entered:             make(chan context.Context, 1), release: make(chan struct{}),
			}
			h.messageService = gate
			wrapped := &scopedProofStreamManager{StreamManager: base, handler: h, stream: stream, tenant: 1}
			bus := event.NewEventBus()
			handler := NewAgentStreamHandler(parent, "s", "m", "r", 1, time.Time{}, stream.assistantMessage,
				wrapped, bus, nil, nil, nil)
			bus.On(event.EventAgentFinalAnswer, handler.handleFinalAnswer)
			phase, cancelPhase := context.WithTimeout(parent, 5*time.Second)
			defer cancelPhase()
			finished := make(chan error, 1)
			go func() {
				finished <- bus.Emit(phase, event.Event{
					ID: "control", Type: event.EventAgentFinalAnswer,
					SessionID: "s", Data: event.AgentFinalAnswerData{Content: "synthetic control body"},
				})
			}()
			select {
			case <-gate.entered:
			case <-time.After(5 * time.Second):
				close(gate.release)
				t.Fatal("control publication did not reach read gate")
			}
			if mode == "parent_cancel" {
				cancelParent()
			}
			if mode == "revocation" {
				user.IsActive = false
			}
			close(gate.release)
			select {
			case <-finished:
			case <-time.After(5 * time.Second):
				t.Fatal("control publication did not settle")
			}
			if mode == "normal" {
				require.Len(t, base.events, 1)
				require.Equal(t, types.ResponseTypeAnswer, base.events[0].Type)
				require.False(t, stream.proofSealed)
				return
			}
			for _, frame := range base.events {
				require.NotEqual(t, types.ResponseTypeAnswer, frame.Type)
				require.NotEqual(t, types.ResponseTypeComplete, frame.Type)
			}
			if mode == "revocation" {
				require.True(t, stream.proofSealed)
				require.Equal(t, "access_denied", stream.getFailureTerminal().Code)
				require.Equal(t, 1, messages.clears)
			}
		})
	}
}
