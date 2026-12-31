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

type ordinaryReviewAppend struct {
	interfaces.StreamManager
	attempts        int
	freshAfterWrite bool
	beforeAppend    func()
}

func (s *ordinaryReviewAppend) AppendEvent(ctx context.Context, session, message string,
	ev interfaces.StreamEvent,
) error {
	if ev.Type == types.ResponseTypeAnswer {
		s.attempts++
		if s.beforeAppend != nil {
			s.beforeAppend()
		}
	}
	err := s.StreamManager.AppendEvent(ctx, session, message, ev)
	if err == nil && s.freshAfterWrite && ev.Type == types.ResponseTypeAnswer {
		return answerwindow.ErrFreshSnapshotRequired
	}
	return err
}

func TestOrdinaryCoalesceSessionSameFrameFresh(t *testing.T) {
	for _, mode := range []string{"proof_crossing", "fresh_after_write"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, root, s, messages, base, _, refs := scopedStreamFixture(t)
				s.setKnowledgeEvidenceProvider(func(context.Context) (types.References, error) { return refs, nil })
				output := &ordinaryReviewAppend{StreamManager: base, freshAfterWrite: mode == "fresh_after_write"}
				manager := &scopedProofStreamManager{StreamManager: output, handler: h, stream: s, tenant: 1}
				start := time.Now()
				queue := 0
				phase, w := answerwindow.New(root, root, start.Add(180*time.Second), start.Add(240*time.Second),
					60*time.Second, true, func(context.Context) (bool, error) { queue++; return false, nil })
				defer w.Close()
				time.Sleep(160 * time.Second)
				require.NoError(t, w.AuthorizedBody(time.Now()))
				time.Sleep(19 * time.Second)
				entered, queries := false, 0
				var proofReads []int
				var order []string
				firstProofQueue, appendReads, appendQueries, appendQueue := 0, 0, 0, 0
				cutoffQueue := 0
				output.beforeAppend = func() {
					order = append(order, "append")
					appendReads = messages.gets
					appendQueries = queries
					appendQueue = queue
				}
				h.messageService = &checkpointProofMessages{
					streamProofMessages: messages,
					afterRead: func(_ context.Context, reads int) error {
						if reads >= 3 && reads <= 4 && output.attempts == 0 {
							proofReads = append(proofReads, reads)
							if reads == 3 {
								order = append(order, "proof3")
							} else {
								order = append(order, "proof4")
							}
							require.Zero(t, output.attempts,
								"both complete proof gates precede the first actual source append")
						}
						if reads == 3 {
							firstProofQueue = queue
							entered = true
						}
						return nil
					},
				}
				h.webWorkspaceAccess.Users = &checkpointProofUsers{
					webScopeUsers: h.webWorkspaceAccess.Users.(*webScopeUsers),
					beforeRead: func(context.Context) error {
						if entered {
							queries++
							if queries == 1 && mode == "proof_crossing" {
								require.Equal(t, start.Add(179*time.Second), time.Now())
								require.Zero(t, output.attempts)
								time.Sleep(2 * time.Second)
								require.Equal(t, start.Add(181*time.Second), time.Now())
								synctest.Wait() // Settle the cutoff snapshot before observing a later Prepare.
								cutoffQueue = queue
								require.Zero(t, output.attempts,
									"cutoff snapshot cannot authorize the first stale source append")
							}
						}
						return nil
					},
				}
				bus := event.NewEventBus()
				handler := NewAgentStreamHandler(root, "s", "m", "r", 1, time.Time{}, s.assistantMessage,
					manager, bus, nil, nil, nil)
				handler.streamContext = s
				bus.On(event.EventAgentFinalAnswer, handler.handleFinalAnswer)
				ctx := event.CapturePublications(phase)
				err := bus.Emit(ctx, event.Event{
					ID: "same", Type: event.EventAgentFinalAnswer,
					Data: event.AgentFinalAnswerData{Content: "synthetic same frame"},
				})
				if mode == "proof_crossing" {
					require.NoError(t, err)
					require.Positive(t, appendQueries, "Resolve and Revalidate user rereads are not proof counts")
					require.Equal(t, []string{"proof3", "proof4", "append"}, order)
					require.Equal(t, []int{3, 4}, proofReads)
					require.Equal(t, 4, appendReads)
					require.Greater(t, appendQueue, firstProofQueue,
						"queue must be rechecked between the two full message-bound authorizations")
					require.Greater(t, appendQueue, cutoffQueue,
						"the next Prepare must read the queue after the cutoff snapshot has settled")
					require.Equal(t, "synthetic same frame", handler.finalAnswer)
				} else {
					require.Error(t, err)
					require.True(t, s.proofSealed)
					require.Equal(t, 3, appendReads)
					require.Positive(t, appendQueries)
					require.GreaterOrEqual(t, len(order), 2)
					require.Equal(t, []string{"proof3", "append"}, order[:2])
				}
				require.Equal(t, 1, output.attempts,
					"once append starts, exact fresh must never replay the source frame")
				answers := 0
				for _, ev := range base.events {
					if ev.Type == types.ResponseTypeAnswer {
						answers++
					}
				}
				require.Equal(t, 1, answers)
			})
		})
	}
}
