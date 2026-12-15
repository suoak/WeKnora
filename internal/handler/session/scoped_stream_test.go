package session

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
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
	s.row.IsCompleted = true
	s.row.ExecutionContext.KnowledgeEvidenceVerified = false
	s.row.ExecutionContext.KnowledgeEvidence = nil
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
