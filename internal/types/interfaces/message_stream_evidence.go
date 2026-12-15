package interfaces

import (
	"context"

	"github.com/Tencent/WeKnora/internal/types"
)

// MessageStreamEvidenceService is an internal server-only stream proof capability.
// It deliberately does not expand the public MessageService contract.
type MessageStreamEvidenceService interface {
	GetMessageStreamAuth(context.Context, string, string) (*types.Message, error)
	UpdatePendingMessageEvidence(context.Context, string, string, types.References) error
	ClearMessageEvidence(context.Context, string, string) error
}

// MessageStreamEvidenceRepository persists proof independently of message bodies.
type MessageStreamEvidenceRepository interface {
	GetMessageStreamAuth(context.Context, string, string) (*types.Message, error)
	UpdatePendingMessageEvidence(context.Context, string, string, types.References) error
	ClearMessageEvidence(context.Context, string, string) error
}
