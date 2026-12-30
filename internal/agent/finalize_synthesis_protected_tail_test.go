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

const (
	protectedModelPrefix   = "prefix <ref id=\"c1\"/> "
	protectedDecodedPrefix = "prefix <kb doc=\"Doc 0\" chunk_id=\"chunk-0-0\" kb_id=\"kb-1\" /> "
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
	parent context.Context, engine *AgentEngine, rejectAt int, rejectErr error,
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
			afterCall(part, call)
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
		l.order = append(l.order, "complete")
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
		if !part.Rejected {
			require.Equal(t, part.Done, part.Committed, "only the final Done uses the AnswerCommitted capability")
		}
	}
	require.Equal(t, want, log.acceptedText())
	require.GreaterOrEqual(t, log.nonDoneParts(), 2)
	for _, part := range log.parts {
		require.NotEmpty(t, part.ID)
		require.Equal(t, log.parts[0].ID, part.ID)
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
	large := strings.Repeat("界", 1500) // 4500 UTF-8 bytes
	chunks := []types.StreamResponse{
		{ResponseType: types.ResponseTypeAnswer, Content: protectedModelPrefix},
		{
			ResponseType: types.ResponseTypeAnswer, Content: large, Done: true, FinishReason: "stop",
			Usage: &types.TokenUsage{TotalTokens: 23},
		},
	}
	engine := newProtectedEvidenceEngine(t, chunks)
	parent := context.Background()
	log := &protectedFinalLog{}
	log.attach(parent, engine, 0, nil, nil)
	state := protectedEvidenceState()
	err := engine.streamFinalAnswerToEventBus(parent, "topic", state, "sess", emptyMessages())
	require.NoError(t, err)
	require.True(t, state.IsComplete)
	require.Equal(t, 1, log.refs)
	require.Equal(t, 1, completionDoneCount(log.parts))
	require.Equal(t, 1, engine.chatModel.(*mockChat).callCount)
	require.Equal(t, protectedDecodedPrefix+large, state.FinalAnswer)
	assertProtectedFinalParts(t, log, protectedDecodedPrefix+large)
	require.NotContains(t, log.acceptedText(), "<ref")
	require.Contains(t, log.acceptedText(), "<kb")
	require.Equal(t, []string{"answer", "answer", "answer", "references", "done"}, log.order)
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
		log.attach(context.Background(), engine, 0, nil, nil)
		state := protectedEvidenceState()
		state.TurnUsage = types.TokenUsage{TotalTokens: 7}
		err := engine.streamFinalAnswerToEventBus(
			context.Background(), "topic", state, "sess", emptyMessages())
		require.NoError(t, err)
		require.True(t, state.IsComplete)
		require.Equal(t, 24, state.TurnUsage.TotalTokens, "latest cumulative usage accumulates once")
		require.Equal(t, 1, engine.chatModel.(*mockChat).callCount)
		require.Equal(t, "first"+large, state.FinalAnswer)
		assertProtectedFinalParts(t, log, "first"+large)
		require.Equal(t, 1, completionDoneCount(log.parts))
		require.Greater(t, log.nonDoneParts(), 2)
		require.Equal(t, []string{"answer", "answer", "answer", "answer", "done"}, log.order)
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
		log.attach(context.Background(), engine, 0, nil, nil)
		state := protectedEvidenceState()
		state.TurnUsage = types.TokenUsage{TotalTokens: 7}
		err := engine.streamFinalAnswerToEventBus(
			context.Background(), "topic", state, "sess", emptyMessages())
		require.NoError(t, err)
		require.True(t, state.IsComplete)
		require.Equal(t, 20, state.TurnUsage.TotalTokens)
		require.Equal(t, 1, engine.chatModel.(*mockChat).callCount)
		require.Equal(t, "first"+large+"tail", state.FinalAnswer)
		assertProtectedFinalParts(t, log, "first"+large+"tail")
		require.Equal(t, 1, completionDoneCount(log.parts))
		require.Equal(t, []string{"answer", "answer", "answer", "answer", "answer", "done"}, log.order)
	})
}

func TestFinalSynthesisTailMiddleRejectionStopsWithoutCommit(t *testing.T) {
	large := strings.Repeat("界", 1500)
	chunks := []types.StreamResponse{
		{ResponseType: types.ResponseTypeAnswer, Content: protectedModelPrefix},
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
	log.attach(context.Background(), engine, rejectAt, subscriberErr, nil)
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
	require.Equal(t, []string{"answer", "answer", "rejected", "complete"}, log.order)
	require.Zero(t, completionDoneCount(log.parts))
	// Each rune is three bytes, so 682 runes fit in a 2048-byte publication.
	assertProtectedFinalParts(t, log, protectedDecodedPrefix+strings.Repeat("界", 682))
}

func TestFinalSynthesisTailCancellationInNonFinalPartStopsCommit(t *testing.T) {
	large := strings.Repeat("界", 1500)
	chunks := []types.StreamResponse{
		{ResponseType: types.ResponseTypeAnswer, Content: protectedModelPrefix},
		{
			ResponseType: types.ResponseTypeAnswer, Content: large, Done: true, FinishReason: "stop",
			Usage: &types.TokenUsage{TotalTokens: 23},
		},
	}
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	engine := newProtectedEvidenceEngine(t, chunks)
	log := &protectedFinalLog{}
	log.attach(parent, engine, 0, nil, func(part protectedFinalPart, call int) {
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
	require.Equal(t, []string{"answer", "answer"}, log.order)
	require.Equal(t, 1, engine.chatModel.(*mockChat).callCount)
}

func TestFinalSynthesisDoneCancellationKeepsCommittedSuccess(t *testing.T) {
	large := strings.Repeat("界", 1500)
	chunks := []types.StreamResponse{
		{ResponseType: types.ResponseTypeAnswer, Content: protectedModelPrefix},
		{
			ResponseType: types.ResponseTypeAnswer, Content: large, Done: true, FinishReason: "stop",
			Usage: &types.TokenUsage{TotalTokens: 23},
		},
	}
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	engine := newProtectedEvidenceEngine(t, chunks)
	log := &protectedFinalLog{}
	log.attach(parent, engine, 0, nil, func(part protectedFinalPart, call int) {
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
	require.ErrorIs(t, parent.Err(), context.Canceled)
	require.Equal(t, protectedDecodedPrefix+large, state.FinalAnswer)
	assertProtectedFinalParts(t, log, protectedDecodedPrefix+large)
	require.Equal(t, []string{"answer", "answer", "answer", "references", "done"}, log.order)
}
