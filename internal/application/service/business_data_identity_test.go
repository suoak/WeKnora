package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	apprepo "github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/businessdata"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

// Synthetic Personal identity provider tests. No real key, token, hash or user
// row is used; fakes implement only the narrow lookup ports the provider
// consumes.

type identityKeyServiceStub struct {
	interfaces.TenantAPIKeyService
	key     *types.TenantAPIKey
	err     error
	tokenIn string
	calls   int
	usedIDs []uint64
}

func (s *identityKeyServiceStub) AuthenticateAPIKey(_ context.Context, token string) (*types.TenantAPIKey, error) {
	s.calls++
	s.tokenIn = token
	if s.err != nil {
		return nil, s.err
	}
	return s.key, nil
}

// RecordAPIKeyUsed makes the stub satisfy interfaces.TenantAPIKeyUsageRecorder
// so fallback recording and explicit Usage wiring can both be asserted.
func (s *identityKeyServiceStub) RecordAPIKeyUsed(keyID uint64) {
	s.usedIDs = append(s.usedIDs, keyID)
}

type identityUsageStub struct {
	ids []uint64
}

func (s *identityUsageStub) RecordAPIKeyUsed(keyID uint64) {
	s.ids = append(s.ids, keyID)
}

type identityUserServiceStub struct {
	interfaces.UserService
	user   *types.User
	err    error
	userID string
	calls  int
}

func (s *identityUserServiceStub) GetUserByID(_ context.Context, id string) (*types.User, error) {
	s.calls++
	s.userID = id
	if s.err != nil {
		return nil, s.err
	}
	return s.user, nil
}

func syntheticIdentityHash(seed byte) (string, [32]byte) {
	var raw [32]byte
	for i := range raw {
		raw[i] = seed + byte(i)
	}
	return hex.EncodeToString(raw[:]), raw
}

func activePersonalKey(t *testing.T, ownerID string, expiresAt *time.Time) (*types.TenantAPIKey, [32]byte) {
	t.Helper()
	hashHex, hashBytes := syntheticIdentityHash(0x11)
	owner := ownerID
	return &types.TenantAPIKey{
		ID:                77,
		ScopeType:         types.APIKeyScopeUserMCP,
		Name:              "synthetic-personal",
		OwnerUserID:       &owner,
		KeyHash:           hashHex,
		FullAccess:        false,
		Capabilities:      types.StringArray{"retrieve", "add_content"},
		PersonalScopeMode: "fixed",
		ExpiresAt:         expiresAt,
	}, hashBytes
}

func activeOwner(id string) *types.User {
	return &types.User{ID: id, Username: "synthetic-owner", IsActive: true}
}

func newIdentityProviderFixture(t *testing.T) (
	*BusinessDataIdentityProvider, *identityKeyServiceStub, *identityUserServiceStub,
) {
	t.Helper()
	key, _ := activePersonalKey(t, "user-owner-1", nil)
	keys := &identityKeyServiceStub{key: key}
	users := &identityUserServiceStub{user: activeOwner("user-owner-1")}
	return &BusinessDataIdentityProvider{Keys: keys, Users: users}, keys, users
}

func assertNoIdentityCanary(t *testing.T, err error, canaries ...string) {
	t.Helper()
	if err == nil {
		return
	}
	for _, canary := range canaries {
		if canary != "" && strings.Contains(err.Error(), canary) {
			t.Fatalf("error leaked sensitive canary: %v", err)
		}
	}
}

func TestBusinessDataIdentityActiveLegacyKeyWithoutCapabilities(t *testing.T) {
	key, hashBytes := activePersonalKey(t, "user-owner-1", nil)
	// A legacy active user_mcp key with no capabilities and no workspace scope
	// must still resolve: business authorization comes only from live grants.
	key.Capabilities = types.StringArray{}
	key.TenantScopes = nil
	keys := &identityKeyServiceStub{key: key}
	users := &identityUserServiceStub{user: activeOwner("user-owner-1")}
	provider := &BusinessDataIdentityProvider{Keys: keys, Users: users}

	got, err := provider.ResolvePersonalIdentity(context.Background(), "sk-synthetic-opaque-token")
	if err != nil {
		t.Fatalf("ResolvePersonalIdentity: %v", err)
	}
	if got == nil || got.KeyID != 77 || got.UserID != "user-owner-1" ||
		got.ExpectedKeyHash != hashBytes || !got.NeverExpires || !got.ExpiresAt.IsZero() {
		t.Fatalf("identity=%+v", got)
	}
	if !got.Valid() || got.Expired(time.Now()) {
		t.Fatal("resolved identity must be valid and unexpired")
	}
	if got.CallerTenantID != nil {
		t.Fatalf("CallerTenantID=%v want nil for pure business context", *got.CallerTenantID)
	}
	if got.IdentityOnly || got.ScopeType != string(types.APIKeyScopeUserMCP) ||
		got.PersonalScopeMode != "fixed" || len(got.Capabilities) != 0 {
		t.Fatalf("metadata mismatch: %+v", got)
	}
	if keys.calls != 1 || users.calls != 1 || keys.tokenIn != "sk-synthetic-opaque-token" {
		t.Fatalf("calls keys=%d users=%d tokenIn=%q", keys.calls, users.calls, keys.tokenIn)
	}
	if len(keys.usedIDs) != 1 || keys.usedIDs[0] != 77 {
		t.Fatalf("RecordAPIKeyUsed calls=%v want [77]", keys.usedIDs)
	}
}

func TestBusinessDataIdentityBearerPrefixAccepted(t *testing.T) {
	provider, keys, _ := newIdentityProviderFixture(t)
	got, err := provider.ResolvePersonalIdentity(context.Background(), "Bearer sk-synthetic-opaque-token")
	if err != nil || got == nil || got.KeyID != 77 {
		t.Fatalf("Bearer-prefixed resolution got=%+v err=%v", got, err)
	}
	if keys.tokenIn != "sk-synthetic-opaque-token" {
		t.Fatalf("tokenIn=%q want stripped token", keys.tokenIn)
	}
}

func TestBusinessDataIdentityIdentityOnlyHook(t *testing.T) {
	provider, _, _ := newIdentityProviderFixture(t)
	hookCalls := 0
	provider.IdentityOnlyFunc = func(_ context.Context, key *types.TenantAPIKey) (bool, error) {
		hookCalls++
		if key == nil || key.ID != 77 {
			t.Fatal("hook must receive the validated key")
		}
		return true, nil
	}
	got, err := provider.ResolvePersonalIdentity(context.Background(), "sk-synthetic-opaque-token")
	if err != nil || got == nil || !got.IdentityOnly || !got.Valid() {
		t.Fatalf("identity-only hook got=%+v err=%v", got, err)
	}
	if hookCalls != 1 {
		t.Fatalf("hook calls=%d want 1", hookCalls)
	}
	// Hook error fails closed as coordinator unavailable and records no usage.
	provider.Keys.(*identityKeyServiceStub).usedIDs = nil
	provider.IdentityOnlyFunc = func(context.Context, *types.TenantAPIKey) (bool, error) {
		return true, errors.New("synthetic hook failure with canary-token-xyz")
	}
	got, err = provider.ResolvePersonalIdentity(context.Background(), "sk-synthetic-opaque-token")
	if got != nil || businessdata.CodeOf(err) != businessdata.CodeCoordinatorUnavailable {
		t.Fatalf("hook error got=%v err=%v want COORDINATOR_UNAVAILABLE", got, err)
	}
	assertNoIdentityCanary(t, err, "canary-token-xyz", "sk-synthetic-opaque-token")
	if len(provider.Keys.(*identityKeyServiceStub).usedIDs) != 0 {
		t.Fatal("hook failure must not record API key usage")
	}
}

type (
	idKeyStub  = identityKeyServiceStub
	idUserStub = identityUserServiceStub
)

type identityMutator func(t *testing.T, k *idKeyStub, u *idUserStub)

func TestBusinessDataIdentityRejectionsAreUnauthenticated(t *testing.T) {
	expired := time.Now().Add(-time.Hour)
	revoked := time.Now().Add(-time.Minute)
	now := time.Now
	cases := []struct {
		name   string
		mutate identityMutator
	}{
		{"revoked key", func(_ *testing.T, k *idKeyStub, _ *idUserStub) { k.key.RevokedAt = &revoked }},
		{"expired key", func(_ *testing.T, k *idKeyStub, _ *idUserStub) { k.key.ExpiresAt = &expired }},
		{"tenant key", func(_ *testing.T, k *idKeyStub, _ *idUserStub) {
			k.key.ScopeType = types.APIKeyScopeTenant
		}},
		{"platform key", func(_ *testing.T, k *idKeyStub, _ *idUserStub) {
			k.key.ScopeType = types.APIKeyScopePlatform
		}},
		{"full access key", func(_ *testing.T, k *idKeyStub, _ *idUserStub) { k.key.FullAccess = true }},
		{"missing owner", func(_ *testing.T, k *idKeyStub, _ *idUserStub) { k.key.OwnerUserID = nil }},
		{"blank owner", func(_ *testing.T, k *idKeyStub, _ *idUserStub) {
			blank := "   "
			k.key.OwnerUserID = &blank
		}},
		{"malformed key hash", func(_ *testing.T, k *idKeyStub, _ *idUserStub) {
			k.key.KeyHash = "not-a-valid-hash"
		}},
		{"zero key hash", func(_ *testing.T, k *idKeyStub, _ *idUserStub) {
			k.key.KeyHash = strings.Repeat("0", 64)
		}},
		{"inactive owner", func(_ *testing.T, _ *idKeyStub, u *idUserStub) { u.user.IsActive = false }},
		{"missing owner row", func(_ *testing.T, _ *idKeyStub, u *idUserStub) {
			u.user = nil
			u.err = apprepo.ErrUserNotFound
		}},
		{"owner mismatch", func(_ *testing.T, _ *idKeyStub, u *idUserStub) {
			u.user = activeOwner("user-other")
		}},
		{"unknown token", func(_ *testing.T, k *idKeyStub, _ *idUserStub) {
			k.key = nil
			k.err = apprepo.ErrTenantAPIKeyNotFound
		}},
		{"nil key without error", func(_ *testing.T, k *idKeyStub, _ *idUserStub) { k.key = nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			provider, keys, users := newIdentityProviderFixture(t)
			tc.mutate(t, keys, users)
			provider.Now = now
			got, err := provider.ResolvePersonalIdentity(context.Background(), "sk-synthetic-opaque-token")
			if got != nil || businessdata.CodeOf(err) != businessdata.CodeUnauthenticated {
				t.Fatalf("%s: got=%v err=%v want UNAUTHENTICATED", tc.name, got, err)
			}
			if len(keys.usedIDs) != 0 {
				t.Fatalf("%s: rejection must not record API key usage: %v", tc.name, keys.usedIDs)
			}
			if err != nil {
				assertNoIdentityCanary(t, err, "sk-synthetic-opaque-token")
			}
		})
	}
}

func TestBusinessDataIdentityMalformedBearer(t *testing.T) {
	provider, keys, users := newIdentityProviderFixture(t)
	for _, raw := range []string{
		"", " ", "Bearer", "Bearer ", "Basic dXNlcjpwYXNz", "bearer sk-synthetic",
		"Bearer  sk-synthetic", "sk-synthetic token", "sk-synthetic\ntoken",
		"sk-synthetic\x00token", strings.Repeat("a", 513),
	} {
		got, err := provider.ResolvePersonalIdentity(context.Background(), raw)
		if got != nil || businessdata.CodeOf(err) != businessdata.CodeUnauthenticated {
			t.Fatalf("raw=%q got=%v err=%v want UNAUTHENTICATED", raw, got, err)
		}
	}
	if keys.calls != 0 || users.calls != 0 {
		t.Fatalf("malformed bearer must not touch services: keys=%d users=%d", keys.calls, users.calls)
	}
}

func TestBusinessDataIdentityTransientErrorsAreCoordinatorUnavailable(t *testing.T) {
	cases := []struct {
		name   string
		mutate identityMutator
	}{
		{"key service db error", func(_ *testing.T, k *idKeyStub, _ *idUserStub) {
			k.key = nil
			k.err = errors.New("synthetic db connection reset canary-db-err")
		}},
		{"user service db error", func(_ *testing.T, _ *idKeyStub, u *idUserStub) {
			u.user = nil
			u.err = errors.New("synthetic user db timeout canary-user-err")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			provider, keys, users := newIdentityProviderFixture(t)
			tc.mutate(t, keys, users)
			got, err := provider.ResolvePersonalIdentity(context.Background(), "sk-synthetic-opaque-token")
			if got != nil || businessdata.CodeOf(err) != businessdata.CodeCoordinatorUnavailable {
				t.Fatalf("%s: got=%v err=%v want COORDINATOR_UNAVAILABLE", tc.name, got, err)
			}
			assertNoIdentityCanary(t, err, "canary-db-err", "canary-user-err", "sk-synthetic-opaque-token")
			if len(keys.usedIDs) != 0 {
				t.Fatalf("%s: transient error must not record API key usage", tc.name)
			}
		})
	}
}

func TestBusinessDataIdentityNilReceiverAndDependencies(t *testing.T) {
	ctx := context.Background()
	var nilProvider *BusinessDataIdentityProvider
	got, err := nilProvider.ResolvePersonalIdentity(ctx, "sk-synthetic-opaque-token")
	if got != nil || businessdata.CodeOf(err) != businessdata.CodeCoordinatorUnavailable {
		t.Fatalf("nil receiver got=%v err=%v want COORDINATOR_UNAVAILABLE", got, err)
	}
	_, keys, users := newIdentityProviderFixture(t)
	noKeys := &BusinessDataIdentityProvider{Users: users}
	if got, err := noKeys.ResolvePersonalIdentity(ctx, "sk-synthetic-opaque-token"); got != nil ||
		businessdata.CodeOf(err) != businessdata.CodeCoordinatorUnavailable {
		t.Fatalf("nil keys got=%v err=%v want COORDINATOR_UNAVAILABLE", got, err)
	}
	noUsers := &BusinessDataIdentityProvider{Keys: keys}
	if got, err := noUsers.ResolvePersonalIdentity(ctx, "sk-synthetic-opaque-token"); got != nil ||
		businessdata.CodeOf(err) != businessdata.CodeCoordinatorUnavailable {
		t.Fatalf("nil users got=%v err=%v want COORDINATOR_UNAVAILABLE", got, err)
	}
}

func TestBusinessDataIdentityUsageRecorder(t *testing.T) {
	// Explicit Usage wins and is invoked with the validated key ID.
	provider, keys, users := newIdentityProviderFixture(t)
	usage := &identityUsageStub{}
	provider.Usage = usage
	_, err := provider.ResolvePersonalIdentity(context.Background(), "sk-synthetic-opaque-token")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(usage.ids) != 1 || usage.ids[0] != 77 {
		t.Fatalf("explicit Usage ids=%v want [77]", usage.ids)
	}
	if len(keys.usedIDs) != 0 {
		t.Fatalf("fallback recorder must not fire when explicit Usage is set: %v", keys.usedIDs)
	}
	// Without explicit Usage the Key service recorder is used exactly once.
	keys.usedIDs = nil
	fallback := &BusinessDataIdentityProvider{Keys: keys, Users: users}
	if _, err := fallback.ResolvePersonalIdentity(context.Background(), "sk-synthetic-opaque-token"); err != nil {
		t.Fatalf("fallback resolve: %v", err)
	}
	if len(keys.usedIDs) != 1 || keys.usedIDs[0] != 77 {
		t.Fatalf("fallback recorder ids=%v want [77]", keys.usedIDs)
	}
	// The constructor wires the fallback automatically.
	auto := NewBusinessDataIdentityProvider(keys, users)
	keys.usedIDs = nil
	if _, err := auto.ResolvePersonalIdentity(context.Background(), "sk-synthetic-opaque-token"); err != nil {
		t.Fatalf("constructor resolve: %v", err)
	}
	if len(keys.usedIDs) != 1 {
		t.Fatalf("constructor must wire key service usage recorder, ids=%v", keys.usedIDs)
	}
}

func TestBusinessDataIdentityExpiryBoundary(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	expires := now.Add(time.Minute)
	provider, keys, _ := newIdentityProviderFixture(t)
	keys.key.ExpiresAt = &expires
	provider.Now = func() time.Time { return now }
	if _, err := provider.ResolvePersonalIdentity(context.Background(), "sk-synthetic-opaque-token"); err != nil {
		t.Fatalf("unexpired key rejected: %v", err)
	}
	// At the exact expiry instant the key is rejected while AuthenticateAPIKey
	// stub still returns it.
	provider.Now = func() time.Time { return expires }
	got, err := provider.ResolvePersonalIdentity(context.Background(), "sk-synthetic-opaque-token")
	if got != nil || businessdata.CodeOf(err) != businessdata.CodeUnauthenticated {
		t.Fatalf("expired key got=%v err=%v want UNAUTHENTICATED", got, err)
	}
}

func TestBusinessDataIdentityExpectedHashMatchesSha256(t *testing.T) {
	provider, keys, _ := newIdentityProviderFixture(t)
	const token = "sk-synthetic-opaque-token"
	sum := sha256.Sum256([]byte(token))
	keys.key.KeyHash = hex.EncodeToString(sum[:])
	got, err := provider.ResolvePersonalIdentity(context.Background(), token)
	if err != nil {
		t.Fatal(err)
	}
	want, err := businessdata.DecodeKeyHashHex(keys.key.KeyHash)
	if err != nil {
		t.Fatal(err)
	}
	if got.ExpectedKeyHash != want {
		t.Fatal("resolved ExpectedKeyHash must equal decoded stored key hash")
	}
}
