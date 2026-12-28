package interfaces

import (
	"context"

	"github.com/Tencent/WeKnora/internal/types"
)

// ReparseCleanupRepository is an optional durable protocol. An adapter that
// cannot provide every operation must refuse before any destructive cleanup.
type ReparseCleanupRepository interface {
	ReparseExecutionReady(context.Context) error
	FindReparseCleanup(context.Context, *types.Knowledge, string) (*types.KnowledgeReparseCleanup, error)
	PrepareReparseCleanup(context.Context, *types.Knowledge, int, string) (*types.KnowledgeReparseCleanup, error)
	TransitionReparseCleanup(context.Context, *types.KnowledgeReparseCleanup, string, string) error
	SettleReparseCleanup(context.Context, *types.KnowledgeReparseCleanup, *types.Knowledge) error
	FinalizeReparseCleanup(
		context.Context,
		*types.KnowledgeReparseCleanup,
		*types.Knowledge,
		types.DocumentProcessPayload,
	) (*types.KnowledgeReparseCleanup, error)
	TransitionReparseDispatch(context.Context, *types.KnowledgeReparseCleanup, string, string) error
	ReceiveReparseDocument(context.Context, string, string, string, []byte) (context.Context, bool, error)
	FinishReparseDocument(context.Context, string, error) error
}
