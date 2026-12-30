package session

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/middleware"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type streamProofMessages struct {
	interfaces.MessageService
	mu                    sync.Mutex
	row                   *types.Message
	gets, updates, clears int
	order                 *[]string
	onGet                 func(int)
	readErr               error
	finalizeCalls         int
	finalizeSession       string
	finalizeID            string
	finalizeRequest       string
	finalizePayloads      [][]byte
	finalizeErr           error
	messageUpdates        int
}

func (s *streamProofMessages) GetMessageStreamAuth(context.Context, string, string) (*types.Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gets++
	if s.readErr != nil {
		return nil, s.readErr
	}
	if s.onGet != nil {
		s.onGet(s.gets)
	}
	projection := *s.row
	projection.ExecutionContext.KnowledgeScope = s.row.ExecutionContext.KnowledgeScope.Clone()
	projection.ExecutionContext.KnowledgeEvidence = cloneEvidenceReferences(s.row.ExecutionContext.KnowledgeEvidence)
	projection.KnowledgeReferences = cloneEvidenceReferences(s.row.KnowledgeReferences)
	return &projection, nil
}

func (s *streamProofMessages) UpdatePendingMessageEvidence(
	_ context.Context, _, _ string, refs types.References,
) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.row.IsCompleted {
		return access.ErrForbidden
	}
	s.updates++
	*s.order = append(*s.order, "proof")
	s.row.ExecutionContext.KnowledgeEvidence = cloneEvidenceReferences(refs)
	s.row.ExecutionContext.KnowledgeEvidenceVerified = true
	return nil
}

func (s *streamProofMessages) ClearMessageEvidence(context.Context, string, string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clears++
	if s.row.IsCompleted {
		return nil
	}
	s.row.IsCompleted = true
	s.row.ExecutionContext.KnowledgeEvidenceVerified = false
	s.row.ExecutionContext.KnowledgeEvidence = nil
	return nil
}

func (s *streamProofMessages) FinalizeMessageFailure(
	_ context.Context, sessionID, messageID, requestID string, payload []byte,
) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.finalizeCalls++
	s.finalizeSession, s.finalizeID, s.finalizeRequest = sessionID, messageID, requestID
	s.finalizePayloads = append(s.finalizePayloads, append([]byte(nil), payload...))
	if s.finalizeErr != nil {
		return s.finalizeErr
	}
	var terminal types.MessageExecutionTerminal
	if err := json.Unmarshal(payload, &terminal); err != nil {
		return err
	}
	s.row.IsCompleted = true
	s.row.ExecutionContext.ExecutionTerminal = types.NormalizeMessageExecutionTerminal(&terminal)
	if s.row.Usage == nil && s.row.ExecutionContext.ExecutionTerminal.Usage != nil {
		s.row.Usage = types.CloneUsage(s.row.ExecutionContext.ExecutionTerminal.Usage)
	}
	return nil
}

func (s *streamProofMessages) UpdateMessage(_ context.Context, message *types.Message) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.messageUpdates++
	s.row.IsCompleted = message.IsCompleted
	s.row.Content = message.Content
	s.row.ExecutionContext = message.ExecutionContext
	return nil
}

type streamProofKBs struct{ *webScopeKBs }

func (s streamProofKBs) GetKnowledgeBaseByIDOnly(_ context.Context, id string) (*types.KnowledgeBase, error) {
	if kb := s.byID[id]; kb != nil {
		return kb, nil
	}
	return nil, access.ErrNotFound
}

type streamProofDocuments struct {
	interfaces.KnowledgeService
	row *types.Knowledge
}

func (s streamProofDocuments) GetKnowledgeByIDOnly(_ context.Context, id string) (*types.Knowledge, error) {
	if s.row.ID != id {
		return nil, access.ErrNotFound
	}
	return s.row, nil
}

type streamProofEvents struct {
	stubStreamManager
	order *[]string
}

func (s *streamProofEvents) AppendEvent(_ context.Context, _, _ string, e interfaces.StreamEvent) error {
	*s.order = append(*s.order, "append")
	s.events = append(s.events, e)
	return nil
}

func scopedStreamFixture(t *testing.T) (*Handler, context.Context, *sseStreamContext,
	*streamProofMessages, *streamProofEvents, *types.User, types.References,
) {
	t.Helper()
	h, kbs := webScopeFixture()
	h.knowledgebaseService = streamProofKBs{kbs}
	doc := &types.Knowledge{
		ID: "doc-b", KnowledgeBaseID: "kb-b1", TenantID: 2,
		UpdatedAt: time.Date(2026, 12, 15, 1, 0, 0, 0, time.UTC),
	}
	h.knowledgeService = streamProofDocuments{row: doc}
	ctx := webPrincipalContext("user-a", 1, types.TenantRoleOwner)
	selection := &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces}
	ws, err := h.webWorkspaceAccess.Resolve(ctx, selection)
	require.NoError(t, err)
	ctx, err = ws.Context(ctx)
	require.NoError(t, err)
	row := &types.Message{
		ID: "m", SessionID: "s", RequestID: "r", Role: "assistant",
		ExecutionContext: types.MessageExecutionContext{KnowledgeScope: selection.Clone()},
	}
	var order []string
	messages := &streamProofMessages{row: row, order: &order}
	manager := &streamProofEvents{order: &order}
	h.messageService, h.streamManager, h.sessionService = messages, manager, &stubSessionService{}
	assistant := *row
	stream := &sseStreamContext{assistantMessage: &assistant, asyncCtx: ctx}
	refs := types.References{{
		KnowledgeID: doc.ID, KnowledgeBaseID: doc.KnowledgeBaseID,
		Metadata: map[string]string{"tenant_id": "2", "web_source_updated_at": doc.UpdatedAt.Format(time.RFC3339Nano)},
	}}
	user := h.webWorkspaceAccess.Users.(*webScopeUsers).users["user-a"]
	return h, ctx, stream, messages, manager, user, refs
}

func TestScopedStreamProducerPersistsBeforeAppendAndSealsLateWriters(t *testing.T) {
	h, ctx, stream, messages, base, _, refs := scopedStreamFixture(t)
	wrapped := &scopedProofStreamManager{StreamManager: base, handler: h, stream: stream, tenant: 1}
	event := interfaces.StreamEvent{Type: types.ResponseTypeAnswer, Content: "allowed source"}
	require.ErrorIs(t, wrapped.AppendEvent(ctx, "s", "m", event), access.ErrScopedStreamEvidencePending)
	require.Empty(t, base.events)
	require.Zero(t, messages.updates)
	stream.setKnowledgeEvidenceProvider(func(context.Context) (types.References, error) { return refs, nil })
	require.NoError(t, wrapped.AppendEvent(ctx, "s", "m", event))
	require.Equal(t, []string{"proof", "append"}, *messages.order)
	require.NoError(t, wrapped.AppendEvent(ctx, "s", "m", event))
	require.Equal(t, 1, messages.updates, "unchanged closure avoids redundant writes")
	require.NoError(t, messages.ClearMessageEvidence(ctx, "s", "m"))
	require.Error(t, wrapped.AppendEvent(ctx, "s", "m", interfaces.StreamEvent{
		Type: types.ResponseTypeAnswer, Content: "late private source",
	}))
	require.False(t, messages.row.ExecutionContext.KnowledgeEvidenceVerified)
	for _, e := range base.events {
		require.NotContains(t, e.Content, "late private source")
	}
}

func TestScopedStreamProducerRevocationStopsBeforeProtectedAppend(t *testing.T) {
	h, ctx, stream, messages, base, user, refs := scopedStreamFixture(t)
	stream.setKnowledgeEvidenceProvider(func(context.Context) (types.References, error) { return refs, nil })
	wrapped := &scopedProofStreamManager{StreamManager: base, handler: h, stream: stream, tenant: 1}
	require.NoError(t, wrapped.AppendEvent(ctx, "s", "m", interfaces.StreamEvent{
		Type: types.ResponseTypeAnswer, Content: "first",
	}))
	user.IsActive = false
	require.Error(t, wrapped.AppendEvent(ctx, "s", "m", interfaces.StreamEvent{
		Type: types.ResponseTypeAnswer, Content: "revoked",
	}))
	require.True(t, stream.proofSealed)
	require.Positive(t, messages.clears)
	for _, e := range base.events {
		require.NotEqual(t, "revoked", e.Content)
	}
}

func TestScopedStreamLivePollingWithholdsRevokedFrames(t *testing.T) {
	h, ctx, _, messages, base, user, refs := scopedStreamFixture(t)
	messages.row.ExecutionContext.KnowledgeEvidenceVerified = true
	messages.row.ExecutionContext.KnowledgeEvidence = refs
	base.events = []interfaces.StreamEvent{
		{Type: types.ResponseTypeReferences, Data: map[string]interface{}{"references": types.References{}}},
		{Type: types.ResponseTypeAnswer, Content: "private live frame after revoke"},
		{Type: types.ResponseTypeComplete, Done: true},
	}
	messages.onGet = func(n int) {
		if n == 2 {
			user.IsActive = false
		}
	}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
	h.handleAgentEventsForSSE(ctx, c, "s", "m", "r", nil, false, nil)
	require.NotContains(t, w.Body.String(), "private live frame after revoke")
	require.Contains(t, w.Body.String(), scopedStreamRetry)
}

func TestScopedStreamSealedCompletionDoesNotInvokeEvidenceProvider(t *testing.T) {
	message := &types.Message{
		ID: "m", SessionID: "s", Role: "assistant",
		ExecutionContext: types.MessageExecutionContext{KnowledgeScope: &types.KnowledgeScope{
			Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces,
		}},
	}
	stream := &sseStreamContext{assistantMessage: message, proofSealed: true}
	called := false
	stream.setKnowledgeEvidenceProvider(func(context.Context) (types.References, error) {
		called = true
		return types.References{}, nil
	})
	h := &Handler{messageService: &legacySideEffectMessageService{}}
	require.NoError(t, h.completeAssistantMessageWithEvidence(context.Background(), stream, message, "", ""))
	require.False(t, called)
	require.False(t, message.ExecutionContext.KnowledgeEvidenceVerified)
}

func continueScopedFixture(ctx context.Context, t *testing.T, h *Handler, query string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(middleware.ErrorHandler(), func(c *gin.Context) { c.Request = c.Request.WithContext(ctx); c.Next() })
	r.GET("/continue/:session_id", h.ContinueStream)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/continue/s?message_id=m"+query, nil))
	return w
}

func TestScopedStreamReconnectRequiresProofBeforeHeadersAndChecksEveryFrame(t *testing.T) {
	t.Run("pending proof fails before SSE", func(t *testing.T) {
		h, ctx, _, _, base, _, _ := scopedStreamFixture(t)
		base.events = []interfaces.StreamEvent{{Type: types.ResponseTypeAnswer, Content: "unproven private source"}}
		w := continueScopedFixture(ctx, t, h, "")
		require.Equal(t, http.StatusConflict, w.Code)
		require.NotContains(t, w.Header().Get("Content-Type"), "text/event-stream")
		require.NotContains(t, w.Body.String(), "unproven private source")
	})
	t.Run("revoked user cannot discover pending status", func(t *testing.T) {
		h, ctx, _, _, _, user, _ := scopedStreamFixture(t)
		user.IsActive = false
		w := continueScopedFixture(ctx, t, h, "")
		require.Equal(t, http.StatusForbidden, w.Code)
	})
	t.Run("proven pending replay and per frame revoke", func(t *testing.T) {
		h, ctx, _, messages, base, user, refs := scopedStreamFixture(t)
		messages.row.ExecutionContext.KnowledgeEvidenceVerified = true
		messages.row.ExecutionContext.KnowledgeEvidence = refs
		base.events = []interfaces.StreamEvent{
			{Type: types.ResponseTypeReferences, Data: map[string]interface{}{"references": types.References{}}},
			{Type: types.ResponseTypeAnswer, Content: "must never replay after revocation"},
			{Type: types.ResponseTypeComplete, Done: true},
		}
		messages.onGet = func(n int) {
			if n == 3 {
				user.IsActive = false
			}
		}
		w := continueScopedFixture(ctx, t, h, "")
		require.Equal(t, http.StatusOK, w.Code)
		require.NotContains(t, w.Body.String(), "must never replay after revocation")
		require.Contains(t, w.Body.String(), scopedStreamRetry)
	})
	t.Run("completed scoped replay never creates public signed links", func(t *testing.T) {
		h, ctx, _, messages, base, _, refs := scopedStreamFixture(t)
		messages.row.IsCompleted = true
		messages.row.ExecutionContext.KnowledgeEvidenceVerified = true
		messages.row.ExecutionContext.KnowledgeEvidence = refs
		h.fileService = &stubResourceFileService{}
		base.events = []interfaces.StreamEvent{
			{Type: types.ResponseTypeAnswer, Content: "allowed " + testResourceHandle},
			{Type: types.ResponseTypeComplete, Done: true},
		}
		w := continueScopedFixture(ctx, t, h, "&resource_urls=public")
		require.Equal(t, http.StatusOK, w.Code)
		require.Contains(t, w.Body.String(), testResourceHandle)
		require.False(t, strings.Contains(w.Body.String(), "cdn.example.com"))
	})
}

func TestScopedStreamCompletedProducerCannotAppendOrClearFinalProof(t *testing.T) {
	h, ctx, stream, messages, base, _, refs := scopedStreamFixture(t)
	stream.setKnowledgeEvidenceProvider(func(context.Context) (types.References, error) { return refs, nil })
	wrapped := &scopedProofStreamManager{StreamManager: base, handler: h, stream: stream, tenant: 1}
	require.NoError(t, wrapped.AppendEvent(ctx, "s", "m", interfaces.StreamEvent{Type: types.ResponseTypeAnswer}))
	messages.row.IsCompleted = true
	require.Error(t, wrapped.AppendEvent(ctx, "s", "m", interfaces.StreamEvent{
		Type: types.ResponseTypeAnswer, Content: "late source before completion event",
	}))
	require.Zero(t, messages.clears)
	require.NoError(t, wrapped.AppendEvent(ctx, "s", "m", interfaces.StreamEvent{Type: types.ResponseTypeComplete}))
	require.True(t, stream.proofFinished)
	require.Error(t, wrapped.AppendEvent(ctx, "s", "m", interfaces.StreamEvent{Type: types.ResponseTypeAnswer}))
	require.Error(t, wrapped.AppendEvent(ctx, "s", "m", interfaces.StreamEvent{Type: types.ResponseTypeError}))
	require.Zero(t, messages.clears)
	require.NoError(t, wrapped.AppendEvent(ctx, "s", "m", interfaces.StreamEvent{Type: types.ResponseTypeSessionTitle}))
	require.Len(t, base.events, 3)
	require.True(t, messages.row.ExecutionContext.KnowledgeEvidenceVerified)
}

func TestScopedUserMessageResourceRestrictionDoesNotGrantKnowledgeScope(t *testing.T) {
	for _, strict := range []bool{false, true} {
		t.Run(map[bool]string{false: "legacy", true: "scoped"}[strict], func(t *testing.T) {
			service := &steerPersistingMessageStub{}
			h := &Handler{messageService: service}
			ctx := context.Background()
			if strict {
				ctx = context.WithValue(ctx, types.WebWorkspaceAccessContextKey, true)
			}
			row, err := h.createUserMessage(ctx, "s", "own input", "r", nil,
				types.MessageImages{{URL: "resource://own-upload"}}, nil, "web", nil)
			require.NoError(t, err)
			require.Equal(t, strict, row.ExecutionContext.AuthenticatedResources)
			require.Nil(t, row.ExecutionContext.KnowledgeScope)
		})
	}
}

func TestScopedStreamReadFailureWithholdsWithoutClearingFinalEvidence(t *testing.T) {
	h, ctx, stream, messages, base, _, refs := scopedStreamFixture(t)
	messages.row.IsCompleted = true
	messages.row.ExecutionContext.KnowledgeEvidenceVerified = true
	messages.row.ExecutionContext.KnowledgeEvidence = refs
	messages.readErr = errors.New("transient proof store failure")
	stream.setKnowledgeEvidenceProvider(func(context.Context) (types.References, error) { return refs, nil })
	wrapped := &scopedProofStreamManager{StreamManager: base, handler: h, stream: stream, tenant: 1}
	require.Error(t, wrapped.AppendEvent(ctx, "s", "m", interfaces.StreamEvent{Type: types.ResponseTypeAnswer}))
	require.Zero(t, messages.clears)
	require.Zero(t, messages.updates)
	require.Empty(t, base.events)
	require.True(t, messages.row.ExecutionContext.KnowledgeEvidenceVerified)
}

func newScopedFailureStream(
	t *testing.T, tenant uint64,
) (*Handler, context.Context, *sseStreamContext, *streamProofMessages, *streamProofEvents, types.References) {
	t.Helper()
	h, ctx, stream, messages, base, _, refs := scopedStreamFixture(t)
	stream.setKnowledgeEvidenceProvider(func(context.Context) (types.References, error) { return refs, nil })
	streamCtx := context.WithValue(ctx, types.TenantIDContextKey, tenant)
	streamCtx = context.WithValue(streamCtx, types.SessionTenantIDContextKey, tenant)
	stream.asyncCtx = streamCtx
	wrapped := &scopedProofStreamManager{StreamManager: base, handler: h, stream: stream, tenant: tenant}
	h.streamManager = wrapped
	stream.streamHandler = h.setupStreamHandler(
		streamCtx, "s", "m", "r", tenant, time.Now(), stream.assistantMessage, event.NewEventBus(),
	)
	stream.streamHandler.streamContext = stream
	stream.streamHandler.streamManager = wrapped
	return h, streamCtx, stream, messages, base, refs
}

func TestWebScopedStreamErrorSealDeferPersistsFailureAndLateSuccessCannotOverride(t *testing.T) {
	h, ctx, stream, messages, base, _ := newScopedFailureStream(t, 1)
	assistant := stream.assistantMessage
	assistant.Usage = &types.TokenUsage{PromptTokens: 120, CompletionTokens: 30, TotalTokens: 150}

	require.NoError(t, stream.streamHandler.streamManager.AppendEvent(ctx, "s", "m", interfaces.StreamEvent{
		Type: types.ResponseTypeAnswer, Content: "partial private source",
	}))
	errEvent := event.Event{
		ID: "err-1", Type: event.EventError, SessionID: "s",
		Data: event.ErrorData{
			Stage: "agent_execution", ErrorCode: "deadline_exceeded",
			StopReason: "retrieval_deadline", DeadlineOrigin: "retrieval_child",
			Error: "raw provider detail",
		},
	}
	require.NoError(t, stream.streamHandler.handleError(ctx, errEvent))
	require.NoError(t, stream.streamHandler.handleError(ctx, errEvent), "duplicate error must be a no-op")
	require.True(t, stream.proofSealed)
	terminal := stream.getFailureTerminal()
	require.NotNil(t, terminal)
	require.Equal(t, "deadline_exceeded", terminal.Code)
	require.Equal(t, "retrieval_deadline", terminal.StopReason)
	require.Equal(t, "retrieval_child", terminal.DeadlineOrigin)
	require.Equal(t, 1, messages.clears, "the scoped error seal clears proof once")

	// Late success chunks and a late completion without failure metadata must
	// not turn a sealed failed leaf into a successful answer.
	require.NoError(t, stream.streamHandler.handleFinalAnswer(ctx, event.Event{
		ID: "late-answer", Type: event.EventAgentFinalAnswer, SessionID: "s",
		Data: event.AgentFinalAnswerData{Content: "late answer", Done: true},
	}))
	require.NoError(t, stream.streamHandler.handleComplete(ctx, event.Event{
		ID: "late-complete", Type: event.EventAgentComplete, SessionID: "s",
		Data: event.AgentCompleteData{
			MessageID: "m", FinalAnswer: "late full answer", TotalSteps: 4, Failure: nil,
		},
	}))
	require.Empty(t, assistant.Content)
	require.True(t, assistant.IsCompleted)
	require.NotNil(t, assistant.ExecutionContext.ExecutionTerminal)
	require.Equal(t, "deadline_exceeded", assistant.ExecutionContext.ExecutionTerminal.Code)
	require.NotNil(t, stream.streamHandler.completionEvent)
	completeFailure, ok := stream.streamHandler.completionEvent.Data["failure"].(*types.MessageExecutionTerminal)
	require.True(t, ok)
	require.Equal(t, "deadline_exceeded", completeFailure.Code)
	require.Equal(t, "retrieval_deadline", completeFailure.StopReason)
	eventsBeforeCompletion := len(base.events)
	proofUpdatesBeforeCompletion := messages.updates
	for _, e := range base.events {
		require.NotContains(t, e.Content, "late answer")
		require.NotContains(t, e.Content, "late full answer")
		require.NotContains(t, e.Content, "raw provider detail")
	}

	h.completeStreamAssistantMessage(ctx, stream, "", "")
	require.Equal(t, 1, messages.finalizeCalls, "defer persists sealed failure once")
	require.Equal(t, "s", messages.finalizeSession)
	require.Equal(t, "m", messages.finalizeID)
	require.Equal(t, "r", messages.finalizeRequest)
	require.Contains(t, string(messages.finalizePayloads[0]), `"code":"deadline_exceeded"`)
	require.Contains(t, string(messages.finalizePayloads[0]), `"usage":{"prompt_tokens":120`)
	require.Equal(t, 150, messages.row.Usage.TotalTokens)
	require.Empty(t, messages.row.Content, "sealed failure never reopens answer content")
	require.False(t, messages.row.ExecutionContext.KnowledgeEvidenceVerified)
	require.Nil(t, messages.row.ExecutionContext.KnowledgeEvidence)
	require.Equal(t, proofUpdatesBeforeCompletion, messages.updates,
		"failure persistence never runs the ordinary success update")
	require.Zero(t, messages.messageUpdates, "failure persistence never writes through ordinary message update")
	require.Equal(t, eventsBeforeCompletion, len(base.events),
		"sealed completion does not publish a success completion")
}

func TestWebScopedStreamSealedDeferWithoutTerminalPersistsExecutionError(t *testing.T) {
	h, ctx, stream, messages, _, _ := newScopedFailureStream(t, 1)
	// Seal without a terminal, as an interrupted stream would leave it.
	require.NoError(t, messages.ClearMessageEvidence(ctx, "s", "m"))
	stream.proofSealed = true
	providerCalls := 0
	stream.setKnowledgeEvidenceProvider(func(context.Context) (types.References, error) {
		providerCalls++
		return types.References{}, nil
	})
	h.completeStreamAssistantMessage(ctx, stream, "", "")
	require.Zero(t, providerCalls, "sealed completion never invokes a success proof provider")
	require.Equal(t, 1, messages.finalizeCalls)
	require.Contains(t, string(messages.finalizePayloads[0]), `"code":"execution_error"`)
	require.Contains(t, string(messages.finalizePayloads[0]), `"state":"failed"`)
	require.Zero(t, messages.updates)
}

func TestWebScopedStreamRevocationFinalizesAccessDeniedOnDefer(t *testing.T) {
	h, ctx, stream, messages, base, _, refs := scopedStreamFixture(t)
	stream.setKnowledgeEvidenceProvider(func(context.Context) (types.References, error) { return refs, nil })
	streamCtx := context.WithValue(ctx, types.TenantIDContextKey, uint64(1))
	streamCtx = context.WithValue(streamCtx, types.SessionTenantIDContextKey, uint64(1))
	stream.asyncCtx = streamCtx
	wrapped := &scopedProofStreamManager{StreamManager: base, handler: h, stream: stream, tenant: 1}
	h.streamManager = wrapped
	stream.streamHandler = h.setupStreamHandler(
		streamCtx, "s", "m", "r", 1, time.Now(), stream.assistantMessage, event.NewEventBus(),
	)
	stream.streamHandler.streamContext = stream
	stream.streamHandler.streamManager = wrapped
	require.NoError(t, wrapped.AppendEvent(ctx, "s", "m", interfaces.StreamEvent{
		Type: types.ResponseTypeAnswer, Content: "allowed before revocation",
	}))
	user := h.webWorkspaceAccess.Users.(*webScopeUsers).users["user-a"]
	user.IsActive = false
	require.ErrorIs(t, wrapped.AppendEvent(ctx, "s", "m", interfaces.StreamEvent{
		Type: types.ResponseTypeAnswer, Content: "revoked private source",
	}), access.ErrForbidden)
	require.True(t, stream.proofSealed)
	terminal := stream.getFailureTerminal()
	require.NotNil(t, terminal)
	require.Equal(t, "access_denied", terminal.Code)
	require.Equal(t, "access_denied", terminal.StopReason)

	h.completeStreamAssistantMessage(streamCtx, stream, "", "")
	require.Equal(t, 1, messages.finalizeCalls)
	require.Contains(t, string(messages.finalizePayloads[0]), `"code":"access_denied"`)
	require.NotContains(t, string(messages.finalizePayloads[0]), "revoked private source")
	for _, e := range base.events {
		require.NotContains(t, e.Content, "revoked private source")
	}
}

func TestWebScopedStreamParentCancelStopFinalizesCancelledTerminal(t *testing.T) {
	h, ctx, stream, messages, base, _ := newScopedFailureStream(t, 1)
	require.NoError(t, stream.streamHandler.streamManager.AppendEvent(ctx, "s", "m", interfaces.StreamEvent{
		Type: "stop",
	}))
	require.True(t, stream.proofSealed)
	terminal := stream.getFailureTerminal()
	require.NotNil(t, terminal)
	require.Equal(t, "cancelled", terminal.Code)
	require.Equal(t, "parent_cancelled", terminal.StopReason)
	require.Equal(t, "parent", terminal.DeadlineOrigin)
	// A later generic error must not replace the first cancellation terminal.
	require.NoError(t, stream.streamHandler.handleError(ctx, event.Event{
		ID: "late-err", Type: event.EventError, SessionID: "s",
		Data: event.ErrorData{Stage: "agent_execution", ErrorCode: "execution_error"},
	}))
	require.Equal(t, "cancelled", stream.getFailureTerminal().Code)
	h.completeStreamAssistantMessage(ctx, stream, "", "")
	require.Equal(t, 1, messages.finalizeCalls)
	require.Contains(t, string(messages.finalizePayloads[0]), `"code":"cancelled"`)
	require.Contains(t, string(messages.finalizePayloads[0]), `"stop_reason":"parent_cancelled"`)
	require.NotEmpty(t, base.events)
}

func TestWebVerifiedCompletedAnswerRejectsLateError(t *testing.T) {
	streams := &capturingStreamManager{}
	message := &types.Message{
		ID: "m", SessionID: "s", Role: "assistant", IsCompleted: true,
		ExecutionContext: types.MessageExecutionContext{KnowledgeEvidenceVerified: true},
	}
	h := NewAgentStreamHandler(
		context.Background(), "s", "m", "r", 1, time.Now(), message, streams, nil, nil, nil, nil,
	)
	require.NoError(t, h.handleError(context.Background(), event.Event{
		ID: "late-error", Type: event.EventError, SessionID: "s",
		Data: event.ErrorData{Stage: "agent_execution", ErrorCode: "execution_error", Error: "late failure"},
	}))
	require.Empty(t, streams.events, "late error after verified success must not emit")
	require.Nil(t, h.failureTerminal)
	require.Nil(t, message.ExecutionContext.ExecutionTerminal)
}

// --- coverage timeout seal keeps fail-closed and never reports access_denied ---

func TestWebScopedStreamCoverageTimeoutSealPersistsCauseAndCounters(t *testing.T) {
	h, ctx, stream, messages, base, _ := newScopedFailureStream(t, 1)
	assistant := stream.assistantMessage
	assistant.Usage = &types.TokenUsage{PromptTokens: 120, CompletionTokens: 30, TotalTokens: 150}
	stream.setKnowledgeEvidenceProvider(func(context.Context) (types.References, error) {
		return nil, access.NewWebKnowledgeCoverageTimeoutError(context.DeadlineExceeded)
	})
	// A non-source-free frame (tool result / answer progress) asks for proof;
	// the scope is already coverage-timed-out, so the proof cannot be produced.
	require.ErrorIs(t, stream.streamHandler.streamManager.AppendEvent(ctx, "s", "m", interfaces.StreamEvent{
		Type: types.ResponseTypeToolResult, Content: "partial tool output",
	}), access.ErrForbidden)
	require.True(t, stream.proofSealed)
	require.Equal(t, 1, messages.clears)

	// failLocked cancels asyncCtx; the engine then reports context canceled.
	// The sealed coverage-cause must survive and the generic cancel must not
	// overwrite it with access_denied or parent_cancelled.
	require.NoError(t, stream.streamHandler.handleError(ctx, event.Event{
		ID: "err-chain", Type: event.EventError, SessionID: "s",
		Data: event.ErrorData{
			Stage: "agent_execution", ErrorCode: "cancelled",
			StopReason: "parent_cancelled", DeadlineOrigin: "parent",
			Error: "context canceled",
		},
	}))
	terminal := stream.getFailureTerminal()
	require.NotNil(t, terminal)
	require.Equal(t, "coverage_timeout", terminal.Code)
	require.Equal(t, "coverage_timeout", terminal.StopReason)
	require.Equal(t, "web_search_budget", terminal.DeadlineOrigin)
	require.NotEqual(t, "access_denied", terminal.Code)

	h.completeStreamAssistantMessage(ctx, stream, "", "")
	require.Equal(t, 1, messages.finalizeCalls)
	payload := string(messages.finalizePayloads[0])
	require.Contains(t, payload, `"code":"coverage_timeout"`)
	require.Contains(t, payload, `"stop_reason":"coverage_timeout"`)
	require.NotContains(t, payload, `"code":"access_denied"`)
	require.NotContains(t, payload, `"stop_reason":"parent_cancelled"`)
	require.Empty(t, messages.row.Content, "sealed failure never reopens answer content")
	require.False(t, messages.row.ExecutionContext.KnowledgeEvidenceVerified)
	require.Nil(t, messages.row.ExecutionContext.KnowledgeEvidence)
	require.Zero(t, messages.updates)
	require.Zero(t, messages.messageUpdates)
	_ = base
}

func TestWebScopedStreamCoverageTimeoutKeepsRealCountersFromFailedRound(t *testing.T) {
	h, ctx, stream, messages, _, _ := newScopedFailureStream(t, 1)
	assistant := stream.assistantMessage
	assistant.Usage = &types.TokenUsage{PromptTokens: 120, CompletionTokens: 30, TotalTokens: 150}
	stream.setKnowledgeEvidenceProvider(func(context.Context) (types.References, error) {
		return nil, access.NewWebKnowledgeCoverageTimeoutError(context.DeadlineExceeded)
	})
	// The round executed one step with two tool calls lasting ~31s before the
	// strict search budget expired; the error event carries the safe counters.
	require.NoError(t, stream.streamHandler.handleError(ctx, event.Event{
		ID: "err-counters", Type: event.EventError, SessionID: "s",
		Data: event.ErrorData{
			Stage: "agent_execution", ErrorCode: "coverage_timeout",
			StopReason: "coverage_timeout", DeadlineOrigin: "web_search_budget",
			TotalSteps: 1, ToolCalls: 2, DurationMs: 31412,
			Error: "authorized knowledge coverage timed out; retry this question with a narrower scope",
		},
	}))
	require.True(t, stream.proofSealed)
	terminal := stream.getFailureTerminal()
	require.NotNil(t, terminal)
	require.Equal(t, 1, terminal.TotalSteps)
	require.Equal(t, 2, terminal.ToolCalls)
	require.EqualValues(t, 31412, terminal.DurationMs)

	h.completeStreamAssistantMessage(ctx, stream, "", "")
	require.Equal(t, 1, messages.finalizeCalls)
	payload := string(messages.finalizePayloads[0])
	require.Contains(t, payload, `"code":"coverage_timeout"`)
	require.Contains(t, payload, `"total_steps":1`)
	require.Contains(t, payload, `"tool_calls":2`)
	require.Contains(t, payload, `"duration_ms":31412`)
	require.NotContains(t, payload, `"tool_calls":0`)
	require.Empty(t, messages.row.Content, "sealed failure never reopens answer content")
	require.Empty(t, messages.row.KnowledgeReferences)
}

func TestWebScopedStreamAccessDeniedStillClassifiedAsAccessDenied(t *testing.T) {
	h, ctx, stream, messages, _, _ := newScopedFailureStream(t, 1)
	stream.setKnowledgeEvidenceProvider(func(context.Context) (types.References, error) {
		return nil, access.ErrForbidden
	})
	require.ErrorIs(t, stream.streamHandler.streamManager.AppendEvent(ctx, "s", "m", interfaces.StreamEvent{
		Type: types.ResponseTypeAnswer, Content: "must not leak",
	}), access.ErrForbidden)
	require.True(t, stream.proofSealed)
	terminal := stream.getFailureTerminal()
	require.NotNil(t, terminal)
	require.Equal(t, "access_denied", terminal.Code)
	require.Equal(t, "access_denied", terminal.StopReason)

	h.completeStreamAssistantMessage(ctx, stream, "", "")
	require.Equal(t, 1, messages.finalizeCalls)
	require.Contains(t, string(messages.finalizePayloads[0]), `"code":"access_denied"`)
	require.NotContains(t, string(messages.finalizePayloads[0]), "must not leak")
}

// --- P2-2: bare context deadline from frame checks/DB must not be attributed
// to web_search_budget -------------------------------------------------------

func TestScopedStreamFailLockedBareDeadlineIsNotWebSearchBudget(t *testing.T) {
	for _, tc := range []struct {
		name string
		// produce triggers failLocked with a bare context deadline (not a
		// strict Web coverage timeout sentinel).
		produce func(t *testing.T, ctx context.Context, stream *sseStreamContext,
			messages *streamProofMessages, wrapped *scopedProofStreamManager)
	}{
		{
			name: "frame check bare deadline on live recheck",
			produce: func(_ *testing.T, _ context.Context, _ *sseStreamContext,
				messages *streamProofMessages, _ *scopedProofStreamManager,
			) {
				// First reads succeed (proof persisted); the late live check
				// read fails with a bare deadline, reaching failLocked.
				// GetMessageStreamAuth checks readErr before calling onGet, so
				// the error set after read #2 surfaces on the live frame check
				// read (#3) and reaches failLocked.
				messages.onGet = func(n int) {
					if n >= 2 {
						messages.readErr = context.DeadlineExceeded
					}
				}
			},
		},
		{
			name: "evidence provider bare deadline",
			produce: func(_ *testing.T, _ context.Context, stream *sseStreamContext,
				_ *streamProofMessages, _ *scopedProofStreamManager,
			) {
				stream.setKnowledgeEvidenceProvider(func(context.Context) (types.References, error) {
					return nil, context.DeadlineExceeded
				})
			},
		},
		{
			name: "failLocked direct bare deadline cause",
			produce: func(t *testing.T, ctx context.Context, _ *sseStreamContext,
				messages *streamProofMessages, wrapped *scopedProofStreamManager,
			) {
				// Call failLocked directly with a bare deadline cause: this is
				// the exact frame-check/DB-read shape P2-2 describes.
				err := wrapped.failLocked(ctx, "s", "m", messages, context.DeadlineExceeded)
				require.ErrorIs(t, err, access.ErrForbidden)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, ctx, stream, messages, base, _ := newScopedFailureStream(t, 1)
			wrapped, _ := stream.streamHandler.streamManager.(*scopedProofStreamManager)
			require.NotNil(t, wrapped)
			tc.produce(t, ctx, stream, messages, wrapped)
			if !stream.proofSealed {
				require.ErrorIs(t, stream.streamHandler.streamManager.AppendEvent(ctx, "s", "m",
					interfaces.StreamEvent{Type: types.ResponseTypeToolResult, Content: "tool output"}),
					access.ErrForbidden)
			}
			require.True(t, stream.proofSealed)
			terminal := stream.getFailureTerminal()
			require.NotNil(t, terminal)
			require.NotEqual(t, "coverage_timeout", terminal.Code,
				"a bare context deadline is not a strict Web coverage timeout")
			require.Equal(t, "access_denied", terminal.Code)
			require.NotEqual(t, "web_search_budget", terminal.DeadlineOrigin)

			h.completeStreamAssistantMessage(ctx, stream, "", "")
			require.Equal(t, 1, messages.finalizeCalls)
			payload := string(messages.finalizePayloads[0])
			require.NotContains(t, payload, `"code":"coverage_timeout"`)
			require.NotContains(t, payload, `"deadline_origin":"web_search_budget"`)
			require.Contains(t, payload, `"code":"access_denied"`)
			_ = base
		})
	}
}

// --- P2-3: persistFailureTerminal merges cause fields as one consistent pair --

func TestPersistFailureTerminalSealedAccessDeniedClearsStaleDeadlineOrigin(t *testing.T) {
	h, ctx, stream, messages, _, _ := newScopedFailureStream(t, 1)
	assistant := stream.assistantMessage
	assistant.Usage = &types.TokenUsage{PromptTokens: 10, CompletionTokens: 2, TotalTokens: 12}
	stream.setFailureTerminal(&types.MessageExecutionTerminal{
		State: types.MessageExecutionTerminalStateFailed, Code: "access_denied",
		Stage: "agent_execution", StopReason: "access_denied",
	})
	// A prior error event carried a coverage_timeout with a stale deadline origin.
	stream.streamHandler.failureTerminal = &types.MessageExecutionTerminal{
		State: types.MessageExecutionTerminalStateFailed, Code: "coverage_timeout",
		Stage: "agent_execution", StopReason: "coverage_timeout",
		DeadlineOrigin: "web_search_budget",
	}
	h.completeStreamAssistantMessage(ctx, stream, "", "")
	require.Equal(t, 1, messages.finalizeCalls)
	var got types.MessageExecutionTerminal
	require.NoError(t, json.Unmarshal(messages.finalizePayloads[0], &got))
	require.Equal(t, "access_denied", got.Code)
	require.Equal(t, "access_denied", got.StopReason)
	require.NotEqual(t, "web_search_budget", got.DeadlineOrigin,
		"an access_denied terminal must not keep a stale web_search_budget origin")
	require.Equal(t, "none", got.DeadlineOrigin)
}

func TestPersistFailureTerminalSealedCancelKeepsPairedStopReason(t *testing.T) {
	h, ctx, stream, messages, _, _ := newScopedFailureStream(t, 1)
	assistant := stream.assistantMessage
	assistant.Usage = &types.TokenUsage{PromptTokens: 10, CompletionTokens: 2, TotalTokens: 12}
	stream.setFailureTerminal(&types.MessageExecutionTerminal{
		State: types.MessageExecutionTerminalStateFailed, Code: "cancelled",
		Stage: "agent_execution", StopReason: "parent_cancelled", DeadlineOrigin: "parent",
	})
	// A deadlined base must not flip Code to deadline_exceeded while keeping
	// StopReason parent_cancelled.
	stream.streamHandler.failureTerminal = &types.MessageExecutionTerminal{
		State: types.MessageExecutionTerminalStateFailed, Code: "deadline_exceeded",
		Stage: "agent_execution", StopReason: "overall_deadline", DeadlineOrigin: "parent",
	}
	h.completeStreamAssistantMessage(ctx, stream, "", "")
	require.Equal(t, 1, messages.finalizeCalls)
	var got types.MessageExecutionTerminal
	require.NoError(t, json.Unmarshal(messages.finalizePayloads[0], &got))
	require.Equal(t, "cancelled", got.Code)
	require.Equal(t, "parent_cancelled", got.StopReason)
	require.Equal(t, "parent", got.DeadlineOrigin)
}

func TestPersistFailureTerminalScopedCauseBeatsGenericDeadline(t *testing.T) {
	h, ctx, stream, messages, _, _ := newScopedFailureStream(t, 1)
	assistant := stream.assistantMessage
	assistant.Usage = &types.TokenUsage{PromptTokens: 10, CompletionTokens: 2, TotalTokens: 12}
	stream.setFailureTerminal(&types.MessageExecutionTerminal{
		State: types.MessageExecutionTerminalStateFailed, Code: "coverage_timeout",
		Stage: "agent_execution", StopReason: "coverage_timeout",
		DeadlineOrigin: "web_search_budget",
	})
	stream.streamHandler.failureTerminal = &types.MessageExecutionTerminal{
		State: types.MessageExecutionTerminalStateFailed, Code: "deadline_exceeded",
		Stage: "agent_execution", StopReason: "overall_deadline", DeadlineOrigin: "parent",
	}
	h.completeStreamAssistantMessage(ctx, stream, "", "")
	require.Equal(t, 1, messages.finalizeCalls)
	var got types.MessageExecutionTerminal
	require.NoError(t, json.Unmarshal(messages.finalizePayloads[0], &got))
	require.Equal(t, "coverage_timeout", got.Code)
	require.Equal(t, "coverage_timeout", got.StopReason)
	require.Equal(t, "web_search_budget", got.DeadlineOrigin)
}
