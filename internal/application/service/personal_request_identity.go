package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"sync"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

// NewPersonalRequestServices deduplicates identity lookups and last_used touch
// within ONE HTTP request. Construct it anew for every request. It does not
// cache authorization, membership, Portal targets or any cross-request state.
// Family authorization still runs through its original services and guards.
func NewPersonalRequestServices(
	keys interfaces.TenantAPIKeyService, users interfaces.UserService,
) (interfaces.TenantAPIKeyService, interfaces.UserService) {
	if keys == nil || users == nil {
		return keys, users
	}
	userKeys, _ := keys.(interfaces.UserMCPAPIKeyService)
	recorder, _ := keys.(interfaces.TenantAPIKeyUsageRecorder)
	return &personalRequestKeys{
		TenantAPIKeyService: keys, UserMCPAPIKeyService: userKeys, recorder: recorder,
	}, &personalRequestUsers{UserService: users, results: make(map[string]personalUserLookup)}
}

type personalRequestKeys struct {
	interfaces.TenantAPIKeyService
	interfaces.UserMCPAPIKeyService
	recorder  interfaces.TenantAPIKeyUsageRecorder
	mu        sync.Mutex
	lookedUp  bool
	tokenHash [32]byte
	key       *types.TenantAPIKey
	err       error
	touched   bool
}

func (s *personalRequestKeys) AuthenticateAPIKey(ctx context.Context, token string) (*types.TenantAPIKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	hash := sha256.Sum256([]byte(token))
	if s.lookedUp {
		if s.tokenHash != hash {
			return nil, errors.New("personal request credential changed")
		}
		return s.key, s.err
	}
	s.lookedUp, s.tokenHash = true, hash
	s.key, s.err = s.TenantAPIKeyService.AuthenticateAPIKey(ctx, token)
	return s.key, s.err
}

func (s *personalRequestKeys) RecordAPIKeyUsed(id uint64) {
	s.mu.Lock()
	if s.touched || s.key == nil || s.err != nil || s.key.ID != id {
		s.mu.Unlock()
		return
	}
	s.touched = true
	s.mu.Unlock()
	if s.recorder != nil {
		s.recorder.RecordAPIKeyUsed(id)
	}
}

func (s *personalRequestKeys) GetUserMCPTenantScope(
	ctx context.Context, keyID, tenantID uint64,
) (*types.APIKeyTenantScope, error) {
	if s.UserMCPAPIKeyService == nil {
		return nil, errors.New("personal scope service unavailable")
	}
	// Membership and scope lookups deliberately remain live and uncached.
	return s.UserMCPAPIKeyService.GetUserMCPTenantScope(ctx, keyID, tenantID)
}

type personalUserLookup struct {
	user *types.User
	err  error
}

type personalRequestUsers struct {
	interfaces.UserService
	mu      sync.Mutex
	results map[string]personalUserLookup
}

func (s *personalRequestUsers) GetUserByID(ctx context.Context, id string) (*types.User, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if result, ok := s.results[id]; ok {
		return result.user, result.err
	}
	user, err := s.UserService.GetUserByID(ctx, id)
	s.results[id] = personalUserLookup{user: user, err: err}
	return user, err
}
