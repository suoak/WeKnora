package session

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestScopedStreamErrorMessageUsesTerminalCodeWithoutRawDetails(t *testing.T) {
	for _, tc := range []struct {
		name, code, origin, reason, want string
	}{
		{
			"generation timeout", "synthesis_failed", "synthesis", "synthesis_failed",
			"Final answer generation timed out; please retry.",
		},
		{
			"generation failure ignores denial reason", "synthesis_failed", "", "access_denied",
			"Final answer generation failed; please retry.",
		},
		{"denial ignores synthesis origin", "access_denied", "synthesis", "synthesis_failed", scopedStreamAccessDenied},
		{
			"deadline", "deadline_exceeded", "parent", "parent_deadline",
			"This turn timed out before completion; please retry.",
		},
		{"coverage", "coverage_timeout", "web_search_budget", "coverage_timeout", scopedStreamRetry},
		{"execution ignores origin and reason", "execution_error", "synthesis", "access_denied", scopedStreamRetry},
		{"cancelled", "cancelled", "parent", "parent_cancelled", scopedStreamRetry},
		{"unknown", "future_code", "synthesis", "access_denied", scopedStreamRetry},
		{"reserve is not a failure code", "generation_reserve", "synthesis", "generation_reserve", scopedStreamRetry},
		{"missing", "", "", "", scopedStreamRetry},
		{"malformed", "", "", "", scopedStreamRetry},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := map[string]interface{}{
				"error": "RAW provider permission denied", "references": "PRIVATE source",
				"stage": "final_answer", "deadline_origin": "synthesis", "stop_reason": "access_denied",
			}
			if tc.code != "" {
				data["failure"] = map[string]interface{}{
					"state": "failed", "code": tc.code, "stage": "final_answer",
					"deadline_origin": tc.origin, "stop_reason": tc.reason, "tool_calls": 12,
					"raw_error": "RAW provider permission denied", "references": "PRIVATE source",
				}
			} else if tc.name == "malformed" {
				data["failure"] = "RAW provider permission denied"
			}
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
			h := &Handler{}
			require.False(t, h.emitScopedStreamEvent(context.Background(), c, interfaces.StreamEvent{
				Type: types.ResponseTypeError, Content: "RAW provider permission denied", Done: true, Data: data,
			}, "request", nil, true, "s", "m"))
			frames := stopFramesFromBody(t, recorder.Body.String())
			require.Len(t, frames, 1)
			require.Equal(t, tc.want, frames[0]["content"])
			require.Equal(t, "error", frames[0]["response_type"])
			require.Equal(t, true, frames[0]["done"])
			require.NotContains(t, recorder.Body.String(), "RAW")
			require.NotContains(t, recorder.Body.String(), "PRIVATE")
			if tc.code != "" {
				wireData := frames[0]["data"].(map[string]interface{})
				require.Len(t, wireData, 1)
				encoded, err := json.Marshal(wireData["failure"])
				require.NoError(t, err)
				want, err := json.Marshal(safeFailureTerminalValue(data["failure"]))
				require.NoError(t, err)
				require.JSONEq(t, string(want), string(encoded), "terminal fields stay unchanged")
			}
		})
	}
}

func TestScopedStreamProofDenialKeepsPermissionMessage(t *testing.T) {
	h, ctx, stream, messages, base, user, refs := scopedStreamFixture(t)
	stream.setKnowledgeEvidenceProvider(func(context.Context) (types.References, error) { return refs, nil })
	wrapped := &scopedProofStreamManager{StreamManager: base, handler: h, stream: stream, tenant: 1}
	require.NoError(t, wrapped.AppendEvent(ctx, "s", "m", interfaces.StreamEvent{Type: types.ResponseTypeAnswer}))
	user.IsActive = false
	require.Error(t, wrapped.AppendEvent(ctx, "s", "m", interfaces.StreamEvent{
		Type: types.ResponseTypeAnswer, Content: "PRIVATE revoked source",
	}))
	require.True(t, stream.proofSealed)
	require.Equal(t, "access_denied", stream.getFailureTerminal().Code)
	require.Equal(t, scopedStreamAccessDenied, base.events[len(base.events)-1].Content)
	require.Equal(t, 1, messages.clears)
	require.NotContains(t, base.events[len(base.events)-1].Content, "PRIVATE")
}

func TestScopedStreamGenerationFailureLiveAndPendingReplayUseSafeMessage(t *testing.T) {
	for _, replay := range []bool{false, true} {
		t.Run(map[bool]string{false: "live", true: "pending replay"}[replay], func(t *testing.T) {
			h, ctx, _, messages, base, _, refs := scopedStreamFixture(t)
			messages.row.ExecutionContext.KnowledgeEvidenceVerified = true
			messages.row.ExecutionContext.KnowledgeEvidence = refs
			base.events = []interfaces.StreamEvent{
				{Type: types.ResponseTypeAnswer, Content: "PRIVATE buffered partial answer"},
				{
					Type: types.ResponseTypeError, Content: scopedStreamAccessDenied, Done: true,
					Data: map[string]interface{}{"failure": &types.MessageExecutionTerminal{
						State: types.MessageExecutionTerminalStateFailed, Code: "synthesis_failed",
						Stage: "final_answer", StopReason: "synthesis_failed",
						DeadlineOrigin: "synthesis", ToolCalls: 12,
					}},
				},
			}
			var recorder *httptest.ResponseRecorder
			if replay {
				// Only a still-authorized pending row can reach the replay loop.
				recorder = continueScopedFixture(ctx, t, h, "")
			} else {
				recorder = httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Request = httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
				h.handleAgentEventsForSSE(ctx, c, "s", "m", "request", nil, false, nil)
			}
			require.Equal(t, http.StatusOK, recorder.Code)
			frames := stopFramesFromBody(t, recorder.Body.String())
			require.Len(t, frames, 1, "buffered partial text is never replayed with a failure")
			require.Equal(t, "Final answer generation timed out; please retry.", frames[0]["content"])
			require.NotContains(t, recorder.Body.String(), "Knowledge access changed")
			require.NotContains(t, recorder.Body.String(), "PRIVATE")
		})
	}
}

func TestScopedStreamSynthesisFailureStaysSealedAndCannotReplayCompletedBody(t *testing.T) {
	h, ctx, stream, messages, base, _ := newScopedFailureStream(t, 1)
	require.NoError(t, stream.streamHandler.streamManager.AppendEvent(ctx, "s", "m", interfaces.StreamEvent{
		Type: types.ResponseTypeAnswer, Content: "PRIVATE partial source",
	}))
	require.NoError(t, stream.streamHandler.handleError(ctx, event.Event{
		ID: "synthesis-error", Type: event.EventError, SessionID: "s",
		Data: event.ErrorData{
			Stage: "final_answer", ErrorCode: "synthesis_failed", StopReason: "synthesis_failed",
			DeadlineOrigin: "synthesis", ToolCalls: 12, Error: "RAW provider permission denied",
		},
	}))
	require.True(t, stream.proofSealed)
	require.Equal(t, 1, messages.clears)
	require.True(t, messages.row.IsCompleted)
	require.False(t, messages.row.ExecutionContext.KnowledgeEvidenceVerified)
	require.Nil(t, messages.row.ExecutionContext.KnowledgeEvidence)
	require.Len(t, base.events, 2)
	require.Equal(t, "Final answer generation timed out; please retry.", base.events[1].Content)
	require.NotContains(t, base.events[1].Content, "RAW")
	require.Error(t, stream.streamHandler.streamManager.AppendEvent(ctx, "s", "m", interfaces.StreamEvent{
		Type: types.ResponseTypeAnswer, Content: "PRIVATE late source",
	}))
	h.completeStreamAssistantMessage(ctx, stream, "", "")
	require.Equal(t, 1, messages.finalizeCalls)
	require.Zero(t, messages.messageUpdates)
	require.Empty(t, messages.row.Content)
	require.Equal(t, "synthesis_failed", messages.row.ExecutionContext.ExecutionTerminal.Code)
	require.Equal(t, "synthesis", messages.row.ExecutionContext.ExecutionTerminal.DeadlineOrigin)
	require.Equal(t, 12, messages.row.ExecutionContext.ExecutionTerminal.ToolCalls)
	recorder := continueScopedFixture(ctx, t, h, "")
	require.Equal(t, http.StatusForbidden, recorder.Code)
	require.NotContains(t, recorder.Header().Get("Content-Type"), "text/event-stream")
	require.NotContains(t, recorder.Body.String(), "PRIVATE")
	require.NotContains(t, recorder.Body.String(), "RAW")
}
