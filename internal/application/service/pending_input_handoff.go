package service

import (
	"context"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

// PersistPendingInputPair preserves normal owned-session admission and delegates
// only to an explicitly supported stable-pair transaction. Legacy repositories
// remain compatible and conservatively leave the instruction on its old queue.
func (s *messageService) PersistPendingInputPair(ctx context.Context, key interfaces.PendingInputKey,
	user, assistant *types.Message,
) (*types.Message, *types.Message, error) {
	tenant, ok := types.TenantIDFromContext(ctx) // Same tenant lookup as ordinary CreateMessage.
	if !ok || !key.Valid() || tenant != key.TenantID {
		return nil, nil, access.ErrForbidden
	}
	session, err := s.sessionRepo.Get(ctx, tenant, sessionUserIDForLookup(ctx), key.SessionID)
	if err != nil {
		return nil, nil, err
	}
	if session == nil || session.ID != key.SessionID || session.TenantID != tenant || session.UserID != key.OwnerID {
		return nil, nil, access.ErrForbidden
	}
	store, ok := s.messageRepo.(interfaces.PendingInputMessageStore)
	if !ok {
		return nil, nil, access.ErrForbidden
	}
	return store.PersistPendingInputPair(ctx, key, user, assistant)
}
