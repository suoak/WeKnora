package session

import (
	"context"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/google/uuid"
)

// The normal SSE clone intentionally outlives a disconnected HTTP request.
// The trusted handoff's base is already detached from HTTP and freshly admitted
// by claimPendingInputFollowUp. Keep its standard cancellation chain intact;
// a custom Value overlay hides context's private cancelCtx key and delays it.
func pendingInputAsyncParent(base context.Context, req *qaRequestContext) context.Context {
	if req.pendingHandoffCancel != nil {
		return base
	}
	return logger.CloneContext(base)
}

// The capability is optional. Never fall back to the compatibility reader,
// random-ID message writes, overwrite claims, or a consume-flag late sweep.
func (h *Handler) claimPendingInputFollowUp(ctx context.Context,
	previous *qaRequestContext, s *sseStreamContext,
) (ret *qaRequestContext) {
	store, supported := h.messageService.(interfaces.PendingInputMessageStore)
	lifecycle, canClaim := h.streamManager.(interfaces.PendingInputLifecycle)
	reader, strict := h.streamManager.(interface {
		ReadSteerEventsStrict(context.Context, string, string) ([]interfaces.StreamEvent, error)
	})
	if !supported || !canClaim || !strict || previous.session == nil || s.assistantMessage == nil ||
		previous.requestID == "" || previous.sessionID != previous.session.ID ||
		s.assistantMessage.SessionID != previous.sessionID || s.assistantMessage.RequestID != previous.requestID {
		return nil
	}
	live, run, err := h.streamManager.GetLiveRun(ctx, previous.sessionID)
	if err != nil || live != s.assistantMessage.ID || run != previous.requestID {
		return nil
	}
	all, err := reader.ReadSteerEventsStrict(ctx, previous.sessionID, s.assistantMessage.ID)
	if err != nil {
		return nil
	}
	for _, row := range all {
		delivery, valid := row.Data["delivery"].(string)
		_, hasConsumed := row.Data[steerDataConsumed]
		_, consumedIsBool := row.Data[steerDataConsumed].(bool)
		if row.ID == "" || row.Type != types.ResponseTypeSteer || strings.TrimSpace(row.Content) == "" ||
			!valid || delivery != steerDeliveryInject && delivery != steerDeliveryAfter ||
			hasConsumed && !consumedIsBool {
			return nil
		}
	}
	injected := map[string]struct{}{}
	if s.steerSink != nil {
		injected = s.steerSink.InjectedIDs()
	}
	backlog := selectSteerBacklog(all, injected)
	if len(backlog) == 0 || h.steerExitMode(ctx, previous, s) != steerExitFollowUp {
		return nil
	}
	key := interfaces.PendingInputKey{
		TenantID: previous.session.TenantID, SessionID: previous.sessionID, OwnerID: previous.session.UserID,
		SourceMessage: s.assistantMessage.ID, SourceRun: previous.requestID, EventID: backlog[0].ID,
	}
	if !key.Valid() {
		return nil
	}
	child, cancel := context.WithCancel(ctx)
	token := uuid.NewString()
	var follow qaRequestContext
	attempted, persisted := false, false
	defer func() {
		if ret == nil {
			if persisted {
				h.sealUnstartedPending(ctx, &follow)
			}
			if attempted {
				_ = lifecycle.FinishPendingInput(ctx, key, token, false)
			}
			cancel()
		}
	}()
	follow = *previous
	follow.ctx = child
	follow.pendingHandoffCancel = cancel
	follow.query, follow.userInput = backlog[0].Content, backlog[0].Content
	follow.channel = getString(backlog[0].Data, "channel")
	if follow.channel == "" {
		follow.channel = "web"
	}
	requested, err := steerKnowledgeScope(backlog[0].Data)
	if err != nil {
		return nil
	}
	if requested != nil && !knowledgeScopesEquivalent(requested, follow.knowledgeScope) {
		follow.knowledgeBaseIDs, follow.knowledgeIDs = nil, nil
		follow.tagIDs, follow.tagScopes = nil, nil
	}
	h.applyFollowUpMentions(child, &follow, backlog[0].Data["mentioned_items"])
	if err := h.refreshSteerKnowledgeScope(child, &follow, backlog[0].Data); err != nil {
		return nil
	}
	userID, assistantID, requestID := key.IDs()
	follow.requestID, follow.userMessageID = requestID, userID
	// The trusted successor is a new execution identity. Keep the standard
	// cancel chain while replacing the source request inherited by Execute.
	follow.ctx = context.WithValue(follow.ctx, types.RequestIDContextKey, requestID)
	follow.userCreatedAt = time.Now()
	execution := s.assistantMessage.ExecutionContext
	attachKnowledgeScopeSnapshot(&execution, follow.knowledgeScope)
	execution.KnowledgeEvidence, execution.KnowledgeEvidenceVerified = nil, false
	execution.ExecutionTerminal = nil
	execution.UsagePartial = false
	follow.assistantMessage = &types.Message{
		ID: assistantID, SessionID: follow.sessionID, RequestID: requestID, Role: "assistant",
		CreatedAt: time.Now(), Channel: follow.channel, ExecutionContext: execution,
		AgentID: s.assistantMessage.AgentID, AgentTenantID: s.assistantMessage.AgentTenantID,
		ModelID: s.assistantMessage.ModelID,
	}
	follow.suggestionAttribution, follow.questionOrigin = nil, nil
	follow.steerSink, follow.streamCtx = nil, nil
	follow.images, follow.attachments, follow.attachmentIDs, follow.attachmentMetas = nil, nil, nil, nil
	follow.skipSSE, follow.turnLeaseHeld = true, false
	follow.steerCarryOver = nil // The single atomic transfer owns every remaining queue record.
	user := &types.Message{
		ID: userID, SessionID: follow.sessionID, RequestID: requestID, Role: "user", Content: follow.userInput,
		CreatedAt: follow.userCreatedAt, IsCompleted: true,
		Channel: follow.channel, MentionedItems: follow.mentionedItems,
		ExecutionContext: types.MessageExecutionContext{
			AuthenticatedResources: child.Value(types.WebWorkspaceAccessContextKey) != nil ||
				child.Value(types.WebKnowledgeAccessContextKey) != nil,
		},
	}
	follow.pendingLifecycleKey, follow.pendingLifecycleToken = &key, token
	attempted = true
	winner, err := lifecycle.PreparePendingInput(follow.ctx, key, token, all, backlog)
	if err != nil || !winner {
		return nil
	}
	// Reserve before touching history, then recheck the full explicit scope.
	if err := h.refreshSteerKnowledgeScope(follow.ctx, &follow, backlog[0].Data); err != nil {
		return nil
	}
	persisted = true
	savedUser, savedAssistant, err := store.PersistPendingInputPair(follow.ctx, key, user, follow.assistantMessage)
	if err != nil || savedUser == nil || savedAssistant == nil || savedUser.ID != userID ||
		savedAssistant.ID != assistantID || savedUser.SessionID != key.SessionID ||
		savedAssistant.SessionID != key.SessionID || savedUser.RequestID != requestID ||
		savedAssistant.RequestID != requestID || savedUser.Role != "user" || savedAssistant.Role != "assistant" ||
		savedAssistant.IsCompleted || savedUser.Content != follow.userInput || savedAssistant.Content != "" ||
		len(savedAssistant.KnowledgeReferences) != 0 || savedAssistant.ExecutionContext.KnowledgeEvidenceVerified ||
		len(savedAssistant.ExecutionContext.KnowledgeEvidence) != 0 {
		return nil // Never roll back stable rows after a failed or uncertain transaction acknowledgement.
	}
	follow.userCreatedAt, follow.assistantMessage = savedUser.CreatedAt, savedAssistant
	if h.steerExitMode(ctx, previous, s) != steerExitFollowUp {
		return nil
	}
	s.pendingHandoffMu.Lock()
	stopped := s.userStopped.Load() || s.pendingHandoffCancel != nil
	if !stopped {
		s.pendingHandoffCancel = cancel
	}
	s.pendingHandoffMu.Unlock()
	if stopped || h.steerExitMode(ctx, previous, s) != steerExitFollowUp {
		return nil
	}
	// Admission is live again after storage I/O. The successor's ordinary QA
	// admission and every source check still run; this is no cached grant.
	if err := h.refreshSteerKnowledgeScope(follow.ctx, &follow, backlog[0].Data); err != nil {
		return nil
	}
	if s.userStopped.Load() || s.pendingInputDenied.Load() || follow.ctx.Err() != nil {
		return nil
	}
	return &follow
}
