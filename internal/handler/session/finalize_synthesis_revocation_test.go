package session

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/agent"
	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type synthesisRevocationChat struct {
	stream chan types.StreamResponse
	opts   []*chat.ChatOptions
}

var _ chat.Chat = (*synthesisRevocationChat)(nil)

func (*synthesisRevocationChat) Chat(context.Context, []chat.Message, *chat.ChatOptions) (*types.ChatResponse, error) {
	return nil, errors.New("unexpected non-streaming chat call")
}

func (*synthesisRevocationChat) GetModelName() string { return "synthetic-model" }
func (*synthesisRevocationChat) GetModelID() string   { return "synthetic-model" }

func (m *synthesisRevocationChat) ChatStream(
	_ context.Context, _ []chat.Message, opts *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	m.opts = append(m.opts, opts)
	switch len(m.opts) {
	case 1:
		retrieval := make(chan types.StreamResponse, 1)
		retrieval <- types.StreamResponse{
			ResponseType: types.ResponseTypeAnswer,
			Done:         true, FinishReason: "tool_calls",
			ToolCalls: []types.LLMToolCall{{
				ID: "search-1", Type: "function",
				Function: types.FunctionCall{Name: agenttools.ToolSearchKnowledge, Arguments: `{"query":"topic"}`},
			}},
			Usage: &types.TokenUsage{PromptTokens: 5, CompletionTokens: 2, TotalTokens: 7},
		}
		close(retrieval)
		return retrieval, nil
	case 2:
		return m.stream, nil
	default:
		return nil, errors.New("unexpected model request")
	}
}

type synthesisRevocationDocuments struct {
	streamProofDocuments
	uncited *types.Knowledge
}

func (d synthesisRevocationDocuments) GetKnowledgeByIDOnly(ctx context.Context, id string) (*types.Knowledge, error) {
	if id == d.uncited.ID {
		return d.uncited, nil
	}
	return d.streamProofDocuments.GetKnowledgeByIDOnly(ctx, id)
}

type synthesisRevocationSearch struct {
	agenttools.BaseTool
	scope *access.WebKnowledgeReadScope
	docs  synthesisRevocationDocuments
	calls int
}

func (s *synthesisRevocationSearch) Execute(ctx context.Context, _ json.RawMessage) (*types.ToolResult, error) {
	s.calls++
	var rows []map[string]any
	for _, doc := range []*types.Knowledge{s.docs.row, s.docs.uncited} {
		if err := s.scope.CheckDocument(ctx, doc); err != nil {
			return nil, err
		}
		rows = append(rows, map[string]any{
			"chunk_id": "chunk-" + doc.ID, "knowledge_id": doc.ID, "knowledge_base_id": doc.KnowledgeBaseID,
			"knowledge_title": doc.ID, "chunk_type": "text", "content": "synthetic evidence",
		})
	}
	return &types.ToolResult{
		Success: true, Output: "synthetic search",
		Data: map[string]any{"display_type": "search_results", "results": rows, "count": len(rows)},
	}, nil
}

type synthesisRevocationUsage struct {
	interfaces.UsageAnalyticsService
	calls  int
	tokens int
}

func (u *synthesisRevocationUsage) RecordAssistantTurn(_ context.Context, _ uint64, message *types.Message) error {
	u.calls++
	u.tokens += message.Usage.TotalTokens
	return nil
}

func TestFinalSynthesisRevocationDuringBufferedPublication(t *testing.T) {
	testFinalSynthesisRevocation(t, false)
}

func TestFinalSynthesisRevocationDuringOpenStreamTimerFlush(t *testing.T) {
	testFinalSynthesisRevocation(t, true)
}

func testFinalSynthesisRevocation(t *testing.T, flushWhileOpen bool) {
	for _, mode := range []string{"authorized", "membership_suspended", "uncited_document_changed"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				runFinalSynthesisRevocation(t, mode, flushWhileOpen)
			})
		})
	}
}

func runFinalSynthesisRevocation(t *testing.T, mode string, flushWhileOpen bool) {
	const (
		first    = "First visible sentence. "
		buffered = "Buffered synthetic sentence. "
		terminal = "Final synthetic citation <ref id=\"c1\"/>."
	)
	h, root, stream, messages, base, user, _ := scopedStreamFixture(t)
	docs := synthesisRevocationDocuments{streamProofDocuments: h.knowledgeService.(streamProofDocuments)}
	uncited := *docs.row
	uncited.ID = "uncited-doc"
	docs.uncited = &uncited
	h.knowledgeService = docs
	members := h.webWorkspaceAccess.Members.(*webScopeMembers)
	member, err := members.GetMembership(root, user.ID, docs.row.TenantID)
	require.NoError(t, err)
	require.NotNil(t, member)
	require.Equal(t, types.TenantMemberStatusActive, member.Status)
	ws, err := access.WebWorkspaceAccessFromContext(root)
	require.NoError(t, err)
	kbs := h.knowledgebaseService.(streamProofKBs)
	scope, err := access.NewWebKnowledgeReadScope(root, ws,
		[]*types.KnowledgeBase{kbs.byID[docs.row.KnowledgeBaseID]}, kbs, nil, docs)
	require.NoError(t, err)
	root, err = scope.Context(root)
	require.NoError(t, err)
	root = context.WithValue(root, types.SessionTenantIDContextKey, uint64(1))
	root = context.WithValue(root, types.RequestIDContextKey, stream.assistantMessage.RequestID)
	ctx, cancel := context.WithCancel(root)
	defer cancel()
	stream.asyncCtx, stream.cancel = ctx, cancel

	var snapshotErr error
	snapshotCalls := 0
	stream.setKnowledgeEvidenceProvider(func(ctx context.Context) (types.References, error) {
		snapshotCalls++
		refs, err := scope.EvidenceSnapshot(ctx)
		snapshotErr = err
		return refs, err
	})
	usage := &synthesisRevocationUsage{}
	h.usageAnalytics = usage
	h.streamManager = &scopedProofStreamManager{StreamManager: base, handler: h, stream: stream, tenant: 1}
	bus := event.NewEventBus()
	flushStarted := make(chan struct{})
	allowFlush := make(chan struct{})
	flushPublished := make(chan struct{})
	var attempted []event.AgentFinalAnswerData
	bus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
		if flushWhileOpen && len(attempted) == 1 {
			close(flushStarted)
			// Synchronize the test's observations and mutations before the
			// real handler revalidates evidence for the timer's publication.
			select {
			case <-allowFlush:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		attempted = append(attempted, evt.Data.(event.AgentFinalAnswerData))
		return nil
	})
	var completions []event.AgentCompleteData
	bus.On(event.EventAgentComplete, func(_ context.Context, evt event.Event) error {
		completions = append(completions, evt.Data.(event.AgentCompleteData))
		return nil
	})
	var referenceEvents int
	bus.On(event.EventAgentReferences, func(context.Context, event.Event) error {
		referenceEvents++
		return nil
	})
	stream.streamHandler = h.setupStreamHandler(ctx, "s", "m", "r", 1, time.Time{}, stream.assistantMessage, bus)
	stream.streamHandler.streamContext = stream
	if flushWhileOpen && mode == "authorized" {
		bus.On(event.EventAgentFinalAnswer, func(context.Context, event.Event) error {
			if len(attempted) == 2 {
				// This subscriber runs after the scoped handler. Keep the
				// state stable while the test inspects the open stream.
				close(flushPublished)
				<-ctx.Done()
			}
			return nil
		})
	}

	registry := agenttools.NewToolRegistry()
	search := &synthesisRevocationSearch{
		BaseTool: agenttools.NewBaseTool(agenttools.ToolSearchKnowledge, "synthetic search", json.RawMessage(
			`{"type":"object","properties":{"query":{"type":"string"}}}`,
		)),
		scope: scope,
		docs:  docs,
	}
	registry.RegisterTool(search)
	model := &synthesisRevocationChat{stream: make(chan types.StreamResponse)}
	engine := agent.NewAgentEngine(&types.AgentConfig{MaxIterations: 1}, model, registry, bus, nil, nil, "s", "")
	require.NotNil(t, engine)
	var state *types.AgentState
	var executeErr error
	executed := make(chan struct{})
	go func() {
		defer close(executed)
		state, executeErr = engine.Execute(ctx, "s", "m", "topic", nil)
	}()
	defer func() {
		cancel()
		<-executed
	}()

	send := func(chunk types.StreamResponse) {
		select {
		case model.stream <- chunk:
		case <-flushStarted:
			t.Fatal("timer publication started before all fixture chunks were consumed")
		case <-executed:
			t.Fatalf("agent stopped before consuming synthesis fixture: %v", executeErr)
		}
	}
	send(types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Content: first})
	second := types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Content: buffered}
	barrier := types.StreamResponse{ResponseType: types.ResponseTypeAnswer}
	wantUsage := 18
	if flushWhileOpen {
		second.Usage = &types.TokenUsage{PromptTokens: 3, CompletionTokens: 2, TotalTokens: 5}
		barrier.Usage = &types.TokenUsage{PromptTokens: 9, CompletionTokens: 4, TotalTokens: 13}
		wantUsage = 20 // Retrieval's 7 plus the latest synthesis snapshot.
	}
	send(second)
	// The unbuffered receive synchronizes the first publication and buffering
	// with the test. Waiting parks the engine before advancing virtual time.
	send(barrier)
	synctest.Wait()
	select {
	case <-flushStarted:
		t.Fatal("buffered publication started before the hold timer could fire")
	default:
	}
	require.Equal(t, 1, search.calls)
	require.Len(t, model.opts, 2)
	require.Len(t, model.opts[0].Tools, 1)
	require.Empty(t, model.opts[1].Tools)
	require.Equal(t, "none", model.opts[1].ToolChoice)
	require.Equal(t, []event.AgentFinalAnswerData{{Content: first}}, attempted)
	require.Equal(t, first, stream.streamHandler.finalAnswer)
	require.False(t, stream.proofSealed)
	require.False(t, messages.row.IsCompleted)
	require.True(t, messages.row.ExecutionContext.KnowledgeEvidenceVerified)
	require.Len(t, messages.row.ExecutionContext.KnowledgeEvidence, 2)
	require.NoError(t, snapshotErr)
	firstFrames := 0
	for _, frame := range base.events {
		if frame.Type == types.ResponseTypeAnswer {
			firstFrames++
			require.Equal(t, first, frame.Content)
			require.False(t, frame.Done)
		}
	}
	require.Equal(t, 1, firstFrames)

	switch mode {
	case "membership_suspended":
		member.Status = types.TenantMemberStatusSuspended
	case "uncited_document_changed":
		uncited.UpdatedAt = uncited.UpdatedAt.Add(time.Second)
	}
	if flushWhileOpen {
		beforeFlush := snapshotCalls
		close(allowFlush)
		// Keep the provider channel open and idle. Only the hold timer can
		// trigger the next publication. This timer uses synctest's clock.
		<-time.After(81 * time.Millisecond)
		synctest.Wait()
		observed := executed
		if mode == "authorized" {
			observed = flushPublished
		}
		select {
		case <-observed:
		default:
			t.Fatal("timer did not publish or stop the open synthesis")
		}
		require.Equal(t, beforeFlush+1, snapshotCalls, "the timer revalidates the live source closure")
		if mode == "authorized" {
			require.NoError(t, snapshotErr)
			require.Equal(t, []event.AgentFinalAnswerData{{Content: first}, {Content: buffered}}, attempted)
			var published strings.Builder
			for _, frame := range base.events {
				require.NotEqual(t, types.ResponseTypeReferences, frame.Type)
				require.NotEqual(t, types.ResponseTypeComplete, frame.Type)
				if frame.Type == types.ResponseTypeAnswer {
					published.WriteString(frame.Content)
					require.False(t, frame.Done)
				}
			}
			require.Equal(t, first+buffered, published.String())
			require.False(t, stream.proofSealed)
			require.False(t, messages.row.IsCompleted)
			require.Empty(t, completions)
			require.Zero(t, referenceEvents)
			// Stop the fixture only after observing the open-stream flush.
			cancel()
			<-executed
			require.Len(t, completions, 1)
			settled, ok := completions[0].Usage.(*types.TokenUsage)
			require.True(t, ok)
			require.NotNil(t, settled)
			require.Equal(t, wantUsage, settled.TotalTokens)
			return
		}
		require.ErrorIs(t, snapshotErr, access.ErrForbidden)
	} else {
		send(types.StreamResponse{
			ResponseType: types.ResponseTypeAnswer, Content: terminal,
			Done: true, FinishReason: "stop",
			Usage: &types.TokenUsage{PromptTokens: 8, CompletionTokens: 3, TotalTokens: 11},
		})
		close(model.stream)
	}
	<-executed
	// Run the request's completion path against the in-memory message service.
	h.completeStreamAssistantMessage(ctx, stream, "", "")
	require.Len(t, model.opts, 2, "synthesis must not retry")
	require.Equal(t, 1, search.calls)
	require.Len(t, completions, 1)
	steps, ok := completions[0].AgentSteps.([]types.AgentStep)
	require.True(t, ok)
	require.Len(t, steps, 1)
	require.Len(t, steps[0].ToolCalls, 1)
	require.NotNil(t, steps[0].ToolCalls[0].Result)
	require.True(t, steps[0].ToolCalls[0].Result.Success)
	require.Equal(t, 1, usage.calls)
	require.Equal(t, wantUsage, usage.tokens)

	if mode == "authorized" {
		require.NoError(t, executeErr)
		require.NotNil(t, state)
		require.True(t, state.IsComplete)
		require.Nil(t, completions[0].Failure)
		require.NoError(t, snapshotErr)
		require.False(t, stream.proofSealed)
		require.True(t, stream.proofFinished)
		require.Zero(t, messages.clears)
		require.Zero(t, messages.finalizeCalls)
		require.Equal(t, 1, messages.messageUpdates)
		require.True(t, messages.row.ExecutionContext.KnowledgeEvidenceVerified)
		require.Len(t, messages.row.ExecutionContext.KnowledgeEvidence, 2)
		require.Equal(t, 1, referenceEvents)
		require.Len(t, state.KnowledgeRefs, 1)
		require.Equal(t, docs.row.ID, state.KnowledgeRefs[0].KnowledgeID)
		require.Len(t, attempted, 3)
		require.Equal(t, buffered, attempted[1].Content)
		require.True(t, attempted[2].Done)
		require.True(t, strings.HasPrefix(state.FinalAnswer, first+buffered))
		require.Equal(t, state.FinalAnswer, messages.row.Content)
		var answerDone, references, completed int
		var published strings.Builder
		for _, frame := range base.events {
			switch frame.Type {
			case types.ResponseTypeAnswer:
				published.WriteString(frame.Content)
				if frame.Done {
					answerDone++
				}
			case types.ResponseTypeReferences:
				references++
			case types.ResponseTypeComplete:
				completed++
			}
		}
		require.Equal(t, state.FinalAnswer, published.String())
		require.Equal(t, 1, answerDone)
		require.Equal(t, 1, references)
		require.Equal(t, 1, completed)
		return
	}
	require.Error(t, executeErr)
	require.Nil(t, state)
	require.ErrorIs(t, snapshotErr, access.ErrForbidden, "live evidence revalidation blocked the flush")
	require.Equal(t, []event.AgentFinalAnswerData{{Content: first}, {Content: buffered}}, attempted)
	require.Zero(t, referenceEvents)
	require.NotNil(t, completions[0].Failure)
	require.Empty(t, completions[0].FinalAnswer)
	require.Empty(t, completions[0].KnowledgeRefs)
	require.True(t, stream.proofSealed)
	require.False(t, stream.proofFinished)
	require.Positive(t, messages.clears)
	require.Equal(t, 1, messages.finalizeCalls)
	require.Zero(t, messages.messageUpdates)
	require.True(t, messages.row.IsCompleted)
	require.Empty(t, messages.row.Content)
	require.Empty(t, stream.assistantMessage.Content)
	require.Empty(t, stream.streamHandler.finalAnswer)
	require.Empty(t, messages.row.KnowledgeReferences)
	require.Empty(t, stream.assistantMessage.KnowledgeReferences)
	require.Empty(t, messages.row.ExecutionContext.KnowledgeEvidence)
	require.False(t, messages.row.ExecutionContext.KnowledgeEvidenceVerified)
	failure := messages.row.ExecutionContext.ExecutionTerminal
	require.NotNil(t, failure)
	require.Equal(t, "access_denied", failure.Code)
	require.Equal(t, 1, failure.ToolCalls)
	// Timer revocation cancels an open synthesis with only an interim snapshot.
	// Buffered revocation follows the provider's final usage frame.
	require.NotNil(t, completions[0].UsageSettlement)
	require.Equal(t, flushWhileOpen, completions[0].UsageSettlement.Partial)
	require.Equal(t, flushWhileOpen, failure.UsagePartial)
	require.Equal(t, !flushWhileOpen, failure.UsageComplete)
	require.NotNil(t, failure.Usage)
	require.Equal(t, wantUsage, failure.Usage.TotalTokens)
	errorFrames := 0
	for _, frame := range base.events {
		require.NotContains(t, frame.Content, buffered)
		require.NotContains(t, frame.Content, "Final synthetic citation")
		require.NotEqual(t, types.ResponseTypeReferences, frame.Type)
		require.NotEqual(t, types.ResponseTypeComplete, frame.Type)
		if frame.Type == types.ResponseTypeAnswer {
			require.Equal(t, first, frame.Content)
			require.False(t, frame.Done)
		}
		if frame.Type == types.ResponseTypeError {
			errorFrames++
			require.Equal(t, scopedStreamAccessDenied, frame.Content)
		}
	}
	require.Positive(t, errorFrames)
}
