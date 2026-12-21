package repository

import "context"

// MutateWikiRefreshTargetForTest modifies or injects a refresh target inside
// an active preserving generation context solely for negative unit/PG tests
// verifying commit-time target identity, expiration, and server-capture fences.
func MutateWikiRefreshTargetForTest(
	ctx context.Context, slug string, fn func(*WikiDerivedRefreshTarget, bool),
) bool {
	s := preservingGeneration(ctx)
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.refresh == nil {
		s.refresh = map[string]WikiDerivedRefreshTarget{}
	}
	target, ok := s.refresh[slug]
	fn(&target, ok)
	s.refresh[slug] = target
	return true
}

// ClearWikiRefreshVerifiedFlagForTest strips the server-only capture flag on
// an existing refresh target to prove non-empty PageID alone never grants
// historical metadata or alias inheritance.
func ClearWikiRefreshVerifiedFlagForTest(ctx context.Context, slug string) bool {
	s := preservingGeneration(ctx)
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	target, ok := s.refresh[slug]
	if !ok {
		return false
	}
	target.derivedRefreshVerified = false
	s.refresh[slug] = target
	return true
}
