package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type protectedFinalPart struct {
	ID        string
	Content   string
	Done      bool
	Committed bool
	Rejected  bool
}

type protectedFinalLog struct {
	parts       []protectedFinalPart
	order       []string
	refs        int
	completions int
}

func publicationCommittedCapability(ctx context.Context) bool {
	expired, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer cancel()
	work, done := event.PublicationContext(expired, context.Background())
	defer done()
	return event.CheckPublication(work) == nil
}

func (l *protectedFinalLog) attach(
	engine *AgentEngine, parent context.Context, rejectAt int, rejectErr error,
	afterCall func(protectedFinalPart, int),
) {
	engine.eventBus.On(event.EventAgentFinalAnswer, func(ctx context.Context, evt event.Event) error {
		data := evt.Data.(event.AgentFinalAnswerData)
		call := len(l.parts) + 1
		part := protectedFinalPart{
			ID: evt.ID, Content: data.Content, Done: data.Done,
			Committed: publicationCommittedCapability(ctx),
		}
		if rejectAt > 0 && call == rejectAt {
			part.Rejected = true
			l.parts = append(l.parts, part)
			l.order = append(l.order, "rejected")
			return rejectErr
		}
		work, done := event.PublicationContext(ctx, parent)
		defer done()
		if err := event.CommitPublication(work, func() error { return nil }); err != nil {
			return err
		}
		l.parts = append(l.parts, part)
		if data.Done {
			l.order = append(l.order, "done")
		} else {
			l.order = append(l.order, "answer")
		}
		if afterCall != nil {
			afterCall(call)
		}
		return nil
	})
	engine.eventBus.On(event.EventAgentReferences, func(_ context.Context, _ event.Event) error {
		l.refs++
		l.order = append(l.order, "references")
		return nil
	})
	engine.eventBus.On(event.EventAgentComplete, func(_ context.Context, _ event.Event) error {
		l.completions++
		return nil
	})
}

func (l *protectedFinalLog) acceptedText() string {
	var body strings.Builder
	for _, part := range l.parts {
		if !part.Rejected {
			body.WriteString(part.Content)
		}
	}
	return body.String()
}

func (l *protectedFinalLog) nonDoneParts() int {
	count := 0
	for _, part := range l.parts {
		if !part.Done && !part.Rejected {
			count++
		}
	}
	return count
}

func assertProtectedFinalParts(t *testing.T, log *protectedFinalLog, want string) {
	t.Helper()
	for _, part := range log.parts {
		require.LessOrEqual(t, len(part.Content), synthesisCoalesceMaxPublicationBytes,
			"each final answer publication stays within the 2048-byte bound")
		require.Equal(t, strings.ToValidUTF8(part.Content, "\ufffd"), part.Content,
			"publication boundary preserves complete UTF-8 code points")
		if !part.Done && !part.Rejected {
			require.False(t, part.Committed,
				"non-final body fragments must not use the AnswerCommitted capability")
		}
	}
	require.Equal(t, want, log.acceptedText())
	require.GreaterOrEqual(t, log.nonDoneParts(), 2)
	for _, part := range log.parts {
		require.NotEmpty(t, part.ID)
		if !part.Done {
			require.Equal(t, log.parts[0].ID, part.ID)
		}
	}
}

func newProtectedEvidenceEngine(t *testing.T, chunks []types.StreamResponse) *AgentEngine {
	t.Helper()
	model := &mockChat{responses: []mockResponse{{chunks: chunks}}}
	engine := newTestEngine(t, model)
	engine.modelContext.RegisterSearchResults([]*types.SearchResult{{
		ID: "chunk-0-0", KnowledgeID: "doc-0", KnowledgeBaseID: "kb-1",
		KnowledgeTitle: "Doc 0", ChunkIndex: 1, ChunkType: "text",
	}})
	return engine
}

func protectedEvidenceState() *types.AgentState {
	return &types.AgentState{RoundSteps: []types.AgentStep{{
		ToolCalls: []types.ToolCall{{
			Name: "search_knowledge",
			Result: &types.ToolResult{
				Success: true, Data: answerRefsSearchData(0, 1),
			},
		}},
	}}}
}

func TestFinalSynthesisProtectedTailPartsBeforeReferences(t *testing.T) {
	first := "prefix <ref id=\"c1\"/> "
	large := strings.Repeat("界", 1500) // 4500 UTF-8 bytes
	chunks := []types.StreamResponse{
		{ResponseType: types.ResponseTypeAnswer, Content: first},
		{
			ResponseType: types.ResponseTypeAnswer, Content: large, Done: true, FinishReason: "stop",
			Usage: &types.TokenUsage{TotalTokens: 23},
		},
	}
	engine := newProtectedEvidenceEngine(t, chunks)
	parent := context.Background()
	log := &protectedFinalLog{}
	log.attach(engine, parent, 0, nil, nil)
	state := protectedEvidenceState()
	err := engine.streamFinalAnswerToEventBus(parent, "topic", state, "sess", emptyMessages())
	require.NoError(t, err)
	require.True(t, state.IsComplete)
	require.Equal(t, 1, log.refs)
	require.Equal(t, 1, completionDoneCount(log.parts))
	require.Equal(t, 1, engine.chatModel.(*mockChat).callCount)
	assertProtectedFinalParts(t, log, state.FinalAnswer)
	require.NotContains(t, log.acceptedText(), "<ref")
	require.Contains(t, log.acceptedText(), "<kb")
	require.Equal(t, "answer", log.order[0])
	refsIndex := indexOfOrder(log.order, "references")
	doneIndex := indexOfOrder(log.order, "done")
	require.Greater(t, refsIndex, log.nonDoneParts(),
		"all non-final body fragments publish before references commit")
	require.Greater(t, doneIndex, refsIndex, "only the committed final Done follows references")
}

func completionDoneCount(parts []protectedFinalPart) int {
	done := 0
	for _, part := range parts {
		if part.Done {
			done++
		}
	}
	return done
}

func indexOfOrder(order []string, target string) int {
	for i, item := range order {
		if item == target {
			return i
		}
	}
	return -1
}

func TestFinalSynthesisPendingDoneLargeTailSegments(t *testing.T) {
	large := strings.Repeat("界", 1500) // 4500 UTF-8 bytes
	t.Run("empty_usage_eof", func(t *testing.T) {
		chunks := []types.StreamResponse{
			{ResponseType: types.ResponseTypeAnswer, Content: "first"},
			{
				ResponseType: types.ResponseTypeAnswer, Content: large, Done: true, FinishReason: "stop",
				Usage: &types.TokenUsage{TotalTokens: 11},
			},
			{ResponseType: types.ResponseTypeAnswer, Usage: &types.TokenUsage{TotalTokens: 17}},
		}
		engine := newProtectedEvidenceEngine(t, chunks)
		log := &protectedFinalLog{}
		log.attach(engine, context.Background(), 0, nil, nil)
		state := protectedEvidenceState()
		state.TurnUsage = types.TokenUsage{TotalTokens: 7}
		err := engine.streamFinalAnswerToEventBus(
			context.Background(), "topic", state, "sess", emptyMessages())
		require.NoError(t, err)
		require.True(t, state.IsComplete)
		require.Equal(t, 24, state.TurnUsage.TotalTokens, "latest cumulative usage accumulates once")
		require.Equal(t, 1, engine.chatModel.(*mockChat).callCount)
		assertProtectedFinalParts(t, log, state.FinalAnswer)
		require.Equal(t, 1, completionDoneCount(log.parts))
		require.Greater(t, log.nonDoneParts(), 2)
	})

	t.Run("continuation_then_success", func(t *testing.T) {
		chunks := []types.StreamResponse{
			{ResponseType: types.ResponseTypeAnswer, Content: "first"},
			{
				ResponseType: types.ResponseTypeAnswer, Content: large, Done: true, FinishReason: "stop",
				Usage: &types.TokenUsage{TotalTokens: 11},
			},
			{ResponseType: types.ResponseTypeAnswer, Content: "tail", Usage: &types.TokenUsage{TotalTokens: 13}},
			{ResponseType: types.ResponseTypeAnswer, Done: true, FinishReason: "stop"},
		}
		engine := newProtectedEvidenceEngine(t, chunks)
		log := &protectedFinalLog{}
		log.attach(engine, context.Background(), 0, nil, nil)
		state := protectedEvidenceState()
		state.TurnUsage = types.TokenUsage{TotalTokens: 7}
		err := engine.streamFinalAnswerToEventBus(
			context.Background(), "topic", state, "sess", emptyMessages())
		require.NoError(t, err)
		require.True(t, state.IsComplete)
		require.Equal(t, 20, state.TurnUsage.TotalTokens)
		require.Equal(t, 1, engine.chatModel.(*mockChat).callCount)
		assertProtectedFinalParts(t, log, state.FinalAnswer)
		require.Equal(t, 1, completionDoneCount(log.parts))
	})
}

func TestFinalSynthesisTailMiddleRejectionStopsWithoutCommit(t *testing.T) {
	first := "prefix <ref id=\"c1\"/> "
	large := strings.Repeat("界", 1500)
	chunks := []types.StreamResponse{
		{ResponseType: types.ResponseTypeAnswer, Content: first},
		{
			ResponseType: types.ResponseTypeAnswer, Content: large, Done: true, FinishReason: "stop",
			Usage: &types.TokenUsage{TotalTokens: 23},
		},
	}
	subscriberErr := access.ErrForbidden
	engine := newProtectedEvidenceEngine(t, chunks)
	engine.config.MaxIterations = 0
	log := &protectedFinalLog{}
	rejectAt := 3
	log.attach(engine, context.Background(), rejectAt, subscriberErr, nil)
	state := protectedEvidenceState()
	state.TurnUsage = types.TokenUsage{TotalTokens: 7}
	_, err := engine.executeLoop(context.Background(), state, "topic", emptyMessages(), nil, "sess", "msg")
	require.ErrorIs(t, err, subscriberErr)
	require.False(t, state.IsComplete)
	require.Empty(t, state.FinalAnswer)
	require.Empty(t, state.KnowledgeRefs)
	require.Zero(t, log.refs)
	require.Equal(t, 1, log.completions, "failure settles exactly once")
	require.Equal(t, 1, engine.chatModel.(*mockChat).callCount, "first failure is sticky; no retry")
	require.Equal(t, 7+23, state.TurnUsage.TotalTokens, "latest consumed usage is settled once")
	require.Len(t, log.parts, rejectAt)
	require.Equal(t, "rejected", log.order[len(log.order)-1])
	require.Zero(t, completionDoneCount(log.parts))
	accepted := log.acceptedText()
	require.NotEmpty(t, accepted)
	require.Equal(t, first+splitSynthesisBody(large, synthesisCoalesceMaxPublicationBytes)[0], accepted)
}

func TestFinalSynthesisTailCancellationInNonFinalPartStopsCommit(t *testing.T) {
	first := "prefix <ref id=\"c1\"/> "
	large := strings.Repeat("界", 1500)
	chunks := []types.StreamResponse{
		{ResponseType: types.ResponseTypeAnswer, Content: first},
		{
			ResponseType: types.ResponseTypeAnswer, Content: large, Done: true, FinishReason: "stop",
			Usage: &types.TokenUsage{TotalTokens: 23},
		},
	}
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	engine := newProtectedEvidenceEngine(t, chunks)
	log := &protectedFinalLog{}
	log.attach(engine, parent, 0, nil, func(part protectedFinalPart, call int) {
		if !part.Done && call == 2 {
			cancel()
		}
	})
	state := protectedEvidenceState()
	state.TurnUsage = types.TokenUsage{TotalTokens: 7}
	err := engine.streamFinalAnswerToEventBus(parent, "topic", state, "sess", emptyMessages())
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, state.IsComplete)
	require.Empty(t, state.FinalAnswer)
	require.Empty(t, state.KnowledgeRefs)
	require.Zero(t, log.refs)
	require.Zero(t, completionDoneCount(log.parts))
	require.Len(t, log.parts, 2, "cancel in the first tail part prevents later fragments")
	require.Equal(t, 1, engine.chatModel.(*mockChat).callCount)
}

func TestFinalSynthesisDoneCancellationKeepsCommittedSuccess(t *testing.T) {
	first := "prefix <ref id=\"c1\"/> "
	large := strings.Repeat("界", 1500)
	chunks := []types.StreamResponse{
		{ResponseType: types.ResponseTypeAnswer, Content: first},
		{
			ResponseType: types.ResponseTypeAnswer, Content: large, Done: true, FinishReason: "stop",
			Usage: &types.TokenUsage{TotalTokens: 23},
		},
	}
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	engine := newProtectedEvidenceEngine(t, chunks)
	log := &protectedFinalLog{}
	log.attach(engine, parent, 0, nil, func(part protectedFinalPart, call int) {
		if part.Done && call > 2 {
			cancel()
		}
	})
	state := protectedEvidenceState()
	err := engine.streamFinalAnswerToEventBus(parent, "topic", state, "sess", emptyMessages())
	require.NoError(t, err, "cancel after the committed Done callback does not roll back success")
	require.True(t, state.IsComplete)
	require.Equal(t, 1, log.refs)
	require.Equal(t, 1, completionDoneCount(log.parts))
	assertProtectedFinalParts(t, log, state.FinalAnswer)
}
