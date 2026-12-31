package agent

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/answerwindow"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type referenceBoundarySteer struct {
	ordinaryWindowSteer
	finished      <-chan struct{}
	pendingAtEnd  bool
	references    atomic.Bool
	readsAfterRef atomic.Int64
}

func (s *referenceBoundarySteer) HasPendingSteer(context.Context, string, string) (bool, error) {
	if s.references.Load() {
		s.readsAfterRef.Add(1)
	}
	if s.pendingAtEnd {
		select {
		case <-s.finished:
			return true, nil
		default:
		}
	}
	return false, nil
}

func TestOrdinaryAnswerWindowReferenceAndDoneBoundaries(t *testing.T) {
	for _, mode := range []string{"clean", "pending_before_references", "done_denied", "done_unknown"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				root, scope, _, _, _, _, _, _ := answerRefsScopedFixture(t)
				start := time.Now().Add(69 * time.Second)
				model := &ordinaryWindowChat{
					mode: "continuous", started: start,
					firstPublished: make(chan struct{}), finished: make(chan struct{}),
				}
				e, _ := retrievalEngineWithModels(t, model)
				e.toolRegistry = agenttools.NewToolRegistry()
				e.now = time.Now
				e.retrievalBudgets = retrievalBudgets{
					retrieve: 180 * time.Second, synthesis: 60 * time.Second, overall: 240 * time.Second,
				}
				search := newResultSequenceTool("search_knowledge", func(int) map[string]any {
					time.Sleep(80 * time.Second)
					return map[string]any{
						"display_type": "search_results", "query": "compare", "mode": "semantic", "count": 2,
						"knowledge_base_ids": []string{"kb-a", "kb-b"},
						"results": []map[string]any{
							{
								"knowledge_id": "doc-a", "knowledge_base_id": "kb-a", "chunk_id": "chunk-a",
								"chunk_type": "text", "content": "Verified A",
							},
							{
								"knowledge_id": "doc-b", "knowledge_base_id": "kb-b", "chunk_id": "chunk-b",
								"chunk_type": "text", "content": "Verified B",
							},
						},
					}
				})
				e.toolRegistry.RegisterTool(search)
				e.toolRegistry.RegisterTool(newCountingTool("other_tool"))
				steer := &referenceBoundarySteer{
					ordinaryWindowSteer: ordinaryWindowSteer{started: start, at: 1000 * time.Second},
					finished:            model.finished, pendingAtEnd: mode == "pending_before_references",
				}
				e.SetSteerSink(steer)
				unknown := errors.New("fixture append acknowledgement unknown")
				var first sync.Once
				var body strings.Builder
				refs, doneAttempts, doneAccepted := 0, 0, 0
				gate := func(ctx context.Context, appendFrame func() error) error {
					work, stop := event.PublicationContext(ctx, root)
					defer stop()
					if err := scope.ValidateOutput(work); err != nil {
						return err
					}
					return event.CommitPublication(work, appendFrame)
				}
				e.eventBus.On(event.EventAgentReferences, func(ctx context.Context, _ event.Event) error {
					return gate(ctx, func() error {
						refs++
						steer.references.Store(true)
						return nil
					})
				})
				e.eventBus.On(event.EventAgentFinalAnswer, func(ctx context.Context, evt event.Event) error {
					data := evt.Data.(event.AgentFinalAnswerData)
					return gate(ctx, func() error {
						if data.Done {
							doneAttempts++
							switch mode {
							case "done_denied":
								return access.ErrForbidden
							case "done_unknown":
								return unknown
							}
							doneAccepted++
						}
						body.WriteString(data.Content)
						if data.Content != "" {
							first.Do(func() { close(model.firstPublished) })
						}
						return nil
					})
				})
				state, err := e.executeLoop(root, &types.AgentState{}, "compare both",
					emptyMessages(), nil, "s", "m")
				<-model.finished
				synctest.Wait()
				t.Logf("mode=%s refs_accepted=%d done_attempts=%d done_accepted=%d reads_after_refs=%d",
					mode, refs, doneAttempts, doneAccepted, steer.readsAfterRef.Load())
				require.Equal(t, 1, search.count())
				require.Equal(t, 2, model.calls, "no second synthesis, including after an uncertain Done")
				require.Zero(t, model.forced)
				require.Equal(t, 17, state.TurnUsage.TotalTokens)
				require.Contains(t, body.String(), "Continued verified body.")
				require.Zero(t, steer.readsAfterRef.Load(), "new queue I/O belongs before references")
				if mode == "clean" {
					require.NoError(t, err)
					require.True(t, state.IsComplete)
					require.Equal(t, body.String(), state.FinalAnswer)
					require.Len(t, state.KnowledgeRefs, 1)
					require.Equal(t, 1, refs)
					require.Equal(t, 1, doneAccepted)
				} else {
					require.Error(t, err)
					require.False(t, state.IsComplete)
					require.Empty(t, state.FinalAnswer)
					require.Empty(t, state.KnowledgeRefs)
					require.NotNil(t, state.LifecycleFailure, "failed state cannot persist as a successful answer")
					require.Zero(t, doneAccepted)
					if mode == "pending_before_references" {
						require.ErrorIs(t, err, answerwindow.ErrPendingInput)
						require.Zero(t, refs)
						require.Zero(t, doneAttempts)
					} else {
						require.Equal(t, 1, refs, "accepted references cannot be retracted after a later Done failure")
						require.Equal(t, 1, doneAttempts)
						if mode == "done_denied" {
							require.ErrorIs(t, err, access.ErrForbidden)
						} else {
							require.ErrorIs(t, err, unknown, "unknown append outcome is never replayed")
						}
					}
				}
			})
		})
	}
}
