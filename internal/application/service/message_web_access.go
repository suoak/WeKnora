package service

import (
	"context"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
)

// authorizeScopedMessageBodies preserves pagination while withholding every
// derived field of an answer whose full source closure cannot be proven now.
// Legacy messages keep their existing session authorization behavior.
func (s *messageService) authorizeScopedMessageBodies(ctx context.Context, messages []*types.Message) []*types.Message {
	result := append([]*types.Message(nil), messages...)
	for i, message := range messages {
		if message == nil || message.ExecutionContext.KnowledgeScope == nil || message.Role == "user" {
			continue
		}
		if s.authorizeScopedMessageBody(ctx, message) == nil {
			continue
		}
		// Never retain artifacts, tool output, citations or a compaction summary
		// when the producing answer has lost its source proof.
		result[i] = &types.Message{
			ID: message.ID, SessionID: message.SessionID, RequestID: message.RequestID,
			Role: message.Role, IsCompleted: message.IsCompleted,
			CreatedAt: message.CreatedAt, UpdatedAt: message.UpdatedAt,
			ExecutionContext: types.MessageExecutionContext{
				KnowledgeScope: message.ExecutionContext.KnowledgeScope.Clone(),
			},
		}
	}
	return result
}

func (s *messageService) authorizeScopedMessageBody(ctx context.Context, message *types.Message) error {
	if _, strict, err := access.WebKnowledgeReadScopeFromContext(ctx); err != nil || strict {
		if err != nil {
			return err
		}
		return access.CheckWebHistoryMessage(ctx, message)
	}
	if s.webWorkspaces == nil || s.kbService == nil || s.knowService == nil ||
		!message.IsCompleted || !message.ExecutionContext.KnowledgeEvidenceVerified {
		return access.ErrForbidden
	}
	workspaces, err := s.webWorkspaces.Resolve(ctx, message.ExecutionContext.KnowledgeScope)
	if err != nil {
		return err
	}
	seen := make(map[string]bool)
	var kbs []*types.KnowledgeBase
	for _, source := range message.ExecutionContext.KnowledgeEvidence {
		if source == nil || source.KnowledgeBaseID == "" {
			return access.ErrForbidden
		}
		if seen[source.KnowledgeBaseID] {
			continue
		}
		kb, err := s.kbService.GetKnowledgeBaseByIDOnly(ctx, source.KnowledgeBaseID)
		if err != nil {
			return err
		}
		seen[source.KnowledgeBaseID] = true
		kbs = append(kbs, kb)
	}
	// The existing global ACL gate requires its formal policy adapter; do not
	// silently interpret nil as an ACL bypass if that feature is enabled.
	if gate, ok := s.knowService.(interface{ DocumentACLReadEnabled() bool }); ok &&
		gate.DocumentACLReadEnabled() && s.webWorkspaces.KnowledgePolicy() == nil {
		return access.ErrForbidden
	}
	scope, err := access.NewWebKnowledgeReadScope(ctx, workspaces, kbs, s.kbService, nil, s.knowService)
	if err != nil {
		return err
	}
	return scope.CheckEvidenceReferences(ctx, message.ExecutionContext.KnowledgeEvidenceVerified,
		message.ExecutionContext.KnowledgeEvidence, message.KnowledgeReferences)
}
