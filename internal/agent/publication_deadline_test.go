package agent

import (
	"context"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type publicationRecoveryChat struct {
	*mockChat
	calls, forced int
	failFinal     bool
}

func (m *publicationRecoveryChat) ChatStream(ctx context.Context, messages []chat.Message,
	opts *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	m.calls++
	if opts.ToolChoice == "none" {
		m.forced++
	}
	if m.calls == 2 || opts.ToolChoice == "none" && m.failFinal {
		return (&retrievalCancelClosingChat{&mockChat{}}).ChatStream(ctx, messages, opts)
	}
	return m.mockChat.ChatStream(ctx, messages, opts)
}

func TestPublicationPhaseFallbackRemainsSingleAndBounded(t *testing.T) {
	for _, mode := range []string{"complete", "synthesis_deadline", "parent_cancel", "revocation", "query_deadline"} {
		t.Run(mode, func(t *testing.T) {
			model := &publicationRecoveryChat{mockChat: &mockChat{responses: []mockResponse{
				retrievalToolResponse("source", "search_knowledge", `{"query":"synthetic"}`),
				plainAnswerResponse("verified final body"),
			}}, failFinal: mode == "synthesis_deadline"}
			e, _ := retrievalEngineWithModels(t, model)
			e.now = nil
			e.retrievalBudgets = retrievalBudgets{
				retrieve: 100 * time.Millisecond, synthesis: 150 * time.Millisecond, overall: time.Second,
			}
			parent, cancelParent := context.WithCancel(context.Background())
			defer cancelParent()
			published := ""
			doneCount := 0
			e.eventBus.On(event.EventAgentFinalAnswer, func(ctx context.Context, evt event.Event) error {
				data := evt.Data.(event.AgentFinalAnswerData)
				work, cancel := event.PublicationContext(ctx, parent)
				defer cancel()
				if data.Content == "unvalidated partial" {
					switch mode {
					case "parent_cancel":
						cancelParent()
						return parent.Err()
					case "revocation":
						return access.ErrForbidden
					case "query_deadline":
						return context.DeadlineExceeded
					default:
						<-work.Done()
						return event.CheckPublication(work)
					}
				}
				return event.CommitPublication(work, func() error {
					published += data.Content
					if data.Done {
						doneCount++
					}
					return nil
				})
			})
			s, err := e.executeLoop(parent, &types.AgentState{}, "synthetic summary", emptyMessages(), nil, "s", "m")
			if mode == "complete" {
				require.NoError(t, err)
				require.True(t, s.IsComplete)
				require.Equal(t, "verified final body", s.FinalAnswer)
				require.Equal(t, s.FinalAnswer, published, "failed draft is never spliced into the authorized answer")
				require.Equal(t, 1, doneCount)
			} else {
				require.Error(t, err)
				require.False(t, s.IsComplete)
				require.Empty(t, s.FinalAnswer)
				require.Empty(t, s.KnowledgeRefs)
				require.Zero(t, doneCount)
				require.Empty(t, published)
			}
			if mode == "complete" || mode == "synthesis_deadline" {
				require.Equal(t, 1, model.forced)
				require.Equal(t, 3, model.calls)
			} else {
				require.Zero(t, model.forced, "uncertain queries, cancellation and revocation never gain recovery")
				require.Equal(t, 2, model.calls)
			}
			if mode == "revocation" {
				require.ErrorIs(t, err, access.ErrForbidden)
			}
		})
	}
}

func TestPublicationReferenceFailureCannotCommitNaturalAnswer(t *testing.T) {
	model := &mockChat{responses: []mockResponse{
		retrievalToolResponse("source", "search_knowledge", `{"query":"synthetic"}`),
		plainAnswerResponse(`Verified <ref id="c1"/>.`),
	}}
	e := newRetrievalTestEngine(t, model, newVirtualClock())
	e.toolRegistry.RegisterTool(newResultSequenceTool("search_knowledge", func(int) map[string]any {
		return answerRefsSearchData(0, 1)
	}))
	e.eventBus.On(event.EventAgentReferences, func(context.Context, event.Event) error {
		return access.ErrForbidden
	})
	done := 0
	e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
		if evt.Data.(event.AgentFinalAnswerData).Done {
			done++
		}
		return nil
	})
	s, err := e.executeLoop(context.Background(), &types.AgentState{}, "synthetic summary",
		emptyMessages(), nil, "s", "m")
	require.ErrorIs(t, err, access.ErrForbidden)
	require.False(t, s.IsComplete)
	require.Empty(t, s.FinalAnswer)
	require.Empty(t, s.KnowledgeRefs)
	require.Zero(t, done)
	require.Equal(t, 2, model.callCount, "a denied publication must not acquire another model call")
}

func TestPublicationReferenceSuccessOrderAndNoSubscriberSemantics(t *testing.T) {
	for _, mode := range []string{"subscribed", "no_subscriber", "uncited"} {
		t.Run(mode, func(t *testing.T) {
			answer := `Verified <ref id="c1"/>.`
			if mode == "uncited" {
				answer = "Uncited answer"
			}
			model := &mockChat{responses: []mockResponse{
				retrievalToolResponse("source", "search_knowledge", `{"query":"synthetic"}`),
				plainAnswerResponse(answer),
			}}
			e := newRetrievalTestEngine(t, model, newVirtualClock())
			e.toolRegistry.RegisterTool(newResultSequenceTool("search_knowledge", func(int) map[string]any {
				return answerRefsSearchData(0, 1)
			}))
			var order []string
			if mode != "no_subscriber" {
				e.eventBus.On(event.EventAgentReferences, func(context.Context, event.Event) error {
					order = append(order, "references")
					return nil
				})
			}
			e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
				if evt.Data.(event.AgentFinalAnswerData).Done {
					order = append(order, "done")
				}
				return nil
			})
			e.eventBus.On(event.EventAgentComplete, func(context.Context, event.Event) error {
				order = append(order, "complete")
				return nil
			})
			s, err := e.executeLoop(context.Background(), &types.AgentState{}, "synthetic summary",
				emptyMessages(), nil, "s", "m")
			require.NoError(t, err)
			require.True(t, s.IsComplete)
			require.Equal(t, 2, model.callCount)
			if mode == "subscribed" {
				require.Equal(t, []string{"references", "done", "complete"}, order)
			} else {
				require.Equal(t, []string{"done", "complete"}, order)
			}
			if mode == "uncited" {
				require.Empty(t, s.KnowledgeRefs)
			} else {
				require.Len(t, s.KnowledgeRefs, 1)
			}
		})
	}
}

func TestPublicationReferenceFailureNeverReplaysAcceptedSubscriber(t *testing.T) {
	model := &mockChat{responses: []mockResponse{
		retrievalToolResponse("source", "search_knowledge", `{"query":"synthetic"}`),
		plainAnswerResponse(`Verified <ref id="c1"/>.`),
	}}
	e := newRetrievalTestEngine(t, model, newVirtualClock())
	e.toolRegistry.RegisterTool(newResultSequenceTool("search_knowledge", func(int) map[string]any {
		return answerRefsSearchData(0, 1)
	}))
	accepted, rejected := 0, 0
	e.eventBus.On(event.EventAgentReferences, func(context.Context, event.Event) error {
		accepted++
		return nil
	})
	e.eventBus.On(event.EventAgentReferences, func(context.Context, event.Event) error {
		rejected++
		return context.DeadlineExceeded
	})
	s, err := e.executeLoop(context.Background(), &types.AgentState{}, "synthetic summary",
		emptyMessages(), nil, "s", "m")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.False(t, event.IsUncommittedPhaseDeadline(err), "a subscriber query error has uncertain provenance")
	require.False(t, s.IsComplete)
	require.Empty(t, s.KnowledgeRefs)
	require.Empty(t, s.FinalAnswer)
	require.Equal(t, 1, accepted)
	require.Equal(t, 1, rejected)
	require.Equal(t, 2, model.callCount)
}
