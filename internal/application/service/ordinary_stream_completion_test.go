package service

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/answerwindow"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type ordinaryCompletionProvider struct {
	synthesisGuardProvider
	next     chan struct{}
	finished chan struct{}
	ctx      context.Context
}

func (p *ordinaryCompletionProvider) ChatStream(ctx context.Context, _ []chat.Message,
	_ *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	p.ctx = ctx
	if p.open != nil {
		p.open()
	}
	out := make(chan types.StreamResponse)
	go func() {
		defer close(p.finished)
		defer close(out)
		for i, frame := range p.frames {
			if i != 0 && p.next != nil {
				select {
				case <-p.next:
				case <-ctx.Done():
					return
				}
			}
			select {
			case out <- frame:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out, nil
}

func TestOrdinaryGuardProducerCloseDoesNotCancelInflightProof(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root, _, reads := synthesisGuardScope(t)
		start := time.Now()
		phase, window := answerwindow.New(root, root, start.Add(180*time.Second),
			start.Add(240*time.Second), 60*time.Second, true,
			func(context.Context) (bool, error) { return false, nil })
		defer window.Close()
		entered, release := make(chan struct{}), make(chan struct{})
		provider := &ordinaryCompletionProvider{
			finished: make(chan struct{}),
			synthesisGuardProvider: synthesisGuardProvider{frames: []types.StreamResponse{{
				ResponseType: types.ResponseTypeAnswer, Content: "complete body", Done: true,
				FinishReason: "stop", Usage: &types.TokenUsage{TotalTokens: 11},
			}}},
		}
		// Entry runs first. The provider then installs a hook for the first
		// frame's actual ValidateOutput, after the raw frame has been received.
		provider.frames[0].Content = "complete body"
		provider.synthesisGuardProvider.open = nil
		guard := &webKnowledgeGuardedChat{inner: provider}
		provider.open = func() {
			reads.mu.Lock()
			reads.docHook = func() { close(entered); <-release }
			reads.mu.Unlock()
		}
		out, err := guard.ChatStream(phase, nil, nil)
		require.NoError(t, err)
		<-entered
		<-provider.finished
		require.NoError(t, phase.Err())
		require.NoError(t, provider.ctx.Err(), "raw completion has not canceled the guard's ongoing proof")
		close(release)
		var frames []types.StreamResponse
		for frame := range out {
			frames = append(frames, frame)
		}
		synctest.Wait()
		require.Equal(t, provider.frames, frames, "terminal and billed usage survive producer completion")
		require.ErrorIs(t, provider.ctx.Err(), context.Canceled, "the guard releases its own child after draining")
		require.NoError(t, phase.Err(), "downstream publication's parent remains live")
	})
}

func TestOrdinaryGuardDenialCancelsConcurrentPublicationProof(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root, scope, reads := synthesisGuardScope(t)
		start := time.Now()
		phase, window := answerwindow.New(root, root, start.Add(180*time.Second),
			start.Add(240*time.Second), 60*time.Second, true,
			func(context.Context) (bool, error) { return false, nil })
		defer window.Close()
		provider := &ordinaryCompletionProvider{
			next: make(chan struct{}), finished: make(chan struct{}),
			synthesisGuardProvider: synthesisGuardProvider{frames: []types.StreamResponse{
				{ResponseType: types.ResponseTypeAnswer, Content: "first"},
				{ResponseType: types.ResponseTypeAnswer, Content: "withheld"},
			}},
		}
		out, err := (&webKnowledgeGuardedChat{inner: provider}).ChatStream(phase, nil, nil)
		require.NoError(t, err)
		require.Equal(t, "first", (<-out).Content)
		entered := make(chan struct{})
		reads.mu.Lock()
		reads.docHook = func() { close(entered); <-phase.Done() }
		reads.mu.Unlock()
		publication := make(chan error, 1)
		go func() { publication <- scope.ValidateOutput(phase) }()
		<-entered
		reads.mu.Lock()
		reads.revoked = true
		reads.mu.Unlock()
		close(provider.next)
		<-phase.Done()
		require.ErrorIs(t, context.Cause(phase), access.ErrForbidden, "a real guard denial is the first cancel cause")
		require.NoError(t, root.Err())
		require.ErrorIs(t, <-publication, access.ErrForbidden)
		for frame := range out {
			require.Equal(t, types.ResponseTypeError, frame.ResponseType)
		}
		<-provider.finished
		synctest.Wait()
	})
}
