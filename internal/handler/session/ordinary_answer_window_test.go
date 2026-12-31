package session

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/answerwindow"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/stream"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

func TestOrdinaryAnswerWindowRealPublicationSeal(t *testing.T) {
	for _, mode := range []string{"continue", "revoke", "late_old_timestamp"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, root, s, messages, base, user, refs := scopedStreamFixture(t)
				s.setKnowledgeEvidenceProvider(func(context.Context) (types.References, error) { return refs, nil })
				manager := &scopedProofStreamManager{StreamManager: base, handler: h, stream: s, tenant: 1}
				queue := stream.NewMemoryStreamManager()
				sink := newSteerSink(root, "s", "r", s.assistantMessage, nil, queue)
				start := time.Now()
				phase, window := answerwindow.New(root, root, start.Add(180*time.Second),
					start.Add(240*time.Second), 60*time.Second, true, func(ctx context.Context) (bool, error) {
						return sink.HasPendingSteer(ctx, "s", "m")
					})
				defer window.Close()
				appendBody := func(text string) error {
					frame, stop := event.PublicationContext(phase, root)
					defer stop()
					return manager.AppendEvent(frame, "s", "m", interfaces.StreamEvent{
						ID: "same-answer", Type: types.ResponseTypeAnswer, Content: text,
					})
				}
				time.Sleep(160 * time.Second)
				require.NoError(t, appendBody("first authorized body"))
				require.NoError(t, window.AuthorizedBody(time.Now()))
				time.Sleep(25 * time.Second)
				if mode == "revoke" {
					user.IsActive = false
				}
				if mode == "late_old_timestamp" {
					queued := steerEventWithDelivery("old", "new instruction", steerDeliveryInject)
					queued.Timestamp = time.Unix(1, 0)
					require.NoError(t, queue.AppendSteerEvents(root, "s", "m", []interfaces.StreamEvent{queued}))
				}
				time.Sleep(5 * time.Second)
				err := appendBody("continued authorized body")
				if mode == "continue" {
					require.NoError(t, err)
					require.False(t, s.proofSealed)
					require.True(t, messages.row.ExecutionContext.KnowledgeEvidenceVerified)
					require.Equal(t, refs, messages.row.ExecutionContext.KnowledgeEvidence)
					require.Len(t, base.events, 2)
					return
				}
				require.Error(t, err)
				require.True(t, s.proofSealed, "the real producer gate, not a synthetic callback, seals failure")
				require.Positive(t, messages.clears)
				require.False(t, messages.row.ExecutionContext.KnowledgeEvidenceVerified)
				require.Empty(t, messages.row.ExecutionContext.KnowledgeEvidence)
				require.Error(t, appendBody("forbidden tail"))
				errorTerminals := 0
				for _, frame := range base.events {
					require.NotContains(t, frame.Content, "continued authorized body")
					require.NotContains(t, frame.Content, "forbidden tail")
					require.NotEqual(t, types.ResponseTypeReferences, frame.Type)
					if frame.Done {
						errorTerminals++
						require.Equal(t, types.ResponseTypeError, frame.Type,
							"Done belongs only to the failure terminal")
					}
				}
				require.Equal(t, 1, errorTerminals)
				require.NotNil(t, s.getFailureTerminal())
				require.Equal(t, types.MessageExecutionTerminalStateFailed, s.getFailureTerminal().State)
				require.Empty(t, sink.InjectedIDs())
				require.Zero(t, sink.DrainedOffset())
			})
		})
	}
}
