package session

import (
	"context"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type rejectingPublicationStream struct {
	capturingStreamManager
}

func (*rejectingPublicationStream) AppendEvent(context.Context, string, string, interfaces.StreamEvent) error {
	return access.ErrForbidden
}

func TestPublicationCallbacksPropagateFailureWithoutCommittingReferences(t *testing.T) {
	for _, kind := range []string{"thought", "references", "answer"} {
		for _, mode := range []string{"expired", "denied"} {
			t.Run(kind+"/"+mode, func(t *testing.T) {
				parent := context.Background()
				ctx := parent
				base := &capturingStreamManager{}
				var manager interfaces.StreamManager = base
				if mode == "expired" {
					var cancel context.CancelFunc
					ctx, cancel = context.WithDeadline(parent, time.Now().Add(-time.Second))
					defer cancel()
				} else {
					manager = &rejectingPublicationStream{}
				}
				message := &types.Message{}
				h := NewAgentStreamHandler(parent, "s", "m", "r", 1, time.Time{}, message,
					manager, nil, nil, nil, nil)
				var err error
				switch kind {
				case "thought":
					err = h.handleThought(ctx, event.Event{
						ID: "thought", Data: event.AgentThoughtData{Content: "draft"},
					})
				case "references":
					err = h.handleReferences(ctx, event.Event{ID: "refs", Data: event.AgentReferencesData{
						References: []*types.SearchResult{{ID: "synthetic-chunk"}},
					}})
				case "answer":
					err = h.handleFinalAnswer(ctx, event.Event{
						ID: "answer", Data: event.AgentFinalAnswerData{Content: "draft"},
					})
				}
				if mode == "expired" {
					require.True(t, event.IsUncommittedPhaseDeadline(err))
				} else {
					require.ErrorIs(t, err, access.ErrForbidden)
				}
				require.Empty(t, base.events)
				require.Empty(t, h.knowledgeRefs)
				require.Empty(t, message.KnowledgeReferences)
				require.Empty(t, h.finalAnswer)
			})
		}
	}
}

func TestPublicationThoughtBeforeProviderBindingRemainsWithheld(t *testing.T) {
	h, ctx, stream, _, base, _, _ := scopedStreamFixture(t)
	wrapped := &scopedProofStreamManager{StreamManager: base, handler: h, stream: stream, tenant: 1}
	handler := NewAgentStreamHandler(ctx, "s", "m", "r", 1, time.Time{}, stream.assistantMessage,
		wrapped, nil, nil, nil, nil)
	err := handler.handleThought(ctx, event.Event{
		ID: "pre-retrieval", Data: event.AgentThoughtData{Content: "synthetic progress"},
	})
	require.NoError(t, err)
	require.Empty(t, base.events)
	require.False(t, stream.proofSealed)
}
