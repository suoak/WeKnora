package service

import (
	"context"
	"crypto/subtle"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	apprepo "github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/businessdata"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

// businessDataBearerMaxLen bounds the opaque Personal credential accepted by
// BusinessDataIdentityProvider. Generated Personal MCP tokens are "sk-" plus
// 43 base64url bytes; the bound leaves room for future formats without
// allowing unbounded inputs.
const businessDataBearerMaxLen = 512

// BusinessDataIdentityProvider adapts the existing Personal MCP Key and owner
// services to the reviewed businessdata.PersonalIdentityProvider port.
//
// It authenticates the opaque Bearer exactly once through
// TenantAPIKeyService.AuthenticateAPIKey and validates the owner through
// UserService.GetUserByID. It intentionally does NOT require the retrieve
// capability, workspace scopes, tenant membership or Portal access: business
// authorization comes only from live business grants evaluated later by the
// reviewed PG control plane. CallerTenantID is always nil for this pure
// business context. No credentials, hashes or tokens are logged or placed in
// errors.
type BusinessDataIdentityProvider struct {
	// Keys authenticates the opaque token. Required.
	Keys interfaces.TenantAPIKeyService
	// Users validates the key owner is active. Required.
	Users interfaces.UserService
	// Usage optionally records a throttled last_used touch. When nil the
	// provider uses Keys itself if it implements TenantAPIKeyUsageRecorder.
	// RecordAPIKeyUsed is called at most once per successful resolution and
	// never on a rejection.
	Usage interfaces.TenantAPIKeyUsageRecorder
	// IdentityOnlyFunc optionally resolves the immutable identity_only
	// category for a validated key. When nil it uses the persisted key category.
	// A returned error fails closed as CoordinatorUnavailable without
	// recording usage.
	IdentityOnlyFunc func(ctx context.Context, key *types.TenantAPIKey) (bool, error)
	// Now overrides the clock for deterministic expiry tests.
	Now func() time.Time
}

var _ businessdata.PersonalIdentityProvider = (*BusinessDataIdentityProvider)(nil)

// NewBusinessDataIdentityProvider builds the provider from the existing
// Personal Key and User services. Usage recording automatically falls back to
// the Key service when it implements TenantAPIKeyUsageRecorder.
func NewBusinessDataIdentityProvider(
	keys interfaces.TenantAPIKeyService, users interfaces.UserService,
) *BusinessDataIdentityProvider {
	return &BusinessDataIdentityProvider{Keys: keys, Users: users}
}

func (p *BusinessDataIdentityProvider) now() time.Time {
	if p != nil && p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

// ResolvePersonalIdentity resolves one opaque Bearer into server-verified
// identity material. Failures are fixed-code businessdata errors only:
//   - UNAUTHENTICATED for malformed credentials, unknown/revoked/expired keys,
//     non-user_mcp or full-access keys, missing/inactive owners and malformed
//     stored key hashes;
//   - COORDINATOR_UNAVAILABLE for nil dependencies/services and transient
//     key/user lookup or identity_only hook failures.
func (p *BusinessDataIdentityProvider) ResolvePersonalIdentity(
	ctx context.Context, opaqueBearer string,
) (*businessdata.PersonalIdentity, error) {
	if p == nil || p.Keys == nil || p.Users == nil {
		return nil, identityCoordinatorUnavailable()
	}
	token, ok := parseBusinessDataBearer(opaqueBearer)
	if !ok {
		return nil, identityUnauthenticated()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	key, err := p.Keys.AuthenticateAPIKey(ctx, token)
	if err != nil {
		if errors.Is(err, apprepo.ErrTenantAPIKeyNotFound) {
			return nil, identityUnauthenticated()
		}
		return nil, identityCoordinatorUnavailable()
	}
	if key == nil {
		return nil, identityUnauthenticated()
	}
	hash, ownerID, ok := p.validateKey(key)
	if !ok {
		return nil, identityUnauthenticated()
	}
	user, err := p.Users.GetUserByID(ctx, ownerID)
	if err != nil {
		if errors.Is(err, apprepo.ErrUserNotFound) {
			return nil, identityUnauthenticated()
		}
		return nil, identityCoordinatorUnavailable()
	}
	if user == nil || user.ID != ownerID || !user.IsActive || user.DeletedAt.Valid {
		return nil, identityUnauthenticated()
	}
	identityOnly := key.IdentityOnly
	if identityOnly && key.ValidatePersonalIdentityKey() != nil {
		return nil, identityUnauthenticated()
	}
	if p.IdentityOnlyFunc != nil {
		identityOnly, err = p.IdentityOnlyFunc(ctx, key)
		if err != nil {
			return nil, identityCoordinatorUnavailable()
		}
	}
	capabilities := make([]string, 0, len(key.Capabilities))
	capabilities = append(capabilities, key.Capabilities...)
	identity := &businessdata.PersonalIdentity{
		KeyID:             int64(key.ID),
		UserID:            ownerID,
		ExpectedKeyHash:   hash,
		NeverExpires:      key.ExpiresAt == nil,
		IdentityOnly:      identityOnly,
		ScopeType:         string(types.NormalizeAPIKeyScopeType(key.ScopeType)),
		Capabilities:      capabilities,
		PersonalScopeMode: key.PersonalScopeMode,
		CallerTenantID:    nil,
	}
	if key.ExpiresAt != nil {
		identity.ExpiresAt = key.ExpiresAt.UTC()
	}
	if !identity.Valid() {
		return nil, identityUnauthenticated()
	}
	p.recordUsage(key.ID)
	return identity, nil
}

// validateKey enforces the Personal Key shape required by the business-data
// boundary. It never includes key material or owner identifiers in errors.
func (p *BusinessDataIdentityProvider) validateKey(
	key *types.TenantAPIKey,
) (hash [32]byte, ownerID string, ok bool) {
	if key == nil || key.ID == 0 || !key.IsUserMCP() || key.FullAccess {
		return hash, "", false
	}
	if key.RevokedAt != nil {
		return hash, "", false
	}
	if key.ExpiresAt != nil && !p.now().Before(*key.ExpiresAt) {
		return hash, "", false
	}
	if key.OwnerUserID == nil {
		return hash, "", false
	}
	ownerID = strings.TrimSpace(*key.OwnerUserID)
	if ownerID == "" || len(ownerID) > 128 || containsIdentityControl(ownerID) {
		return hash, "", false
	}
	if !utf8.ValidString(ownerID) {
		return hash, "", false
	}
	decoded, err := businessdata.DecodeKeyHashHex(key.KeyHash)
	if err != nil {
		return hash, "", false
	}
	var zero [32]byte
	if subtle.ConstantTimeCompare(decoded[:], zero[:]) == 1 {
		return hash, "", false
	}
	return decoded, ownerID, true
}

func (p *BusinessDataIdentityProvider) recordUsage(keyID uint64) {
	if p.Usage != nil {
		p.Usage.RecordAPIKeyUsed(keyID)
		return
	}
	if recorder, ok := p.Keys.(interfaces.TenantAPIKeyUsageRecorder); ok {
		recorder.RecordAPIKeyUsed(keyID)
	}
}

// parseBusinessDataBearer accepts either the exact raw opaque token or the
// single exact "Bearer " scheme-prefixed form. Empty values, any whitespace or
// control byte in the token, non-ASCII bytes and malformed schemes (Basic,
// lowercase bearer, double spaces, bare "Bearer") are rejected.
func parseBusinessDataBearer(raw string) (string, bool) {
	if raw == "" || len(raw) > businessDataBearerMaxLen {
		return "", false
	}
	token := raw
	if strings.HasPrefix(raw, "Bearer ") {
		token = raw[len("Bearer "):]
	}
	if token == "" || token == "Bearer" {
		return "", false
	}
	for i := 0; i < len(token); i++ {
		c := token[i]
		if c <= 0x20 || c == 0x7f || c >= 0x80 {
			return "", false
		}
	}
	return token, true
}

func containsIdentityControl(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func identityUnauthenticated() error {
	return businessdata.NewError(businessdata.CodeUnauthenticated)
}

func identityCoordinatorUnavailable() error {
	return businessdata.NewError(businessdata.CodeCoordinatorUnavailable)
}
