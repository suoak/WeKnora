package session

import (
	"context"
	"errors"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type usageMessageServiceStub struct {
	interfaces.MessageService
	updated bool
}

func (s *usageMessageServiceStub) UpdateMessage(_ context.Context, _ *types.Message) error {
	s.updated = true
	return nil
}
func (*usageMessageServiceStub) IndexMessageToKB(context.Context, string, string, string, string) {}

type usageRecorderStub struct {
	interfaces.UsageAnalyticsService
	messageService *usageMessageServiceStub
	tenantID       uint64
	message        *types.Message
}

func (s *usageRecorderStub) RecordAssistantTurn(_ context.Context, tenantID uint64, message *types.Message) error {
	if !s.messageService.updated {
		panic("analytics recorded before message persistence")
	}
	s.tenantID, s.message = tenantID, message
	return nil
}

func TestCompleteAssistantMessagePersistsUsageThenRecordsFrozenSessionTenant(t *testing.T) {
	messages := &usageMessageServiceStub{}
	recorder := &usageRecorderStub{messageService: messages}
	h := &Handler{messageService: messages, usageAnalytics: recorder}
	ctx := context.WithValue(context.Background(), types.TenantIDContextKey, uint64(999))
	ctx = context.WithValue(ctx, types.SessionTenantIDContextKey, uint64(42))
	message := &types.Message{ID: "assistant-1", SessionID: "session-1", Usage: &types.TokenUsage{TotalTokens: 7}}
	h.completeAssistantMessage(ctx, message, "", "")
	require.True(t, messages.updated)
	require.Same(t, message, recorder.message)
	require.Equal(t, uint64(42), recorder.tenantID, "resource execution tenant must not replace the caller/session tenant")
	require.True(t, message.IsCompleted)
}

type failureTerminalMessageService struct {
	interfaces.MessageService
	finalizeCalls int
	lastPayload   []byte
	lastSession   string
	lastMessageID string
	lastRequestID string
	err           error
}

func (s *failureTerminalMessageService) FinalizeMessageFailure(
	_ context.Context, sessionID, messageID, requestID string, payload []byte,
) error {
	s.finalizeCalls++
	s.lastSession, s.lastMessageID, s.lastRequestID = sessionID, messageID, requestID
	s.lastPayload = append([]byte(nil), payload...)
	return s.err
}

type failureUsageRecorder struct {
	interfaces.UsageAnalyticsService
	messageService *failureTerminalMessageService
	calls          int
	tenantID       uint64
	message        *types.Message
	err            error
}

func (r *failureUsageRecorder) RecordAssistantTurn(
	_ context.Context, tenantID uint64, message *types.Message,
) error {
	if r.messageService.finalizeCalls == 0 {
		panic("failure analytics recorded before terminal persistence")
	}
	r.calls++
	r.tenantID, r.message = tenantID, message
	return r.err
}

func TestWebPersistFailureTerminalRecordsKnownUsageOnceAfterFinalize(t *testing.T) {
	messages := &failureTerminalMessageService{}
	recorder := &failureUsageRecorder{messageService: messages}
	h := &Handler{messageService: messages, usageAnalytics: recorder}
	ctx := types.WithCaller(context.Background(), types.Caller{TenantID: 1, UserID: "u"})
	ctx = context.WithValue(ctx, types.TenantIDContextKey, uint64(999))
	ctx = context.WithValue(ctx, types.SessionTenantIDContextKey, uint64(42))
	message := &types.Message{
		ID: "assistant-failed", SessionID: "session-1", RequestID: "request-1", Role: "assistant",
		Usage: &types.TokenUsage{PromptTokens: 5, CompletionTokens: 2, TotalTokens: 7},
	}
	stream := &sseStreamContext{assistantMessage: message}
	stream.setFailureTerminal(&types.MessageExecutionTerminal{
		State: types.MessageExecutionTerminalStateFailed, Code: "deadline_exceeded", Stage: "agent_execution",
	})
	h.persistFailureTerminal(ctx, stream)
	h.persistFailureTerminal(ctx, stream) // duplicate defer/error completion
	require.Equal(t, 2, messages.finalizeCalls, "repository remains the durable idempotency boundary")
	require.Equal(t, "session-1", messages.lastSession)
	require.Equal(t, "assistant-failed", messages.lastMessageID)
	require.Equal(t, "request-1", messages.lastRequestID)
	require.Contains(t, string(messages.lastPayload), `"usage_complete":true`)
	require.Equal(t, 1, recorder.calls, "duplicate error/defer must not double-record analytics")
	require.Equal(t, uint64(42), recorder.tenantID)
	require.Same(t, message, recorder.message)
	require.Equal(t, 7, recorder.message.Usage.TotalTokens)
}

func TestFailureAnalyticsUsesFrozenOwnedTenant(t *testing.T) {
	for _, hint := range []uint64{0, 999} {
		messages := &failureTerminalMessageService{}
		recorder := &failureUsageRecorder{messageService: messages}
		h := &Handler{messageService: messages, usageAnalytics: recorder}
		ctx := context.WithValue(context.Background(), types.TenantIDContextKey, uint64(777))
		if hint != 0 {
			ctx = context.WithValue(ctx, types.SessionTenantIDContextKey, hint)
		}
		owned := &types.Session{ID: "s", TenantID: 42}
		message := &types.Message{
			ID: "m", SessionID: owned.ID, RequestID: "r", Role: "assistant",
			Usage: &types.TokenUsage{TotalTokens: 7},
		}
		stream := &sseStreamContext{assistantMessage: message, analyticsTenantID: owned.TenantID}
		stream.setFailureTerminal(&types.MessageExecutionTerminal{State: "failed", Code: "cancelled"})
		h.completeStreamAssistantMessage(ctx, stream, "", "")
		h.completeStreamAssistantMessage(ctx, stream, "", "")
		require.Equal(t, owned.TenantID, recorder.tenantID, "execution/client context cannot replace the frozen owner")
		require.Equal(t, 1, recorder.calls)
		require.Equal(t,
			uint64(777),
			ctx.Value(types.TenantIDContextKey),
			"analytics does not rewrite authorization context")
	}
}

func TestFailureAnalyticsMissingTenantDoesNotClaimSettlement(t *testing.T) {
	messages := &failureTerminalMessageService{}
	recorder := &failureUsageRecorder{messageService: messages}
	h := &Handler{messageService: messages, usageAnalytics: recorder}
	ctx := context.WithValue(context.Background(), types.TenantIDContextKey, uint64(777))
	message := &types.Message{
		ID:        "m",
		SessionID: "s",
		RequestID: "r",
		Role:      "assistant",
		Usage: &types.TokenUsage{
			TotalTokens: 7,
		},
	}
	stream := &sseStreamContext{assistantMessage: message}
	stream.setFailureTerminal(&types.MessageExecutionTerminal{State: "failed", Code: "cancelled"})
	h.completeStreamAssistantMessage(ctx, stream, "", "")
	require.Zero(t, recorder.calls, "request TenantID alone is not trusted accounting identity")
	require.False(t, stream.failureAnalyticsClaimed)
	stream.analyticsTenantID = 42
	h.completeStreamAssistantMessage(ctx, stream, "", "")
	require.Equal(t, 1, recorder.calls, "later trusted owner can still settle")
	require.EqualValues(t, 42, recorder.tenantID)
}

func TestFailureAnalyticsRequiresExplicitSessionTenantCompatibility(t *testing.T) {
	for _, tc := range []struct {
		name   string
		value  any
		tenant uint64
	}{
		{name: "missing"},
		{name: "zero", value: uint64(0)},
		{name: "string", value: "42"},
		{name: "integer", value: 42},
		{name: "explicit_session", value: uint64(42), tenant: 42},
	} {
		t.Run(tc.name, func(t *testing.T) {
			messages := &failureTerminalMessageService{}
			recorder := &failureUsageRecorder{messageService: messages}
			h := &Handler{messageService: messages, usageAnalytics: recorder}
			ctx := context.WithValue(context.Background(), types.TenantIDContextKey, uint64(777))
			if tc.value != nil {
				ctx = context.WithValue(ctx, types.SessionTenantIDContextKey, tc.value)
			}
			message := &types.Message{
				ID: "m", SessionID: "s", RequestID: "r", Role: "assistant",
				Usage: &types.TokenUsage{TotalTokens: 7},
			}
			stream := &sseStreamContext{assistantMessage: message}
			stream.setFailureTerminal(&types.MessageExecutionTerminal{State: "failed", Code: "cancelled"})
			h.completeStreamAssistantMessage(ctx, stream, "", "")
			h.completeStreamAssistantMessage(ctx, stream, "", "")
			if tc.tenant == 0 {
				require.Zero(t, recorder.calls, "ordinary TenantID cannot replace an absent or invalid session key")
				require.False(t, stream.failureAnalyticsClaimed, "missing trusted identity must remain retryable")
				stream.analyticsTenantID = 42
				h.completeStreamAssistantMessage(ctx, stream, "", "")
			}
			require.Equal(t, 1, recorder.calls, "a valid identity records once after either initial settle or retry")
			require.EqualValues(t, 42, recorder.tenantID)
			require.Equal(t, uint64(777), ctx.Value(types.TenantIDContextKey))
			require.Equal(t, tc.value, ctx.Value(types.SessionTenantIDContextKey), "authorization context is unchanged")
		})
	}
}

func TestWebPersistFailureTerminalUnknownUsageDoesNotFabricateAnalytics(t *testing.T) {
	messages := &failureTerminalMessageService{}
	recorder := &failureUsageRecorder{messageService: messages}
	h := &Handler{messageService: messages, usageAnalytics: recorder}
	ctx := context.WithValue(context.Background(), types.TenantIDContextKey, uint64(42))
	message := &types.Message{
		ID: "assistant-unknown", SessionID: "session-1", RequestID: "request-1", Role: "assistant",
	}
	stream := &sseStreamContext{assistantMessage: message}
	stream.setFailureTerminal(&types.MessageExecutionTerminal{
		State: types.MessageExecutionTerminalStateFailed, Code: "cancelled", Stage: "agent_execution",
	})
	h.persistFailureTerminal(ctx, stream)
	require.Equal(t, 1, messages.finalizeCalls)
	require.Contains(t, string(messages.lastPayload), `"usage_complete":false`)
	require.Zero(t, recorder.calls, "unknown usage must not create a zero-token analytics event")
	require.Nil(t, message.Usage)
}

func TestWebPersistFailureTerminalAnalyticsWaitsForFinalizeSuccess(t *testing.T) {
	messages := &failureTerminalMessageService{err: context.DeadlineExceeded}
	recorder := &failureUsageRecorder{messageService: messages}
	h := &Handler{messageService: messages, usageAnalytics: recorder}
	ctx := context.WithValue(context.Background(), types.TenantIDContextKey, uint64(42))
	message := &types.Message{
		ID: "assistant-retry", SessionID: "session-1", RequestID: "request-1", Role: "assistant",
		Usage: &types.TokenUsage{PromptTokens: 3, CompletionTokens: 4, TotalTokens: 7},
	}
	stream := &sseStreamContext{assistantMessage: message, analyticsTenantID: 42}
	stream.setFailureTerminal(&types.MessageExecutionTerminal{
		State: types.MessageExecutionTerminalStateFailed, Code: "execution_error", Stage: "agent_execution",
	})
	h.persistFailureTerminal(ctx, stream)
	require.Equal(t, 1, messages.finalizeCalls)
	require.Zero(t, recorder.calls, "failed terminal persistence must not record analytics")
	messages.err = nil
	h.persistFailureTerminal(ctx, stream)
	require.Equal(t, 2, messages.finalizeCalls)
	require.Equal(t, 1, recorder.calls, "later successful persistence records the failed turn once")
}

func TestWebPersistFailureTerminalRecordsKnownTerminalUsage(t *testing.T) {
	messages := &failureTerminalMessageService{}
	recorder := &failureUsageRecorder{messageService: messages}
	h := &Handler{messageService: messages, usageAnalytics: recorder}
	ctx := context.WithValue(context.Background(), types.TenantIDContextKey, uint64(42))
	message := &types.Message{
		ID: "assistant-terminal-usage", SessionID: "session-1", RequestID: "request-1", Role: "assistant",
	}
	stream := &sseStreamContext{assistantMessage: message, analyticsTenantID: 42}
	stream.setFailureTerminal(&types.MessageExecutionTerminal{
		State: types.MessageExecutionTerminalStateFailed, Code: "deadline_exceeded", Stage: "agent_execution",
		Usage: &types.TokenUsage{PromptTokens: 3, CompletionTokens: 4, TotalTokens: 7},
	})
	h.persistFailureTerminal(ctx, stream)
	require.Equal(t, 1, messages.finalizeCalls)
	require.Contains(t, string(messages.lastPayload), `"usage_complete":true`)
	require.NotNil(t, message.Usage)
	require.Equal(t, 7, message.Usage.TotalTokens)
	require.Equal(t, 1, recorder.calls, "known terminal usage must be recorded once")
	require.Equal(t, uint64(42), recorder.tenantID)
}

func TestWebPersistFailureTerminalRetriesAnalyticsAfterTransientFailure(t *testing.T) {
	messages := &failureTerminalMessageService{}
	recorder := &failureUsageRecorder{messageService: messages, err: errors.New("ledger unavailable")}
	h := &Handler{messageService: messages, usageAnalytics: recorder}
	ctx := context.WithValue(context.Background(), types.SessionTenantIDContextKey, uint64(42))
	message := &types.Message{
		ID: "assistant-analytics-retry", SessionID: "session-1", RequestID: "request-1", Role: "assistant",
		Usage: &types.TokenUsage{PromptTokens: 5, CompletionTokens: 2, TotalTokens: 7},
	}
	stream := &sseStreamContext{assistantMessage: message}
	stream.setFailureTerminal(&types.MessageExecutionTerminal{
		State: types.MessageExecutionTerminalStateFailed, Code: "execution_error", Stage: "agent_execution",
	})
	h.persistFailureTerminal(ctx, stream)
	require.Equal(t, 1, messages.finalizeCalls)
	require.Equal(t, 1, recorder.calls)
	recorder.err = nil
	h.persistFailureTerminal(ctx, stream)
	require.Equal(t, 2, messages.finalizeCalls)
	require.Equal(t, 2, recorder.calls, "a failed analytics record releases the claim for a later duplicate retry")
	h.persistFailureTerminal(ctx, stream)
	require.Equal(t, 3, messages.finalizeCalls)
	require.Equal(t, 2, recorder.calls, "a successful retry remains recorded once per stream")
}
