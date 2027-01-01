package service

import (
	"context"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

func (s *messageService) streamEvidenceRepository(ctx context.Context, session string) (
	interfaces.MessageStreamEvidenceRepository, error,
) {
	tenant, ok := sessionTenantIDForLookup(ctx)
	if !ok {
		return nil, access.ErrForbidden
	}
	if _, err := loadSessionForRead(ctx, s.sessionRepo, tenant, sessionUserIDForLookup(ctx), session); err != nil {
		return nil, err
	}
	repository, ok := s.messageRepo.(interfaces.MessageStreamEvidenceRepository)
	if !ok {
		return nil, access.ErrForbidden
	}
	return repository, nil
}

// GetMessageStreamAuth returns a detached metadata-only projection for internal stream gates.
func (s *messageService) GetMessageStreamAuth(ctx context.Context, session, id string) (*types.Message, error) {
	repository, err := s.streamEvidenceRepository(ctx, session)
	if err != nil {
		return nil, err
	}
	message, err := repository.GetMessageStreamAuth(ctx, session, id)
	if err != nil {
		return nil, err
	}
	var project func(types.References) types.References
	project = func(refs types.References) types.References {
		result := make(types.References, len(refs))
		for i, ref := range refs {
			if ref != nil {
				result[i] = &types.SearchResult{
					ID: ref.ID, KnowledgeID: ref.KnowledgeID,
					KnowledgeBaseID: ref.KnowledgeBaseID, CitationSources: project(ref.CitationSources),
				}
			}
		}
		return result
	}
	references := project(message.KnowledgeReferences)
	evidence, err := types.CanonicalKnowledgeEvidence(message.ExecutionContext.KnowledgeEvidence)
	if err != nil {
		return nil, access.ErrForbidden
	}
	return &types.Message{
		ID: message.ID, SessionID: message.SessionID, RequestID: message.RequestID,
		Role: message.Role, IsCompleted: message.IsCompleted, AgentTenantID: message.AgentTenantID,
		Usage:               types.CloneUsage(message.Usage),
		KnowledgeReferences: references,
		ExecutionTerminal:   types.CloneMessageExecutionTerminal(message.ExecutionContext.ExecutionTerminal),
		ExecutionContext: types.MessageExecutionContext{
			UsagePartial:      message.ExecutionContext.UsagePartial,
			ExecutionTerminal: types.CloneMessageExecutionTerminal(message.ExecutionContext.ExecutionTerminal),
			KnowledgeScope:    message.ExecutionContext.KnowledgeScope.Clone(), KnowledgeEvidence: evidence,
			KnowledgeEvidenceVerified: message.ExecutionContext.KnowledgeEvidenceVerified,
		},
	}, nil
}

// UpdatePendingMessageEvidence verifies live server evidence before its atomic persistence.
func (s *messageService) UpdatePendingMessageEvidence(ctx context.Context, session, id string,
	evidence types.References,
) error {
	if evidence == nil {
		return access.ErrForbidden
	}
	repository, err := s.streamEvidenceRepository(ctx, session)
	if err != nil {
		return err
	}
	message, err := s.GetMessageStreamAuth(ctx, session, id)
	if err != nil {
		return err
	}
	if message.IsCompleted || message.Role != "assistant" {
		return access.ErrForbidden
	}
	clean, err := types.CanonicalKnowledgeEvidence(evidence)
	if err != nil {
		return access.ErrForbidden
	}
	// The completed bit below exists only on this authorization projection.
	// Ordinary reads and the stored pending row keep their completed-only gate.
	message.IsCompleted = true
	message.ExecutionContext.KnowledgeEvidence = clean
	message.ExecutionContext.KnowledgeEvidenceVerified = true
	if _, _, err := access.AuthorizeScopedMessage(ctx, message, access.WebScopedMessageDeps{
		Resolver: s.webWorkspaces, KnowledgeBases: s.kbService, Documents: s.knowService,
	}); err != nil {
		return err
	}
	return repository.UpdatePendingMessageEvidence(ctx, session, id, clean)
}

// ClearMessageEvidence invalidates and seals interrupted source-bearing streams.
func (s *messageService) ClearMessageEvidence(ctx context.Context, session, id string) error {
	repository, err := s.streamEvidenceRepository(ctx, session)
	if err != nil {
		return err
	}
	return repository.ClearMessageEvidence(ctx, session, id)
}

type messageFailureFinalizer interface {
	FinalizeMessageFailure(ctx context.Context, session, id, requestID string, payload []byte) error
}

// FinalizeMessageFailure persists safe failure terminal metadata and trusted
// usage on an already-sealed scoped message for the exact session/message/request.
func (s *messageService) FinalizeMessageFailure(
	ctx context.Context, session, id, requestID string, payload []byte,
) error {
	repository, err := s.streamEvidenceRepository(ctx, session)
	if err != nil {
		return err
	}
	finalizer, ok := repository.(messageFailureFinalizer)
	if !ok {
		return access.ErrForbidden
	}
	return finalizer.FinalizeMessageFailure(ctx, session, id, requestID, payload)
}
