package session

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/storageurl"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/gin-gonic/gin"
)

const scopedStreamRetry = "Knowledge access changed or source evidence is unavailable; please retry."

func streamSourceFree(t types.ResponseType) bool {
	return t == types.ResponseTypeAgentQuery || t == types.ResponseTypeSessionTitle || t == "stop"
}

func (h *Handler) streamAuthMessage(ctx context.Context, session, message string) (*types.Message, error) {
	if h.messageService == nil {
		return nil, access.ErrForbidden
	}
	if service, ok := h.messageService.(interfaces.MessageStreamEvidenceService); ok {
		return service.GetMessageStreamAuth(ctx, session, message)
	}
	// Older adapters retain their legacy behavior. A scoped marker discovered
	// through this fallback cannot authorize a stream without the proof API.
	row, err := h.messageService.GetMessage(ctx, session, message)
	if err == nil && access.IsScopedMessage(row) {
		return nil, access.ErrForbidden
	}
	return row, err
}

func (h *Handler) authorizeStreamMessage(ctx context.Context, message *types.Message) error {
	if !access.IsScopedMessage(message) {
		return nil
	}
	_, _, err := access.AuthorizeScopedMessageStream(ctx, message, access.WebScopedMessageDeps{
		Resolver: h.webWorkspaceAccess, KnowledgeBases: h.knowledgebaseService, Documents: h.knowledgeService,
	})
	return err
}

func (h *Handler) checkScopedStreamFrame(ctx context.Context, session, message string) error {
	row, err := h.streamAuthMessage(ctx, session, message)
	if err != nil {
		return err
	}
	if row == nil || !access.IsScopedMessage(row) {
		return access.ErrForbidden
	}
	return h.authorizeStreamMessage(ctx, row)
}

func scopedStreamHTTPError(c *gin.Context, err error) {
	status := http.StatusForbidden
	if errors.Is(err, access.ErrScopedStreamEvidencePending) {
		status = http.StatusConflict
	}
	if errors.Is(err, access.ErrUnauthorized) {
		status = http.StatusUnauthorized
	}
	c.JSON(status, gin.H{"error": "Source evidence unavailable; retry the request"})
}

func scopedStreamFailure(c *gin.Context, request string) {
	writeStreamResponse(c, &types.StreamResponse{
		ID: request, ResponseType: types.ResponseTypeError,
		Content: scopedStreamRetry, Done: true, FinishReason: types.FinishReasonIncomplete,
	})
}

func (h *Handler) emitScopedStreamEvent(ctx context.Context, c *gin.Context, event interfaces.StreamEvent,
	request string, rewrite *storageurl.StreamRewriter, scoped bool, session, message string,
) bool {
	if !scoped {
		return emitStreamEvent(ctx, c, event, request, rewrite)
	}
	if event.Type == types.ResponseTypeError {
		event.Content, event.Data = scopedStreamRetry, nil
	} else if !streamSourceFree(event.Type) {
		if err := h.checkScopedStreamFrame(ctx, session, message); err != nil {
			scopedStreamFailure(c, request)
			return false
		}
	}
	emitted := emitStreamEvent(ctx, c, event, request, nil)
	return emitted && event.Type != types.ResponseTypeError && event.Type != "stop"
}

func scopedTerminalEvents(events []interfaces.StreamEvent, scoped bool) []interfaces.StreamEvent {
	if scoped {
		for _, event := range events {
			if event.Type == "stop" || event.Type == types.ResponseTypeError {
				return []interfaces.StreamEvent{event}
			}
		}
	}
	return events
}

// scopedProofStreamManager intercepts every producer append, including tool
// results, references and completion. No source-derived buffer event precedes
// its shared full proof. Consumer gates independently recheck that proof.
type scopedProofStreamManager struct {
	interfaces.StreamManager
	handler *Handler
	stream  *sseStreamContext
	tenant  uint64
}

func sameStreamEvidence(a, b types.References) bool {
	return types.KnowledgeEvidenceExtends(a, b) && types.KnowledgeEvidenceExtends(b, a)
}

func (m *scopedProofStreamManager) AppendEvent(ctx context.Context, session, message string,
	event interfaces.StreamEvent,
) error {
	s := m.stream
	s.proofMu.Lock()
	defer s.proofMu.Unlock()
	if s.assistantMessage == nil || s.assistantMessage.ID != message || s.assistantMessage.SessionID != session {
		return access.ErrForbidden
	}
	store := context.WithValue(ctx, types.TenantIDContextKey, m.tenant)
	service, ok := m.handler.messageService.(interfaces.MessageStreamEvidenceService)
	if !ok {
		return access.ErrForbidden
	}
	if s.proofFinished {
		if event.Type == types.ResponseTypeSessionTitle {
			return m.StreamManager.AppendEvent(ctx, session, message, event)
		}
		return access.ErrForbidden
	}
	if event.Type == types.ResponseTypeError || event.Type == "stop" {
		s.proofSealed = true
		if s.cancel != nil {
			s.cancel()
		}
		clearCtx, cancel := context.WithTimeout(context.WithoutCancel(store), 5*time.Second)
		err := service.ClearMessageEvidence(clearCtx, session, message)
		cancel()
		if err != nil {
			return err
		}
		if event.Type == types.ResponseTypeError {
			event.Content, event.Data = scopedStreamRetry, nil
		}
		return m.StreamManager.AppendEvent(context.WithoutCancel(store), session, message, event)
	}
	if s.proofSealed {
		return access.ErrForbidden
	}
	if streamSourceFree(event.Type) {
		return m.StreamManager.AppendEvent(ctx, session, message, event)
	}
	if event.Type == types.ResponseTypeComplete {
		row, err := m.handler.streamAuthMessage(store, session, message)
		if err != nil || row == nil || !row.IsCompleted {
			return access.ErrForbidden
		}
		if err := m.handler.checkScopedStreamFrame(store, session, message); err != nil {
			return err
		}
		if err := m.StreamManager.AppendEvent(ctx, session, message, event); err != nil {
			return err
		}
		s.proofFinished = true
		return nil
	}
	row, err := m.handler.streamAuthMessage(store, session, message)
	if err != nil {
		return err
	}
	if row == nil || row.IsCompleted {
		return access.ErrForbidden
	}
	refs, proven := s.resolveKnowledgeEvidence(ctx)
	if !proven {
		s.evidenceMu.Lock()
		bound := s.evidenceProvider != nil
		s.evidenceMu.Unlock()
		if !bound {
			// Upload/VLM preprocessing can report progress before retrieval has
			// admitted explicit documents. Withhold progress without inventing
			// an empty proof or aborting that source-free preprocessing.
			return access.ErrScopedStreamEvidencePending
		}
		return m.failLocked(store, session, message, service)
	}
	clean, err := types.CanonicalKnowledgeEvidence(refs)
	if err != nil {
		return m.failLocked(store, session, message, service)
	}
	if !s.proofReady || !sameStreamEvidence(s.proofEvidence, clean) {
		if err := service.UpdatePendingMessageEvidence(store, session, message, clean); err != nil {
			return m.failLocked(store, session, message, service)
		}
		s.proofReady, s.proofEvidence = true, clean
	}
	// A completed row belongs to final persistence; late producers must not
	// append or clear its valid final proof, even before the completion event.
	row, err = m.handler.streamAuthMessage(store, session, message)
	if err != nil {
		return err
	}
	if row == nil || row.IsCompleted {
		return access.ErrForbidden
	}
	// Includes cross-process terminal clearing and live grant revocation even
	// when this producer's closure has not changed since the last append.
	if err := m.handler.checkScopedStreamFrame(store, session, message); err != nil {
		return m.failLocked(store, session, message, service)
	}
	return m.StreamManager.AppendEvent(ctx, session, message, event)
}

func (m *scopedProofStreamManager) failLocked(ctx context.Context, session, message string,
	service interfaces.MessageStreamEvidenceService,
) error {
	m.stream.proofSealed = true
	if m.stream.cancel != nil {
		m.stream.cancel()
	}
	clearCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := service.ClearMessageEvidence(clearCtx, session, message); err != nil {
		return err
	}
	_ = m.StreamManager.AppendEvent(clearCtx, session, message, interfaces.StreamEvent{
		Type: types.ResponseTypeError, Content: scopedStreamRetry, Done: true, Timestamp: time.Now(),
	})
	return access.ErrForbidden
}
