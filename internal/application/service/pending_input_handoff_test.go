package service

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type pendingPairOwnerSessions struct {
	interfaces.SessionRepository
	allow bool
	calls int
}

func (s *pendingPairOwnerSessions) Get(_ context.Context, tenant uint64, owner, id string) (*types.Session, error) {
	s.calls++
	if !s.allow || tenant != 1 || owner != "owner" || id != "s" {
		return nil, access.ErrForbidden
	}
	return &types.Session{ID: id, TenantID: tenant, UserID: owner}, nil
}

type pendingPairServiceRepo struct {
	interfaces.MessageRepository
	calls int
}

func (s *pendingPairServiceRepo) PersistPendingInputPair(_ context.Context, _ interfaces.PendingInputKey,
	u, a *types.Message,
) (*types.Message, *types.Message, error) {
	s.calls++
	return u, a, nil
}

func TestPendingInputPairServiceRequiresOriginalOwnedSession(t *testing.T) {
	for _, mode := range []string{"owned", "other_owner", "other_tenant", "unsupported"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.WithValue(t.Context(), types.TenantIDContextKey, uint64(1))
			ctx = context.WithValue(ctx, types.UserIDContextKey, "owner")
			key := interfaces.PendingInputKey{
				TenantID: 1, SessionID: "s", OwnerID: "owner",
				SourceMessage: "m", SourceRun: "r", EventID: "event",
			}
			sessions := &pendingPairOwnerSessions{allow: mode != "other_owner"}
			repo := &pendingPairServiceRepo{}
			s := &messageService{sessionRepo: sessions, messageRepo: repo}
			if mode == "other_tenant" {
				key.TenantID = 2
			}
			if mode == "unsupported" {
				s.messageRepo = &streamProofRepo{}
			}
			_, _, err := s.PersistPendingInputPair(ctx, key, &types.Message{}, &types.Message{})
			if mode == "owned" {
				require.NoError(t, err)
				require.Equal(t, 1, repo.calls)
			} else {
				require.ErrorIs(t, err, access.ErrForbidden)
				require.Zero(t, repo.calls)
			}
		})
	}
}
