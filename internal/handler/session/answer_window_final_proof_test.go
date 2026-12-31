package session

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/answerwindow"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

func TestAnswerWindowQueueReadPrecedesFinalLiveProof(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, root, s, messages, base, user, refs := scopedStreamFixture(t)
		s.setKnowledgeEvidenceProvider(func(context.Context) (types.References, error) { return refs, nil })
		producer := &scopedProofStreamManager{StreamManager: base, handler: h, stream: s, tenant: 1}
		start := time.Now()
		armed, queueRead := false, false
		phase, w := answerwindow.New(root, root, start.Add(180*time.Second),
			start.Add(240*time.Second), 60*time.Second, true, func(context.Context) (bool, error) {
				if armed {
					queueRead = true
					user.IsActive = false // Revoked while the queue I/O completes.
				}
				return false, nil
			})
		defer w.Close()
		appendBody := func(content string) error {
			ctx, stop := event.PublicationContext(phase, root)
			defer stop()
			return producer.AppendEvent(ctx, "s", "m", interfaces.StreamEvent{
				Type: types.ResponseTypeAnswer, Content: content,
			})
		}
		time.Sleep(160 * time.Second)
		require.NoError(t, appendBody("authorized first body"))
		require.NoError(t, w.AuthorizedBody(time.Now()))
		time.Sleep(30 * time.Second)
		armed = true
		err := appendBody("must not follow a stale live proof")
		require.True(t, queueRead)
		require.Error(t, err)
		require.True(t, s.proofSealed)
		require.Positive(t, messages.clears)
		for _, frame := range base.events {
			require.NotContains(t, frame.Content, "must not follow a stale live proof")
		}
	})
}
