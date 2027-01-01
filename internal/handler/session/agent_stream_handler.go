package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Tencent/WeKnora/internal/agent/skills"
	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/sandbox"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

// SandboxIDLookup reports the sandbox currently bound to a session without
// provisioning one. A session with no live sandbox reports ok=false, which the
// completion path treats as "nothing to check point".
type SandboxIDLookup interface {
	BoundSandboxID(ctx context.Context, sessionID string) (string, bool)
}

var _ SandboxIDLookup = (*sandbox.SessionBoundManager)(nil)

var _ SandboxIDLookup = (*service.PinnedSessionSandbox)(nil)

// AgentStreamHandler handles agent events for SSE streaming
// It uses a dedicated EventBus per request to avoid SessionID filtering
// Events are appended to StreamManager without accumulation
type AgentStreamHandler struct {
	ctx                context.Context
	sessionID          string
	tenantID           uint64 // Tenant that owns this session; used when persisting skill artifacts.
	assistantMessageID string
	requestID          string
	receivedAt         time.Time // Handler entry timestamp, used for TTFB logging
	ttfbLogged         bool      // Guards one-shot TTFB log on first answer chunk
	assistantMessage   *types.Message
	streamManager      interfaces.StreamManager
	completionEvent    *interfaces.StreamEvent // Published only after the final message is persisted.

	eventBus *event.EventBus

	// artifactCollector drains skill-generated files from the session
	// sandbox after the agent completes. Nil when the sandbox backend
	// doesn't support artifact collection or WeKnora was built without it.
	artifactCollector *service.ArtifactCollector

	// checkpointer commits the sandbox's /workspace at the end of the turn so
	// session fork can roll a forked sandbox back to this exact message. Nil
	// when the deployment has no sandbox backend; handleComplete checks.
	checkpointer *service.WorkspaceCheckpointer

	// sandboxIDLookup resolves the session's currently bound sandbox ID. The
	// ID is stored next to the commit SHA because a SHA is only meaningful
	// within one sandbox's git repository.
	sandboxIDLookup SandboxIDLookup

	// State tracking
	knowledgeRefs   []*types.SearchResult
	finalAnswer     string
	answerSegments  []*answerSegment     // Per-answer-event-ID accumulation, so superseded preambles can be dropped
	eventStartTimes map[string]time.Time // Track start time for duration calculation
	failureTerminal *types.MessageExecutionTerminal
	usageSettlement *types.AgentUsageSettlement
	settledUsage    *types.AgentUsageSettlement
	settledFailure  *types.MessageExecutionTerminal
	failureReadback bool // A failed persistence/readback keeps completion withheld.
	errorEmitted    bool
	streamContext   *sseStreamContext
	mu              sync.Mutex
}

// answerSegment accumulates the streamed content of a single final-answer event
// ID. A non-terminal round may stream a preamble ("let me search…") under its
// own answer ID and then be marked superseded once the round turns out to call
// tools; tracking segments separately lets us exclude that preamble from the
// persisted assistant message instead of leaking it into the final answer.
type answerSegment struct {
	id         string
	content    string
	superseded bool
}

// findAnswerSegment returns the segment for an answer event ID, or nil.
// Callers must hold h.mu.
func (h *AgentStreamHandler) findAnswerSegment(id string) *answerSegment {
	for _, seg := range h.answerSegments {
		if seg.id == id {
			return seg
		}
	}
	return nil
}

// composeFinalAnswer rebuilds the persisted answer from all non-superseded
// segments in arrival order. Callers must hold h.mu.
func (h *AgentStreamHandler) composeFinalAnswer() string {
	var b strings.Builder
	for _, seg := range h.answerSegments {
		if !seg.superseded {
			b.WriteString(seg.content)
		}
	}
	return b.String()
}

// NewAgentStreamHandler creates a new handler for agent SSE streaming
func NewAgentStreamHandler(
	ctx context.Context,
	sessionID, assistantMessageID, requestID string,
	tenantID uint64,
	receivedAt time.Time,
	assistantMessage *types.Message,
	streamManager interfaces.StreamManager,
	eventBus *event.EventBus,
	artifactCollector *service.ArtifactCollector,
	checkpointer *service.WorkspaceCheckpointer,
	sandboxIDLookup SandboxIDLookup,
) *AgentStreamHandler {
	return &AgentStreamHandler{
		ctx:                ctx,
		sessionID:          sessionID,
		tenantID:           tenantID,
		assistantMessageID: assistantMessageID,
		requestID:          requestID,
		receivedAt:         receivedAt,
		assistantMessage:   assistantMessage,
		streamManager:      streamManager,
		eventBus:           eventBus,
		artifactCollector:  artifactCollector,
		checkpointer:       checkpointer,
		sandboxIDLookup:    sandboxIDLookup,
		knowledgeRefs:      make([]*types.SearchResult, 0),
		eventStartTimes:    make(map[string]time.Time),
	}
}

// Subscribe subscribes to all agent streaming events on the dedicated EventBus
// No SessionID filtering needed since we have a dedicated EventBus per request
func (h *AgentStreamHandler) Subscribe() {
	// Subscribe to all agent streaming events on the dedicated EventBus
	h.eventBus.On(event.EventAgentThought, h.handleThought)
	h.eventBus.On(event.EventAgentToolCall, h.handleToolCall)
	h.eventBus.On(event.EventAgentToolResult, h.handleToolResult)
	h.eventBus.On(event.EventAgentCommandOutput, h.handleCommandOutput)
	h.eventBus.On(event.EventAgentReferences, h.handleReferences)
	h.eventBus.On(event.EventMemoryRecalled, h.handleMemoryRecalled)
	h.eventBus.On(event.EventContextCompacted, h.handleContextCompacted)
	h.eventBus.On(event.EventUserMessageInjected, h.handleUserMessageInjected)
	h.eventBus.On(event.EventAgentFinalAnswer, h.handleFinalAnswer)
	h.eventBus.On(event.EventAgentReflection, h.handleReflection)
	h.eventBus.On(event.EventError, h.handleError)
	h.eventBus.On(event.EventSessionTitle, h.handleSessionTitle)
	h.eventBus.On(event.EventAgentComplete, h.handleComplete)
	h.eventBus.On(event.EventToolApprovalRequired, h.handleToolApprovalRequired)
	h.eventBus.On(event.EventToolApprovalResolved, h.handleToolApprovalResolved)
	h.eventBus.On(event.EventMCPOAuthRequired, h.handleMCPOAuthRequired)
	h.eventBus.On(event.EventMCPOAuthResolved, h.handleMCPOAuthResolved)
}

// handleThought handles agent thought events
func (h *AgentStreamHandler) handleThought(ctx context.Context, evt event.Event) error {
	data, ok := evt.Data.(event.AgentThoughtData)
	if !ok {
		return nil
	}

	h.mu.Lock()

	// Track start time on first chunk
	if _, exists := h.eventStartTimes[evt.ID]; !exists {
		h.eventStartTimes[evt.ID] = time.Now()
	}

	// Calculate duration if done
	var metadata map[string]interface{}
	if data.Done {
		startTime := h.eventStartTimes[evt.ID]
		duration := time.Since(startTime)
		metadata = map[string]interface{}{
			"event_id":     evt.ID,
			"duration_ms":  duration.Milliseconds(),
			"completed_at": time.Now().Unix(),
		}
		delete(h.eventStartTimes, evt.ID)
	} else {
		metadata = map[string]interface{}{
			"event_id": evt.ID,
		}
	}

	h.mu.Unlock()

	// Append this chunk to stream (no accumulation - frontend will accumulate)
	if err := h.appendPublication(ctx, interfaces.StreamEvent{
		ID:        evt.ID,
		Type:      types.ResponseTypeThinking,
		Content:   data.Content, // Just this chunk
		Done:      data.Done,
		Timestamp: time.Now(),
		Data:      metadata,
	}); err != nil {
		if errors.Is(err, access.ErrScopedStreamEvidencePending) {
			// Pre-retrieval progress remains withheld until a proof provider is
			// bound. This sentinel is not a failed authorization or a query error.
			return nil
		}
		logger.GetLogger(h.ctx).Error("Append thought event to stream failed", "error", err)
		return err
	}

	return nil
}

// handleToolCall handles tool call events
func (h *AgentStreamHandler) handleToolCall(ctx context.Context, evt event.Event) error {
	data, ok := evt.Data.(event.AgentToolCallData)
	if !ok {
		return nil
	}

	h.mu.Lock()
	_, first := h.eventStartTimes[data.ToolCallID]
	if !first {
		h.eventStartTimes[data.ToolCallID] = time.Now()
		// Any answer text streamed before this tool call was a non-terminal round's
		// preamble, not the final answer (the agent only ends by stopping naturally
		// with plain text and no tool calls). Drop those segments from the persisted
		// answer so the preamble never leaks into Message.Content.
		supersededAny := false
		for _, seg := range h.answerSegments {
			if !seg.superseded && seg.content != "" {
				seg.superseded = true
				supersededAny = true
			}
		}
		if supersededAny {
			h.finalAnswer = h.composeFinalAnswer()
		}
	}
	h.mu.Unlock()

	metadata := map[string]interface{}{
		"tool_name":    data.ToolName,
		"arguments":    agenttools.SanitizeSandboxFileCallArgs(data.ToolName, data.Arguments),
		"tool_call_id": data.ToolCallID,
	}

	// Append event to stream
	if err := h.streamManager.AppendEvent(h.ctx, h.sessionID, h.assistantMessageID, interfaces.StreamEvent{
		ID:        evt.ID,
		Type:      types.ResponseTypeToolCall,
		Content:   fmt.Sprintf("Calling tool: %s", data.ToolName),
		Done:      false,
		Timestamp: time.Now(),
		Data:      metadata,
	}); err != nil {
		logger.GetLogger(h.ctx).Error("Append tool call event to stream failed", "error", err)
	}

	return nil
}

// handleToolResult handles tool result events
func (h *AgentStreamHandler) handleToolResult(ctx context.Context, evt event.Event) error {
	data, ok := evt.Data.(event.AgentToolResultData)
	if !ok {
		return nil
	}

	h.mu.Lock()
	// Calculate duration from start time if available, otherwise use provided duration
	var durationMs int64
	if startTime, exists := h.eventStartTimes[data.ToolCallID]; exists {
		durationMs = time.Since(startTime).Milliseconds()
		delete(h.eventStartTimes, data.ToolCallID)
	} else if data.Duration > 0 {
		// Fallback to provided duration if start time not tracked
		durationMs = data.Duration
	}
	h.mu.Unlock()

	// Send SSE response (both success and failure). A failed tool execution is
	// still a tool result: response_type=error is reserved for internal agent
	// failures (handleError), while tool failures are reported through
	// response_type=tool_result with success=false in the metadata.
	responseType := types.ResponseTypeToolResult
	content := agenttools.StreamContentForToolResult(data.ToolName, data.Success, data.Error, data.Data)
	if !data.Success && content == "" && data.Error != "" {
		content = data.Error
	}

	// Build metadata including tool result data for rich frontend rendering
	metadata := map[string]interface{}{
		"tool_name":    data.ToolName,
		"success":      data.Success,
		"error":        data.Error,
		"duration_ms":  durationMs,
		"tool_call_id": data.ToolCallID,
	}

	clientData := agenttools.SanitizeToolResultForClient(data.ToolName, &types.ToolResult{
		Success: data.Success,
		Output:  data.Output,
		Error:   data.Error,
		Data:    data.Data,
	})
	for k, v := range clientData {
		metadata[k] = v
	}

	// Append event to stream
	if err := h.streamManager.AppendEvent(h.ctx, h.sessionID, h.assistantMessageID, interfaces.StreamEvent{
		ID:        evt.ID,
		Type:      responseType,
		Content:   content,
		Done:      false,
		Timestamp: time.Now(),
		Data:      metadata,
	}); err != nil {
		logger.GetLogger(h.ctx).Error("Append tool result event to stream failed", "error", err)
	}

	return nil
}

func toolApprovalDataToMap(v interface{}) map[string]interface{} {
	b, err := json.Marshal(v)
	if err != nil {
		return map[string]interface{}{}
	}
	var m map[string]interface{}
	if err := json.Unmarshal(b, &m); err != nil {
		return map[string]interface{}{}
	}
	return m
}

// handleToolApprovalRequired persists MCP tool human-approval prompts for SSE / replay (issue #1173).
func (h *AgentStreamHandler) handleToolApprovalRequired(ctx context.Context, evt event.Event) error {
	data, ok := evt.Data.(event.ToolApprovalRequiredData)
	if !ok {
		return nil
	}
	meta := toolApprovalDataToMap(data)
	meta["pending_id"] = data.PendingID
	if err := h.streamManager.AppendEvent(h.ctx, h.sessionID, h.assistantMessageID, interfaces.StreamEvent{
		ID:        evt.ID,
		Type:      types.ResponseTypeToolApprovalRequired,
		Content:   "MCP tool requires human approval",
		Done:      true,
		Timestamp: time.Now(),
		Data:      meta,
	}); err != nil {
		logger.GetLogger(h.ctx).Error("Append tool approval required event failed", "error", err)
	}
	return nil
}

// handleToolApprovalResolved persists the outcome of a tool approval (issue #1173).
func (h *AgentStreamHandler) handleToolApprovalResolved(ctx context.Context, evt event.Event) error {
	data, ok := evt.Data.(event.ToolApprovalResolvedData)
	if !ok {
		return nil
	}
	meta := toolApprovalDataToMap(data)
	meta["pending_id"] = data.PendingID
	if err := h.streamManager.AppendEvent(h.ctx, h.sessionID, h.assistantMessageID, interfaces.StreamEvent{
		ID:        evt.ID,
		Type:      types.ResponseTypeToolApprovalResolved,
		Content:   "MCP tool approval resolved",
		Done:      true,
		Timestamp: time.Now(),
		Data:      meta,
	}); err != nil {
		logger.GetLogger(h.ctx).Error("Append tool approval resolved event failed", "error", err)
	}
	return nil
}

// handleMCPOAuthRequired forwards an in-conversation "authorize this MCP
// service" prompt to the SSE stream so the UI can render an Authorize card.
func (h *AgentStreamHandler) handleMCPOAuthRequired(ctx context.Context, evt event.Event) error {
	data, ok := evt.Data.(event.MCPOAuthRequiredData)
	if !ok {
		return nil
	}
	meta := toolApprovalDataToMap(data)
	meta["pending_id"] = data.PendingID
	if err := h.streamManager.AppendEvent(h.ctx, h.sessionID, h.assistantMessageID, interfaces.StreamEvent{
		ID:        evt.ID,
		Type:      types.ResponseTypeMCPOAuthRequired,
		Content:   "MCP service requires OAuth authorization",
		Done:      true,
		Timestamp: time.Now(),
		Data:      meta,
	}); err != nil {
		logger.GetLogger(h.ctx).Error("Append mcp oauth required event failed", "error", err)
	}
	return nil
}

// handleMCPOAuthResolved forwards the outcome of an in-conversation OAuth prompt.
func (h *AgentStreamHandler) handleMCPOAuthResolved(ctx context.Context, evt event.Event) error {
	data, ok := evt.Data.(event.MCPOAuthResolvedData)
	if !ok {
		return nil
	}
	meta := toolApprovalDataToMap(data)
	meta["pending_id"] = data.PendingID
	if err := h.streamManager.AppendEvent(h.ctx, h.sessionID, h.assistantMessageID, interfaces.StreamEvent{
		ID:        evt.ID,
		Type:      types.ResponseTypeMCPOAuthResolved,
		Content:   "MCP OAuth authorization resolved",
		Done:      true,
		Timestamp: time.Now(),
		Data:      meta,
	}); err != nil {
		logger.GetLogger(h.ctx).Error("Append mcp oauth resolved event failed", "error", err)
	}
	return nil
}

// handleReferences handles knowledge references events
func (h *AgentStreamHandler) handleReferences(ctx context.Context, evt event.Event) error {
	data, ok := evt.Data.(event.AgentReferencesData)
	if !ok {
		return nil
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if h.failureTerminal != nil || h.errorEmitted {
		return nil
	}
	refs := append([]*types.SearchResult(nil), h.knowledgeRefs...)

	// Extract knowledge references
	// Try to cast directly to []*types.SearchResult first
	if searchResults, ok := data.References.([]*types.SearchResult); ok {
		refs = append(refs, searchResults...)
	} else if rawRefs, ok := data.References.([]interface{}); ok {
		// Fallback: convert from []interface{}
		for _, ref := range rawRefs {
			if sr, ok := ref.(*types.SearchResult); ok {
				refs = append(refs, sr)
			} else if refMap, ok := ref.(map[string]interface{}); ok {
				// Parse from map if needed
				refs = append(refs, searchResultFromMap(refMap))
			}
		}
	}

	// Append references event to stream
	if err := h.appendPublication(ctx, interfaces.StreamEvent{
		ID:        evt.ID,
		Type:      types.ResponseTypeReferences,
		Content:   "",
		Done:      false,
		Timestamp: time.Now(),
		Data: map[string]interface{}{
			"references": types.References(refs),
		},
	}); err != nil {
		logger.GetLogger(h.ctx).Error("Append references event to stream failed", "error", err)
		return err
	}
	h.knowledgeRefs = refs
	h.assistantMessage.KnowledgeReferences = refs

	return nil
}

// handleMemoryRecalled records the long-term memories injected into this turn.
// The list is both persisted on the assistant message and streamed, so the
// panel is present live and after a reload.
func (h *AgentStreamHandler) handleMemoryRecalled(ctx context.Context, evt event.Event) error {
	data, ok := evt.Data.(event.MemoryRecalledData)
	if !ok {
		return nil
	}
	used, ok := data.Memories.(types.UsedMemories)
	if !ok || len(used) == 0 {
		return nil
	}

	h.mu.Lock()
	h.assistantMessage.UsedMemories = used
	h.mu.Unlock()

	if err := h.streamManager.AppendEvent(h.ctx, h.sessionID, h.assistantMessageID, interfaces.StreamEvent{
		ID:        evt.ID,
		Type:      types.ResponseTypeMemoryRecalled,
		Done:      false,
		Timestamp: time.Now(),
		Data:      map[string]interface{}{"memories": used},
	}); err != nil {
		logger.GetLogger(h.ctx).Error("Append memory recalled event to stream failed", "error", err)
	}
	return nil
}

// handleContextCompacted forwards a compaction to the UI.
//
// The summary itself is carried so the user can expand it and see exactly what
// the agent kept, which is the only way to tell an agent that forgot something
// from an agent that never had it.
func (h *AgentStreamHandler) handleContextCompacted(_ context.Context, evt event.Event) error {
	data, ok := evt.Data.(event.ContextCompactedData)
	if !ok {
		return nil
	}

	if err := h.streamManager.AppendEvent(h.ctx, h.sessionID, h.assistantMessageID, interfaces.StreamEvent{
		ID:        evt.ID,
		Type:      types.ResponseTypeContextCompacted,
		Done:      true,
		Timestamp: time.Now(),
		Data: map[string]interface{}{
			"reason":          data.Reason,
			"round":           data.Round,
			"tokens_before":   data.TokensBefore,
			"tokens_after":    data.TokensAfter,
			"messages_before": data.MessagesBefore,
			"messages_after":  data.MessagesAfter,
			"summary":         data.Summary,
			"degraded":        data.Degraded,
			"split_turn":      data.SplitTurn,
		},
	}); err != nil {
		logger.GetLogger(h.ctx).Error("Append context compacted event to stream failed", "error", err)
	}
	return nil
}

// handleFinalAnswer handles final answer events
func (h *AgentStreamHandler) handleFinalAnswer(ctx context.Context, evt event.Event) error {
	data, ok := evt.Data.(event.AgentFinalAnswerData)
	if !ok {
		return nil
	}

	h.mu.Lock()
	if h.failureTerminal != nil || h.errorEmitted {
		// Once the turn failed, late answer chunks must not populate content
		// or turn a partial stream into the final answer.
		h.mu.Unlock()
		return nil
	}
	if _, exists := h.eventStartTimes[evt.ID]; !exists {
		h.eventStartTimes[evt.ID] = time.Now()
	}

	// Emit a one-shot TTFB log the first time *any* answer chunk reaches
	// the stream handler. This lets us compare the backend's "request in →
	// first token out" timing against the frontend-observed TTFB and pin
	// down where latency lives (network vs server vs LLM).
	if !h.ttfbLogged && !h.receivedAt.IsZero() {
		h.ttfbLogged = true
		ttfb := time.Since(h.receivedAt)
		logger.GetLogger(h.ctx).Infof("TTFB:first_answer_chunk request_id=%s, session_id=%s, ttfb_ms=%d",
			h.requestID, h.sessionID, ttfb.Milliseconds())
	}

	// Calculate duration if done
	var metadata map[string]interface{}
	if data.Done {
		startTime := h.eventStartTimes[evt.ID]
		duration := time.Since(startTime)
		metadata = map[string]interface{}{
			"event_id":     evt.ID,
			"duration_ms":  duration.Milliseconds(),
			"completed_at": time.Now().Unix(),
		}
		delete(h.eventStartTimes, evt.ID)
	} else {
		metadata = map[string]interface{}{
			"event_id": evt.ID,
		}
	}
	if data.IsFallback {
		metadata["is_fallback"] = true
	}
	// The completion cap cut this answer off. Carried on every chunk and on
	// the Done marker: a live-streamed answer only learns of the cap at the
	// close, and the metadata is persisted with the stream event so a replay
	// still shows the notice.
	if data.Truncated {
		metadata["truncated"] = true
	}
	h.mu.Unlock()

	// Append this chunk to stream (frontend will accumulate by event ID)
	if err := h.appendPublication(ctx, interfaces.StreamEvent{
		ID:        evt.ID,
		Type:      types.ResponseTypeAnswer,
		Content:   data.Content, // Just this chunk
		Done:      data.Done,
		Timestamp: time.Now(),
		Data:      metadata,
	}); err != nil {
		logger.GetLogger(h.ctx).Error("Append answer event to stream failed", "error", err)
		return err
	}
	// A candidate becomes local published content only after the actual frame
	// append succeeds. Failed or timed-out attempts never populate the draft.
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.failureTerminal != nil || h.errorEmitted {
		return nil
	}
	if data.Content != "" {
		seg := h.findAnswerSegment(evt.ID)
		if seg == nil {
			seg = &answerSegment{id: evt.ID}
			h.answerSegments = append(h.answerSegments, seg)
		}
		seg.content += data.Content
		h.finalAnswer = h.composeFinalAnswer()
	}
	if data.IsFallback {
		h.assistantMessage.IsFallback = true
	}

	return nil
}

// appendPublication bounds one synchronous source frame without changing the
// scoped manager's live proof checks or treating an uncertain write as pending.
func (h *AgentStreamHandler) appendPublication(ctx context.Context, frame interfaces.StreamEvent) error {
	work, cancel := event.PublicationContext(ctx, h.ctx)
	defer cancel()
	appendFrame := func() error {
		return h.streamManager.AppendEvent(work, h.sessionID, h.assistantMessageID, frame)
	}
	if _, scoped := h.streamManager.(*scopedProofStreamManager); scoped {
		return appendFrame()
	}
	return event.CommitPublication(work, appendFrame)
}

// handleReflection handles agent reflection events
func (h *AgentStreamHandler) handleReflection(ctx context.Context, evt event.Event) error {
	data, ok := evt.Data.(event.AgentReflectionData)
	if !ok {
		return nil
	}

	// Append this chunk to stream (frontend will accumulate by event ID)
	if err := h.streamManager.AppendEvent(h.ctx, h.sessionID, h.assistantMessageID, interfaces.StreamEvent{
		ID:        evt.ID,
		Type:      types.ResponseTypeReflection,
		Content:   data.Content, // Just this chunk
		Done:      data.Done,
		Timestamp: time.Now(),
	}); err != nil {
		logger.GetLogger(h.ctx).Error("Append reflection event to stream failed", "error", err)
	}

	return nil
}

// handleError handles error events
func (h *AgentStreamHandler) handleError(ctx context.Context, evt event.Event) error {
	data, ok := evt.Data.(event.ErrorData)
	if !ok {
		return nil
	}

	// Build error metadata
	metadata := map[string]interface{}{
		"stage": data.Stage,
		"error": data.Error,
	}
	if data.StopReason != "" {
		metadata["stop_reason"] = data.StopReason
	}
	if data.DeadlineOrigin != "" {
		metadata["deadline_origin"] = data.DeadlineOrigin
	}

	// A late error must never clear an already verified successful answer or
	// replace its terminal with a failure projection.
	h.mu.Lock()
	if h.assistantMessage != nil && h.assistantMessage.IsCompleted &&
		h.assistantMessage.ExecutionContext.KnowledgeEvidenceVerified {
		h.mu.Unlock()
		return nil
	}

	// Record safe failure metadata for the single terminal write and ignore
	// duplicate error emissions from engine/service layers.
	if s := h.streamContext; s != nil {
		if event.HasPendingInputDenial(ctx) || data.ErrorCode == "access_denied" &&
			!s.pendingInputFailure.Load() && !event.HasPendingInputFailure(ctx) {
			s.pendingInputDenied.Store(true)
			s.pendingInputFailure.Store(false)
		}
	}
	duplicate := h.errorEmitted && h.failureTerminal != nil
	if !duplicate {
		h.errorEmitted = true
		previous := types.CloneMessageExecutionTerminal(h.failureTerminal)
		code := safeExecutionErrorCode(data.ErrorCode)
		h.failureTerminal = types.NormalizeMessageExecutionTerminal(&types.MessageExecutionTerminal{
			State: types.MessageExecutionTerminalStateFailed, Code: code,
			Stage: data.Stage, StopReason: data.StopReason, DeadlineOrigin: data.DeadlineOrigin,
			TotalSteps: data.TotalSteps, ToolCalls: data.ToolCalls, DurationMs: data.DurationMs,
		})
		if previous != nil {
			mergeFailureCause(h.failureTerminal, previous)
		}
		h.projectBoundUsageLocked()
	}
	terminal := types.CloneMessageExecutionTerminal(h.failureTerminal)
	h.mu.Unlock()
	if duplicate {
		return nil
	}
	if s := h.streamContext; s != nil {
		s.setFailureTerminal(terminal)
		if event.HasPendingInputFailure(ctx) && !s.pendingInputDenied.Load() {
			s.pendingInputFailure.Store(true)
		}
	}

	// Append error event to stream
	if err := h.streamManager.AppendEvent(h.ctx, h.sessionID, h.assistantMessageID, interfaces.StreamEvent{
		ID:        evt.ID,
		Type:      types.ResponseTypeError,
		Content:   data.Error,
		Done:      true,
		Timestamp: time.Now(),
		Data:      metadata,
	}); err != nil {
		logger.GetLogger(h.ctx).Error("Append error event to stream failed", "error", err)
		return err
	}

	return nil
}

// handleSessionTitle handles session title update events
func (h *AgentStreamHandler) handleSessionTitle(ctx context.Context, evt event.Event) error {
	data, ok := evt.Data.(event.SessionTitleData)
	if !ok {
		return nil
	}

	// Use background context for title event since it may arrive after stream completion
	bgCtx := context.Background()

	// Append title event to stream
	if err := h.streamManager.AppendEvent(bgCtx, h.sessionID, h.assistantMessageID, interfaces.StreamEvent{
		ID:        evt.ID,
		Type:      types.ResponseTypeSessionTitle,
		Content:   data.Title,
		Done:      true,
		Timestamp: time.Now(),
		Data: map[string]interface{}{
			"session_id": data.SessionID,
			"title":      data.Title,
		},
	}); err != nil {
		logger.GetLogger(h.ctx).Warn("Append session title event to stream failed (stream may have ended)", "error", err)
	}

	return nil
}

// handleUserMessageInjected forwards a mid-run message injection to the
// user-visible stream so the frontend can flip its optimistic "queued"
// bubble into a normal message of the running turn. The event carries the
// steer ID the client generated queue time, so correlation is exact.
func (h *AgentStreamHandler) handleUserMessageInjected(_ context.Context, evt event.Event) error {
	data, ok := evt.Data.(event.UserMessageInjectedData)
	if !ok {
		return nil
	}

	if err := h.streamManager.AppendEvent(h.ctx, h.sessionID, h.assistantMessageID, interfaces.StreamEvent{
		ID:        evt.ID,
		Type:      types.ResponseTypeUserMessageInjected,
		Done:      true,
		Timestamp: time.Now(),
		Data: map[string]interface{}{
			"steer_id":        data.SteerID,
			"message_id":      data.MessageID,
			"content":         data.Content,
			"user_message_id": data.UserMessageID,
		},
	}); err != nil {
		logger.GetLogger(h.ctx).Error("Append user message injected event to stream failed", "error", err)
	}
	return nil
}

// handleComplete handles agent complete events
func (h *AgentStreamHandler) handleComplete(ctx context.Context, evt event.Event) error {
	data, ok := evt.Data.(event.AgentCompleteData)
	if !ok {
		return nil
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	if h.assistantMessage == nil || data.MessageID != h.assistantMessageID {
		return nil
	}
	if h.usageSettlement != nil {
		return nil
	} // repeats and other turns cannot mutate DB or SSE
	if incoming := data.UsageSettlement; incoming != nil &&
		(!incoming.Matches(h.sessionID, h.assistantMessageID, h.requestID) ||
			!incoming.Matches(h.assistantMessage.SessionID, h.assistantMessage.ID, h.assistantMessage.RequestID)) {
		return nil
	}

	// Update assistant message with final data
	if data.MessageID == h.assistantMessageID {
		// h.assistantMessage.Content = data.FinalAnswer
		h.assistantMessage.IsCompleted = true
		h.assistantMessage.AgentDurationMs = data.TotalDurationMs
		failure := types.CloneMessageExecutionTerminal(data.Failure)
		if h.streamContext != nil {
			if sealed := h.streamContext.getFailureTerminal(); sealed != nil {
				if failure == nil {
					failure = sealed
				} else {
					mergeSealedFailureCause(failure, sealed)
				}
			}
		}
		failed := failure != nil
		if failed {
			terminal := failure
			mergeFailureCause(terminal, h.failureTerminal)
			if h.streamContext != nil {
				mergeSealedFailureCause(terminal, h.streamContext.getFailureTerminal())
			}
			// Keep the real safe execution counters on a failed turn: the
			// completion event still knows the steps/duration the failed round
			// actually performed.
			terminal.TotalSteps = max(terminal.TotalSteps, data.TotalSteps)
			terminal.DurationMs = max(terminal.DurationMs, data.TotalDurationMs)
			if steps, ok := data.AgentSteps.([]types.AgentStep); ok && len(steps) > 0 {
				terminal.TotalSteps = max(terminal.TotalSteps, len(steps))
				toolCalls := 0
				for _, step := range steps {
					toolCalls += len(step.ToolCalls)
				}
				terminal.ToolCalls = max(terminal.ToolCalls, toolCalls)
			}
			h.assistantMessage.ExecutionContext.ExecutionTerminal = terminal
			h.failureTerminal = types.CloneMessageExecutionTerminal(terminal)
		} else if h.failureTerminal != nil && !h.assistantMessage.ExecutionContext.KnowledgeEvidenceVerified {
			// The engine already emitted the failure; retain the safe terminal
			// instead of showing a successful completion for a failed turn.
			failed = true
			terminal := types.CloneMessageExecutionTerminal(h.failureTerminal)
			h.assistantMessage.ExecutionContext.ExecutionTerminal = terminal
		}
		if h.failureTerminal == nil && h.assistantMessage.ExecutionContext.ExecutionTerminal != nil {
			h.failureTerminal = types.CloneMessageExecutionTerminal(
				h.assistantMessage.ExecutionContext.ExecutionTerminal)
		}
		if failed && h.assistantMessage.ExecutionContext.KnowledgeScope != nil {
			h.assistantMessage.Content = ""
			h.assistantMessage.KnowledgeReferences = nil
			h.assistantMessage.ExecutionContext.KnowledgeEvidence = nil
			h.assistantMessage.ExecutionContext.KnowledgeEvidenceVerified = false
			h.knowledgeRefs, h.answerSegments = nil, nil
			h.finalAnswer = ""
		}

		// Update knowledge references if provided. A failed terminal never
		// carries answer content or source references.
		if !failed && len(data.KnowledgeRefs) > 0 {
			knowledgeRefs := make([]*types.SearchResult, 0, len(data.KnowledgeRefs))
			for _, ref := range data.KnowledgeRefs {
				if sr, ok := ref.(*types.SearchResult); ok {
					knowledgeRefs = append(knowledgeRefs, sr)
				}
			}
			h.assistantMessage.KnowledgeReferences = knowledgeRefs
		}

		if !failed {
			h.assistantMessage.Content += data.FinalAnswer
		}

		// Update agent steps if provided
		if data.AgentSteps != nil {
			if steps, ok := data.AgentSteps.([]types.AgentStep); ok {
				h.assistantMessage.AgentSteps = agenttools.SanitizeAgentStepsForStorage(steps)
			}
		}

		// Persist the turn's aggregated LLM usage with the message so history
		// reads still carry it after the live stream is gone.
		if usage, ok := data.Usage.(*types.TokenUsage); ok && usage != nil {
			h.assistantMessage.Usage = usage
		}

		// Only the bound engine cut owns final accounting; old error/seal
		// terminals keep their cause but never replace these usage fields.
		if incoming := data.UsageSettlement; h.usageSettlement == nil &&
			incoming.Matches(h.sessionID,
				h.assistantMessageID,
				h.requestID) {

			h.usageSettlement = types.CloneAgentUsageSettlement(incoming)
		}
		// A cut is immutable: duplicate completion or another execution using
		// the same request cannot replace the already-bound turn's snapshot.
		h.projectBoundUsageLocked()
		if h.streamContext != nil && h.failureTerminal != nil {
			h.streamContext.setFailureTerminal(h.failureTerminal)
		}

		// Check point /workspace before draining artifacts. Every tool has
		// finished, and the turn's sandbox lease is still held, so the sandbox
		// is guaranteed to still be here.
		//
		// This runs on every exit path, including cancelled and errored turns.
		// Skipping unsuccessful turns would fold their file changes into the
		// NEXT turn's commit, so forking at that next turn would silently pick
		// up the cancelled turn's edits.
		//
		// Best-effort throughout: a nil checkpoint just means this message
		// cannot serve as a fork point.
		if h.checkpointer != nil && h.sandboxIDLookup != nil {
			checkpointCtx := context.WithoutCancel(h.ctx)
			if sandboxID, ok := h.sandboxIDLookup.BoundSandboxID(checkpointCtx, h.sessionID); ok {
				h.assistantMessage.SandboxCheckpoint = h.checkpointer.Checkpoint(
					checkpointCtx, h.sessionID, sandboxID, h.assistantMessageID,
				)
			}
		}

		// Drain skill-generated files from the sandbox into persistent
		// storage. Best-effort: any failure is logged and the turn is
		// persisted without artifacts. Collect is a no-op when either the
		// collector wasn't wired in, no sandbox is bound, or no files were
		// produced — those cases must not disturb the completion path.
		//
		// Layouts without a separate output tree must not be collected
		// (scanning Root would upload the whole project). Remote backends keep
		// skills.ArtifactOutputDir(), or layout.OutputDir when advertised.
		var previous types.MessageArtifacts
		if h.artifactCollector != nil {
			collectCtx := context.WithoutCancel(h.ctx)
			var artifacts types.MessageArtifacts
			if collectDir, skip := h.artifactCollector.CollectTarget(collectCtx, h.sessionID); !skip {
				if collectDir == "" {
					collectDir = skills.ArtifactOutputDir()
				}
				var err error
				artifacts, err = h.artifactCollector.CollectWithNotify(
					collectCtx,
					h.sessionID,
					h.assistantMessageID,
					h.tenantID,
					collectDir,
					h.emitArtifactsPending,
				)
				if err != nil {
					logger.GetLogger(h.ctx).Warnf(
						"artifact collect failed session=%s message=%s: %v",
						h.sessionID, h.assistantMessageID, err,
					)
				}
			}

			// Resolve the files the answer names against this turn's artifacts
			// AND the ones already recorded for the session.
			//
			// A turn can legitimately reference a file it did not regenerate.
			// The first turn after a session fork is restored to the fork point,
			// so every unchanged file is de-duplicated out of `artifacts` — yet
			// the model still writes `sandbox:<name>` for it. Gating the
			// rewrite on `artifacts` alone would leave those references
			// unnormalized, and the client resolves names only against the
			// message's own artifact list, so they would render as missing
			// files.
			// KnownArtifacts is oldest-first. Name matching is first-wins, so
			// this turn shadows a regenerated file, then the latest known
			// version (the fork-point file) beats earlier ones of the same name.
			known := h.artifactCollector.SessionArtifacts(collectCtx, h.sessionID)
			referenced := referencedArtifacts(
				h.assistantMessage.Content,
				mergeArtifactLists(artifacts, artifactsNewestFirst(known)),
			)
			previous = historyOnlyArtifacts(referenced, artifacts)

			if attached := mergeArtifactLists(h.assistantMessage.Artifacts, artifacts, referenced); len(attached) > 0 {
				h.assistantMessage.Artifacts = attached
				// The answer text names generated files the way the model saw
				// them in the sandbox. Bind those names to artifact indices now
				// that the index space is final, so a reloaded conversation
				// renders them instead of showing a broken link.
				h.assistantMessage.Content = rewriteArtifactReferences(
					h.assistantMessage.Content, attached,
				)
				logger.GetLogger(h.ctx).Infof(
					"artifact collect attached %d file(s) to message=%s session=%s",
					len(attached), h.assistantMessageID, h.sessionID,
				)
			}
			// A reused reference is owned by this message too, so deleting the
			// message that first produced the file cannot invalidate it.
			h.artifactCollector.BindArtifactsToMessage(collectCtx, h.assistantMessageID, previous)
		}
		h.assistantMessage.Content = types.ClarifyArtifactVersions(h.assistantMessage.Content,
			h.assistantMessage.Artifacts, previous, types.LanguageFromContextOrDefault(h.ctx))
	}

	// Fallback: if no answer events were streamed but we have a final answer,
	// emit it as answer events so the frontend can render it properly.
	// This guards against edge cases where the LLM stops without calling final_answer.
	if data.Failure == nil && h.failureTerminal == nil &&
		!h.assistantMessage.ExecutionContext.KnowledgeEvidenceVerified &&
		h.finalAnswer == "" && data.FinalAnswer != "" {
		logger.GetLogger(h.ctx).Warnf(
			"No answer events were streamed, emitting fallback answer (len=%d). "+
				"This typically happens when: (1) model stopped naturally and content was sent as thought events, "+
				"or (2) Ollama model returned tool calls non-incrementally. "+
				"total_steps=%d, total_duration_ms=%d",
			len(data.FinalAnswer), data.TotalSteps, data.TotalDurationMs,
		)
		fallbackID := fmt.Sprintf("answer-fallback-%d", time.Now().UnixMilli())
		if err := h.streamManager.AppendEvent(h.ctx, h.sessionID, h.assistantMessageID, interfaces.StreamEvent{
			ID:        fallbackID,
			Type:      types.ResponseTypeAnswer,
			Content:   data.FinalAnswer,
			Done:      false,
			Timestamp: time.Now(),
			Data: map[string]interface{}{
				"event_id":    fallbackID,
				"is_fallback": true,
			},
		}); err != nil {
			logger.GetLogger(h.ctx).Errorf("Append fallback answer event failed: %v", err)
		}
		if err := h.streamManager.AppendEvent(h.ctx, h.sessionID, h.assistantMessageID, interfaces.StreamEvent{
			ID:        fallbackID,
			Type:      types.ResponseTypeAnswer,
			Content:   "",
			Done:      true,
			Timestamp: time.Now(),
			Data: map[string]interface{}{
				"event_id":    fallbackID,
				"is_fallback": true,
			},
		}); err != nil {
			logger.GetLogger(h.ctx).Errorf("Append fallback answer done event failed: %v", err)
		}
	}

	// Prepare completion metadata. Publishing must wait for the caller to save
	// Content/AgentSteps/Artifacts: message-scoped file requests authorize against
	// that persisted output as soon as the client receives this event.
	completeData := map[string]interface{}{
		"total_steps":       data.TotalSteps,
		"total_duration_ms": data.TotalDurationMs,
		"final_content":     h.assistantMessage.Content,
	}
	// Attach the freshly-collected artifacts so the frontend can render the
	// download button without waiting for a page refresh. We strip the
	// storage URL and any other server-only fields via publicArtifactViews
	// — clients only ever download through /artifacts/:index which enforces
	// tenant ownership.
	if len(h.assistantMessage.Artifacts) > 0 {
		completeData["artifacts"] = publicArtifactViews(h.assistantMessage.Artifacts)
	}
	// Carry the turn's aggregated LLM usage both inside data (map consumers)
	// and on the typed event field, which buildStreamResponse promotes to the
	// response's top-level usage.
	turnUsage, _ := data.Usage.(*types.TokenUsage)
	if cut := h.usageSettlement; cut != nil {
		turnUsage = types.CloneUsage(cut.Usage)
		completeData["usage_partial"] = cut.Partial
	}
	if turnUsage != nil {
		completeData["usage"] = turnUsage
	}
	if terminal := h.failureTerminalForComplete(); terminal != nil {
		completeData["failure"] = terminal
	}
	h.completionEvent = &interfaces.StreamEvent{
		ID:        evt.ID,
		Type:      types.ResponseTypeComplete,
		Content:   "",
		Done:      true,
		Timestamp: time.Now(),
		Data:      completeData,
		Usage:     turnUsage,
	}

	return nil
}

// failureTerminalForComplete returns the locked handler's safe failure terminal.
// Callers must hold h.mu.
func (h *AgentStreamHandler) failureTerminalForComplete() *types.MessageExecutionTerminal {
	if h == nil {
		return nil
	}
	if h.failureTerminal != nil {
		return types.CloneMessageExecutionTerminal(h.failureTerminal)
	}
	if h.assistantMessage != nil && h.assistantMessage.ExecutionContext.ExecutionTerminal != nil {
		return types.CloneMessageExecutionTerminal(h.assistantMessage.ExecutionContext.ExecutionTerminal)
	}
	return nil
}

func safeExecutionErrorCode(code string) string {
	switch code {
	case "deadline_exceeded", "cancelled", "access_denied", "coverage_timeout",
		"execution_error", "persistence_error", "synthesis_failed", "unknown":
		return code
	default:
		return "execution_error"
	}
}

// publishCompletion is called only after UpdateMessage succeeds. Keep it
// separate from handleComplete so steering handoff and final persistence retain
// their existing order, including on cancellation and quick-answer turns.
func (h *AgentStreamHandler) publishCompletion(ctx context.Context) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.completionEvent == nil {
		return nil
	}
	if h.failureReadback {
		return access.ErrForbidden
	}
	if err := h.streamManager.AppendEvent(ctx, h.sessionID, h.assistantMessageID, *h.completionEvent); err != nil {
		return err
	}
	h.completionEvent = nil
	return nil
}

// emitArtifactsPending tells the live UI that sandbox files exist and are
// being uploaded. It must not take h.mu — Collect calls it while
// handleComplete already holds the lock.
func (h *AgentStreamHandler) emitArtifactsPending(count int) {
	if h == nil || h.streamManager == nil || count <= 0 {
		return
	}
	if err := h.streamManager.AppendEvent(h.ctx, h.sessionID, h.assistantMessageID, interfaces.StreamEvent{
		ID:        fmt.Sprintf("artifacts-pending-%d", time.Now().UnixMilli()),
		Type:      types.ResponseTypeArtifactsPending,
		Timestamp: time.Now(),
		Data: map[string]interface{}{
			"count": count,
		},
	}); err != nil {
		logger.GetLogger(h.ctx).Warnf(
			"append artifacts_pending failed session=%s message=%s: %v",
			h.sessionID, h.assistantMessageID, err,
		)
	}
}

// publicArtifactViews returns a redacted view of the artifact list suitable
// for direct serialization onto the SSE stream. The physical storage path is
// stripped; the resource handle is kept because it is what the answer body
// references, and the frontend needs it to tie an inline reference to the file
// it names. Bytes are fetched through /artifacts/:index/download.
func publicArtifactViews(list types.MessageArtifacts) []map[string]interface{} {
	out := make([]map[string]interface{}, 0, len(list))
	for i, a := range list {
		out = append(out, map[string]interface{}{
			"index":       i,
			"handle":      artifactHandle(a),
			"file_name":   a.FileName,
			"file_type":   a.FileType,
			"file_size":   a.FileSize,
			"source_path": a.SourcePath,
			"mod_time":    a.ModTime,
			"created_at":  a.CreatedAt,
		})
	}
	return out
}

// handleCommandOutput forwards UI-only progress without adding partial output
// to the model conversation or completing the tool call.
func (h *AgentStreamHandler) handleCommandOutput(_ context.Context, evt event.Event) error {
	data, ok := evt.Data.(event.CommandOutputData)
	if !ok || data.ToolCallID == "" {
		return nil
	}
	return h.streamManager.AppendEvent(h.ctx, h.sessionID, h.assistantMessageID, interfaces.StreamEvent{
		ID: evt.ID, Type: types.ResponseTypeCommandOutput, Timestamp: time.Now(),
		Data: map[string]interface{}{
			"tool_call_id": data.ToolCallID, "command": data.Command,
			"started_at": data.StartedAt, "output": data.Output, "done": data.Done,
		},
	})
}

// projectBoundUsageLocked is accounting projection only, never authorization.
// The caller holds h.mu; the bound snapshot is immutable and detached.
func (h *AgentStreamHandler) projectBoundUsageLocked() {
	cut := h.usageSettlement
	if h.settledUsage != nil {
		cut = h.settledUsage
	}
	if !cut.Matches(h.sessionID, h.assistantMessageID, h.requestID) || h.assistantMessage == nil {
		return
	}
	h.assistantMessage.Usage = types.CloneUsage(cut.Usage)
	h.assistantMessage.ExecutionContext.UsagePartial = cut.Partial
	terminal := types.CloneMessageExecutionTerminal(h.failureTerminal)
	if other := h.assistantMessage.ExecutionContext.ExecutionTerminal; other != nil {
		if terminal == nil {
			terminal = types.CloneMessageExecutionTerminal(other)
		} else {
			terminal.TotalSteps = max(terminal.TotalSteps, other.TotalSteps)
			terminal.ToolCalls = max(terminal.ToolCalls, other.ToolCalls)
			terminal.DurationMs = max(terminal.DurationMs, other.DurationMs)
			mergeFailureCause(terminal, other)
		}
	}
	if h.streamContext != nil {
		if sealed := h.streamContext.getFailureTerminal(); sealed != nil {
			if terminal == nil {
				terminal = types.CloneMessageExecutionTerminal(sealed)
			} else {
				terminal.TotalSteps = max(terminal.TotalSteps, sealed.TotalSteps)
				terminal.ToolCalls = max(terminal.ToolCalls, sealed.ToolCalls)
				terminal.DurationMs = max(terminal.DurationMs, sealed.DurationMs)
				mergeSealedFailureCause(terminal, sealed)
			}
		}
	}
	if h.settledFailure != nil {
		terminal = types.CloneMessageExecutionTerminal(h.settledFailure)
	}
	if terminal != nil {
		terminal.Usage = types.NormalizeTerminalUsage(cut.Usage)
		terminal.UsagePartial = cut.Partial
		terminal.UsageComplete = terminal.Usage != nil && !cut.Partial
		h.failureTerminal = terminal
		if h.streamContext != nil {
			h.streamContext.projectBoundFailureUsage(cut)
		}
		h.assistantMessage.ExecutionContext.ExecutionTerminal = types.CloneMessageExecutionTerminal(terminal)
		h.assistantMessage.ExecutionTerminal = types.CloneMessageExecutionTerminal(terminal)
	}
	// Execute emits EventError after EventAgentComplete. Keep the pending
	// completion projection consistent if the error contributes a stronger cause.
	if h.completionEvent != nil {
		h.completionEvent.Usage = types.CloneUsage(cut.Usage)
		if data := h.completionEvent.Data; data != nil {
			delete(data, "usage")
			if cut.Usage != nil {
				data["usage"] = types.CloneUsage(cut.Usage)
			}
			data["usage_partial"] = cut.Partial
			if terminal != nil {
				data["failure"] = types.CloneMessageExecutionTerminal(terminal)
			}
		}
	}
}
