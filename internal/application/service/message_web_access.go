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
		projected := *message
		projected.KnowledgeScopeBound = true
		result[i] = &projected
		if s.authorizeScopedMessageBody(ctx, message) == nil {
			continue
		}
		// Never retain artifacts, tool output, citations or a compaction summary
		// when the producing answer has lost its source proof. Safe failure
		// terminal metadata and aggregate usage are not source-derived content
		// and stay visible so a failed turn is not mistaken for a completed one.
		result[i] = &types.Message{
			ID: message.ID, SessionID: message.SessionID, RequestID: message.RequestID,
			Role: message.Role, IsCompleted: message.IsCompleted,
			KnowledgeScopeBound: true,
			Usage:               types.NormalizeTerminalUsage(message.Usage),
			ExecutionTerminal:   types.CloneMessageExecutionTerminal(message.ExecutionContext.ExecutionTerminal),
			CreatedAt:           message.CreatedAt, UpdatedAt: message.UpdatedAt,
			ExecutionContext: types.MessageExecutionContext{
				KnowledgeScope:    message.ExecutionContext.KnowledgeScope.Clone(),
				UsagePartial:      message.ExecutionContext.UsagePartial,
				ExecutionTerminal: types.CloneMessageExecutionTerminal(message.ExecutionContext.ExecutionTerminal),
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
	_, _, err := access.AuthorizeScopedMessage(ctx, message, access.WebScopedMessageDeps{
		Resolver: s.webWorkspaces, KnowledgeBases: s.kbService, Documents: s.knowService,
	})
	return err
}
