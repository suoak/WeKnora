package session

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/middleware"
	"github.com/Tencent/WeKnora/internal/stream"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type stopWireSessionService struct {
	interfaces.SessionService
	session *types.Session
}

func (s *stopWireSessionService) GetOwnedSession(context.Context, string) (*types.Session, error) {
	return s.session, nil
}

func (s *stopWireSessionService) GetSession(context.Context, string) (*types.Session, error) {
	return s.session, nil
}

type stopWireMessageService struct {
	interfaces.MessageService
	row *types.Message
}

func (s *stopWireMessageService) GetMessage(
	_ context.Context, _, messageID string,
) (*types.Message, error) {
	row := *s.row
	row.ID = messageID
	return &row, nil
}

func (s *stopWireMessageService) UpdateMessage(_ context.Context, message *types.Message) error {
	s.row.IsCompleted = message.IsCompleted
	s.row.ExecutionContext = message.ExecutionContext
	return nil
}

type stopWireStreamManager struct {
	interfaces.StreamManager
	memory *stream.MemoryStreamManager
}

func (m *stopWireStreamManager) AppendEvent(
	ctx context.Context, sessionID, messageID string, event interfaces.StreamEvent,
) error {
	return m.memory.AppendEvent(ctx, sessionID, messageID, event)
}

func (m *stopWireStreamManager) GetEvents(
	ctx context.Context, sessionID, messageID string, fromOffset int,
) ([]interfaces.StreamEvent, int, error) {
	return m.memory.GetEvents(ctx, sessionID, messageID, fromOffset)
}

func postStopSession(t *testing.T, h *Handler, tenant uint64) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	r := gin.New()
	r.Use(middleware.ErrorHandler(), func(c *gin.Context) {
		c.Set(types.TenantIDContextKey.String(), tenant)
		c.Next()
	})
	r.POST("/sessions/:session_id/stop", h.StopSession)
	req := httptest.NewRequest(http.MethodPost, "/sessions/s/stop",
		strings.NewReader(`{"message_id":"m"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	return w
}

func newStopWireHandler(t *testing.T, scoped bool) (*Handler, *stream.MemoryStreamManager) {
	t.Helper()
	memory := stream.NewMemoryStreamManager()
	manager := &stopWireStreamManager{memory: memory}
	message := &types.Message{ID: "m", SessionID: "s", RequestID: "r", Role: "assistant"}
	if scoped {
		message.ExecutionContext.KnowledgeScope = &types.KnowledgeScope{
			Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces,
		}
	}
	h := &Handler{
		sessionService: &stopWireSessionService{
			session: &types.Session{ID: "s", TenantID: 1, UserID: "user-a"},
		},
		messageService: &stopWireMessageService{row: message},
		streamManager:  manager,
	}
	if scoped {
		h.messageService = &stopWireEvidenceMessageService{
			stopWireMessageService: h.messageService.(*stopWireMessageService),
		}
	}
	return h, memory
}

type stopWireEvidenceMessageService struct {
	*stopWireMessageService
}

func (s *stopWireEvidenceMessageService) GetMessageStreamAuth(
	ctx context.Context, sessionID, messageID string,
) (*types.Message, error) {
	return s.GetMessage(ctx, sessionID, messageID)
}

func (s *stopWireEvidenceMessageService) UpdatePendingMessageEvidence(
	context.Context, string, string, types.References,
) error {
	return nil
}

func (s *stopWireEvidenceMessageService) ClearMessageEvidence(context.Context, string, string) error {
	s.row.IsCompleted = true
	s.row.ExecutionContext.KnowledgeEvidenceVerified = false
	s.row.ExecutionContext.KnowledgeEvidence = nil
	return nil
}

func stopFramesFromBody(t *testing.T, body string) []map[string]interface{} {
	t.Helper()
	var frames []map[string]interface{}
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		var frame map[string]interface{}
		require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(line, "data:")), &frame))
		frames = append(frames, frame)
	}
	return frames
}

func frameFromEvent(t *testing.T, evt interfaces.StreamEvent) map[string]interface{} {
	t.Helper()
	raw, err := json.Marshal(evt)
	require.NoError(t, err)
	var frame map[string]interface{}
	require.NoError(t, json.Unmarshal(raw, &frame))
	return frame
}

func stopTerminalFromFrame(t *testing.T, frame map[string]interface{}) map[string]interface{} {
	t.Helper()
	data, ok := frame["data"].(map[string]interface{})
	require.True(t, ok, "stop frame must carry data")
	terminal, ok := data["failure"].(map[string]interface{})
	require.True(t, ok, "stop frame must carry data.failure")
	require.Equal(t, types.MessageExecutionTerminalStateFailed, terminal["state"])
	require.Equal(t, "cancelled", terminal["code"])
	require.Equal(t, "agent_execution", terminal["stage"])
	require.Equal(t, "parent_cancelled", terminal["stop_reason"])
	require.Equal(t, "parent", terminal["deadline_origin"])
	require.Equal(t, false, terminal["usage_complete"])
	return terminal
}

func TestStopSessionStreamWireCarriesSafeFailureTerminalThroughRealProducer(t *testing.T) {
	t.Run("unscoped", func(t *testing.T) {
		h, memory := newStopWireHandler(t, false)
		w := postStopSession(t, h, 1)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		events, _, err := memory.GetEvents(context.Background(), "s", "m", 0)
		require.NoError(t, err)
		require.Len(t, events, 1)
		require.Equal(t, types.ResponseType(event.EventStop), events[0].Type)
		wire := frameFromEvent(t, events[0])
		stopTerminalFromFrame(t, wire)
		data := wire["data"].(map[string]interface{})
		require.Equal(t, "m", data["message_id"])
		require.Equal(t, "s", data["session_id"])
		require.Equal(t, "user_requested", data["reason"])

		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
		h.handleAgentEventsForSSE(context.Background(), c, "s", "m", "request", nil, false, nil)
		frames := stopFramesFromBody(t, recorder.Body.String())
		require.Len(t, frames, 1)
		require.Equal(t, "stop", frames[0]["response_type"])
		require.Equal(t, "request", frames[0]["id"])
		require.Equal(t, "Generation stopped by user", frames[0]["content"])
		require.Equal(t, true, frames[0]["done"])
		stopTerminalFromFrame(t, frames[0])
		fixture, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "w1-stop-wire.json"))
		require.NoError(t, err)
		actual, err := json.Marshal(frames[0])
		require.NoError(t, err)
		require.JSONEq(t, string(fixture), string(actual),
			"cross-language stop wire fixture must match the real producer frame")
	})

	t.Run("scoped", func(t *testing.T) {
		h, memory := newStopWireHandler(t, true)
		w := postStopSession(t, h, 1)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		events, _, err := memory.GetEvents(context.Background(), "s", "m", 0)
		require.NoError(t, err)
		require.Len(t, events, 1)
		require.Equal(t, types.ResponseType(event.EventStop), events[0].Type)
		stopTerminalFromFrame(t, frameFromEvent(t, events[0]))

		scopedCtx := context.WithValue(context.Background(),
			types.WebWorkspaceAccessContextKey, true)
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodGet, "/", nil).WithContext(scopedCtx)
		h.handleAgentEventsForSSE(scopedCtx, c, "s", "m", "request", nil, false, nil)
		frames := stopFramesFromBody(t, recorder.Body.String())
		require.Len(t, frames, 1)
		require.Equal(t, "stop", frames[0]["response_type"])
		stopTerminalFromFrame(t, frames[0])
	})
}

func TestStopSessionStreamLegacyWireStopGetsSafeFailureTerminalWithoutLeakingRawText(t *testing.T) {
	// A stored legacy stop event with no failure and a raw error-ish key must
	// still produce the fixed safe terminal, never copying unrecognized data.
	events := []interfaces.StreamEvent{
		{ID: "answer-1", Type: types.ResponseTypeAnswer, Content: "partial answer", Done: true},
		{
			ID: "stop-1", Type: types.ResponseType(event.EventStop), Done: true,
			Data: map[string]interface{}{
				"session_id": "s", "message_id": "m", "reason": "user_requested",
				"raw_error": "secret provider failure", "error": "secret provider failure",
			},
		},
	}
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	h := &Handler{streamManager: &stubStreamManager{events: events}}
	h.handleAgentEventsForSSE(context.Background(), c, "s", "m", "request", nil, false, nil)
	body := recorder.Body.String()
	frames := stopFramesFromBody(t, body)
	require.NotEmpty(t, frames)
	stopFrame := frames[len(frames)-1]
	require.Equal(t, "stop", stopFrame["response_type"])
	require.Equal(t, "request", stopFrame["id"])
	stopTerminalFromFrame(t, stopFrame)
	require.NotContains(t, body, "secret provider failure")
	require.NotContains(t, body, `"raw_error"`)
	require.Contains(t, body, `"reason":"user_requested"`)
}

func TestContinueStreamStopReplayCarriesSafeFailureTerminal(t *testing.T) {
	events := []interfaces.StreamEvent{
		{ID: "answer-1", Type: types.ResponseTypeAnswer, Content: "partial answer", Done: true},
		{ID: "stop-1", Type: types.ResponseType(event.EventStop), Done: true},
	}
	memory := stream.NewMemoryStreamManager()
	for _, evt := range events {
		require.NoError(t, memory.AppendEvent(context.Background(), "s", "m", evt))
	}
	h := &Handler{
		sessionService: &stopWireSessionService{
			session: &types.Session{ID: "s", TenantID: 1, UserID: "user-a"},
		},
		messageService: &stopWireMessageService{
			row: &types.Message{ID: "m", SessionID: "s", RequestID: "request", Role: "assistant"},
		},
		streamManager: &stopWireStreamManager{memory: memory},
	}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(middleware.ErrorHandler())
	r.GET("/sessions/continue-stream/:session_id", h.ContinueStream)
	recorder := httptest.NewRecorder()
	r.ServeHTTP(recorder, httptest.NewRequest(
		http.MethodGet, "/sessions/continue-stream/s?message_id=m", nil))
	require.Equal(t, http.StatusOK, recorder.Code)
	body := recorder.Body.String()
	frames := stopFramesFromBody(t, body)
	require.Len(t, frames, 2)
	require.Equal(t, "answer", frames[0]["response_type"])
	require.Equal(t, "stop", frames[1]["response_type"])
	stopTerminalFromFrame(t, frames[1])
}

func TestStopSessionStreamLateErrorKeepsCancellationTerminal(t *testing.T) {
	h, ctx, stream, messages, base, _ := newScopedFailureStream(t, 1)
	streamCtx := stream
	streamCtx.assistantMessage.Usage = &types.TokenUsage{PromptTokens: 9, CompletionTokens: 3, TotalTokens: 12}
	streamHandler := streamCtx.streamHandler

	stop := interfaces.StreamEvent{
		ID: "stop-1", Type: types.ResponseType(event.EventStop), Done: true,
		Data: safeStopStreamData(map[string]interface{}{
			"session_id": "s", "message_id": "m", "reason": "user_requested",
		}),
	}
	require.NoError(t, streamHandler.streamManager.AppendEvent(ctx, "s", "m", stop))
	require.NoError(t, streamHandler.handleError(ctx, event.Event{
		ID: "late-error", Type: event.EventError, SessionID: "s",
		Data: event.ErrorData{
			Stage: "agent_execution", ErrorCode: "execution_error", Error: "raw late failure",
		},
	}))
	require.NoError(t, streamHandler.handleFinalAnswer(ctx, event.Event{
		ID: "late-answer", Type: event.EventAgentFinalAnswer, SessionID: "s",
		Data: event.AgentFinalAnswerData{Content: "late answer", Done: true},
	}))
	terminal := streamCtx.getFailureTerminal()
	require.NotNil(t, terminal)
	require.Equal(t, "cancelled", terminal.Code)
	require.Equal(t, "parent_cancelled", terminal.StopReason)
	require.Equal(t, "parent", terminal.DeadlineOrigin)
	require.Len(t, base.events, 2, "the stop frame precedes one sanitized late error frame")
	require.Equal(t, types.ResponseType(event.EventStop), base.events[0].Type)
	require.Equal(t, types.ResponseTypeError, base.events[1].Type)
	require.Equal(t, scopedStreamRetry, base.events[1].Content)
	for _, e := range base.events {
		require.NotContains(t, e.Content, "raw late failure")
		require.NotContains(t, e.Content, "late answer")
	}
	lateFailure, ok := base.events[1].Data["failure"].(*types.MessageExecutionTerminal)
	require.True(t, ok)
	require.Equal(t, "cancelled", lateFailure.Code, "late error must retain the first cancellation terminal")

	h.completeStreamAssistantMessage(ctx, streamCtx, "", "")
	require.Equal(t, 1, messages.finalizeCalls)
	require.Contains(t, string(messages.finalizePayloads[0]), `"code":"cancelled"`)
	require.Contains(t, string(messages.finalizePayloads[0]), `"stop_reason":"parent_cancelled"`)
	require.Contains(t, string(messages.finalizePayloads[0]), `"usage_complete":true`)
	require.NotContains(t, string(messages.finalizePayloads[0]), "raw late failure")
	require.NotContains(t, string(messages.finalizePayloads[0]), "late answer")
	h.completeStreamAssistantMessage(ctx, streamCtx, "", "")
	require.Equal(t, 2, messages.finalizeCalls, "duplicate completion remains repository-idempotent")
	require.False(t, streamCtx.assistantMessage.ExecutionContext.KnowledgeEvidenceVerified)
	require.Nil(t, streamCtx.assistantMessage.ExecutionContext.KnowledgeEvidence)
}

func TestStopSessionStreamScopedSealsAndPersistsSafeTerminal(t *testing.T) {
	h, _ := newStopWireHandler(t, true)
	row := h.messageService.(*stopWireEvidenceMessageService)
	row.row.ExecutionContext.KnowledgeEvidenceVerified = true
	row.row.ExecutionContext.KnowledgeEvidence = types.References{{KnowledgeID: "doc"}}
	w := postStopSession(t, h, 1)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.True(t, row.row.IsCompleted)
	require.False(t, row.row.ExecutionContext.KnowledgeEvidenceVerified)
	require.Nil(t, row.row.ExecutionContext.KnowledgeEvidence)

	streamCtx := &sseStreamContext{
		assistantMessage: row.row,
		proofSealed:      true,
	}
	streamCtx.setFailureTerminal(stopFailureTerminal(nil))
	h.completeStreamAssistantMessage(context.Background(), streamCtx, "", "")
	terminal := row.row.ExecutionContext.ExecutionTerminal
	require.NotNil(t, terminal)
	require.Equal(t, "cancelled", terminal.Code)
	require.Equal(t, "parent_cancelled", terminal.StopReason)
	require.Equal(t, "parent", terminal.DeadlineOrigin)
}

func TestStopSessionStreamTerminalIsNormalizedAndDetached(t *testing.T) {
	raw := &types.MessageExecutionTerminal{
		State: "ok", Code: "cancelled", Stage: "agent_execution",
		StopReason: "parent_cancelled", DeadlineOrigin: "parent",
		TotalSteps: 3, ToolCalls: 2, UsageComplete: false,
	}
	data := safeStopStreamData(map[string]interface{}{
		"failure": raw, "reason": "user_requested", "session_id": "s", "message_id": "m",
		"secret": "must not pass",
	})
	terminal, ok := data["failure"].(*types.MessageExecutionTerminal)
	require.True(t, ok)
	require.Equal(t, types.MessageExecutionTerminalStateFailed, terminal.State)
	require.Equal(t, "s", data["session_id"])
	require.Equal(t, "m", data["message_id"])
	require.Equal(t, "user_requested", data["reason"])
	require.NotContains(t, data, "secret")
}
