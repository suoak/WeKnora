package service

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	secutils "github.com/Tencent/WeKnora/internal/utils"
	"gorm.io/gorm"
)

const defaultResourceGrantTTL = 2 * time.Hour

// grantAuthorityKey separates the derived-token HMAC domain from the v1 tokens
// minted before capability rows carried a server-owned issuer. A v1 token can
// therefore never collide with a v2 row, and both stop resolving: v1 rows have
// authority_version = 0 and are denied at redemption.
const grantAuthorityKey = "resource_grant:v2"

type resourceCatalog struct {
	repo interfaces.ResourceRepository
	// authority and revalidator are the production grant-authority adapter. They
	// are injected after construction because the catalog is also built directly
	// in tests and worker code; a nil adapter fails closed (issuance and
	// redemption both deny) rather than minting an unattributable capability.
	authority   access.GrantAuthorityIssuer
	revalidator access.IssuedGrantRevalidator
}

// SetGrantAuthority wires the live grant-authority adapter into the catalog.
// The container invokes it once; a catalog without it denies every issuance and
// redemption instead of writing a row no one can revalidate.
func (s *resourceCatalog) SetGrantAuthority(
	issuer access.GrantAuthorityIssuer, revalidator access.IssuedGrantRevalidator,
) {
	s.authority = issuer
	s.revalidator = revalidator
}

// CheckAssetResourceRead checks lifecycle before any storage read or URL mint.
func (s *resourceCatalog) CheckAssetResourceRead(ctx context.Context, reference string) error {
	if gate, ok := s.repo.(interface {
		CheckAssetResourceRead(context.Context, string) error
	}); ok {
		return gate.CheckAssetResourceRead(ctx, reference)
	}
	return nil
}

// DeleteAssetResource applies the repository retention lock before physical I/O.
func (s *resourceCatalog) DeleteAssetResource(
	ctx context.Context,
	reference string,
	remove func(context.Context, string) error,
) (bool, error) {
	if gate, ok := s.repo.(interface {
		DeleteAssetResource(context.Context, string, func(context.Context, string) error) (bool, error)
	}); ok {
		return gate.DeleteAssetResource(ctx, reference, remove)
	}
	return false, nil
}

func (s *resourceCatalog) CheckLegacyFileRead(ctx context.Context, tenant uint64, path string) (bool, error) {
	if gate, ok := s.repo.(interface {
		CheckLegacyFileRead(context.Context, uint64, string) (bool, error)
	}); ok {
		return gate.CheckLegacyFileRead(ctx, tenant, path)
	}
	return false, nil
}

// NewResourceCatalog creates the stable resource-reference domain service.
func NewResourceCatalog(repo interfaces.ResourceRepository) interfaces.ResourceCatalog {
	return &resourceCatalog{repo: repo}
}

func randomResourceToken() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func resourceLocationHash(path string) string {
	sum := sha256.Sum256([]byte(path))
	return hex.EncodeToString(sum[:])
}

func (s *resourceCatalog) Register(
	ctx context.Context,
	tenantID uint64,
	physicalPath string,
	meta interfaces.ResourceRegistration,
) (string, error) {
	physicalPath = strings.TrimSpace(physicalPath)
	if tenantID == 0 || physicalPath == "" {
		return "", fmt.Errorf("resource registration requires tenant and physical path")
	}
	if _, ok := types.ParseResourcePath(physicalPath); ok {
		return physicalPath, nil
	}
	locationHash := resourceLocationHash(physicalPath)
	existing, err := s.repo.GetByTenantLocation(ctx, tenantID, locationHash)
	if err != nil {
		return "", err
	}
	if existing != nil {
		return types.BuildResourcePath(existing.Handle), nil
	}

	backendID, inner, scoped := types.ParseStorageBackendPath(physicalPath)
	providerPath := physicalPath
	if scoped {
		providerPath = inner
	}
	provider := types.ParseProviderScheme(providerPath)
	if provider == "" {
		return "", fmt.Errorf("resource physical path has unsupported provider scheme")
	}
	lifecycle := types.ResourceLifecyclePersistent
	if meta.Temporary {
		lifecycle = types.ResourceLifecycleTemporary
	}
	for attempt := 0; attempt < 4; attempt++ {
		handle, tokenErr := randomResourceToken()
		if tokenErr != nil {
			return "", tokenErr
		}
		resource := &types.StoredResource{
			Handle:           handle,
			TenantID:         tenantID,
			StorageBackendID: backendID,
			Provider:         provider,
			PhysicalPath:     physicalPath,
			LocationHash:     locationHash,
			Kind:             meta.Kind,
			MimeType:         meta.MimeType,
			OriginalName:     meta.OriginalName,
			Size:             meta.Size,
			ContentHash:      meta.ContentHash,
			Lifecycle:        lifecycle,
		}
		if err := s.repo.Create(ctx, resource); err == nil {
			return types.BuildResourcePath(handle), nil
		} else if !strings.Contains(strings.ToLower(err.Error()), "unique") {
			return "", err
		}
		existing, lookupErr := s.repo.GetByTenantLocation(ctx, tenantID, locationHash)
		if lookupErr == nil && existing != nil {
			return types.BuildResourcePath(existing.Handle), nil
		}
	}
	return "", fmt.Errorf("failed to allocate unique resource handle")
}

func (s *resourceCatalog) Resolve(ctx context.Context, reference string) (*types.StoredResource, error) {
	handle, ok := types.ParseResourcePath(reference)
	if !ok {
		return nil, fmt.Errorf("invalid resource reference")
	}
	resource, err := s.repo.GetByHandle(ctx, handle)
	if err != nil {
		return nil, err
	}
	if resource == nil {
		return nil, fmt.Errorf("resource not found")
	}
	return resource, nil
}

func (s *resourceCatalog) ResolvePath(ctx context.Context, value string) (string, *types.StoredResource, error) {
	if _, ok := types.ParseResourcePath(value); !ok {
		return value, nil, nil
	}
	resource, err := s.Resolve(ctx, value)
	if err != nil {
		return "", nil, err
	}
	return resource.PhysicalPath, resource, nil
}

func (s *resourceCatalog) Bind(ctx context.Context, reference, ownerType, ownerID, relation string) error {
	resource, err := s.Resolve(ctx, reference)
	if err != nil {
		return err
	}
	if strings.TrimSpace(ownerType) == "" || strings.TrimSpace(ownerID) == "" {
		return fmt.Errorf("resource binding requires owner type and id")
	}
	if relation == "" {
		relation = "attachment"
	}
	return s.repo.CreateBinding(ctx, &types.ResourceBinding{
		ResourceID: resource.ID,
		TenantID:   resource.TenantID,
		OwnerType:  ownerType,
		OwnerID:    ownerID,
		Relation:   relation,
	})
}

func (s *resourceCatalog) IsReferencedByKnowledgeBase(
	ctx context.Context,
	tenantID uint64,
	kbID, reference string,
) (bool, error) {
	physical, resource, err := s.ResolvePath(ctx, reference)
	if err != nil {
		return false, err
	}
	if resource == nil {
		resource, err = s.repo.GetByTenantLocation(ctx, tenantID, resourceLocationHash(physical))
		if err != nil {
			return false, err
		}
	}
	if resource == nil || resource.TenantID != tenantID {
		return false, nil
	}
	return s.repo.IsReferencedByKnowledgeBase(ctx, tenantID, kbID, resource.ID)
}

// GetMessageFileBindings resolves registered aliases before reading authoritative origins.
func (s *resourceCatalog) GetMessageFileBindings(
	ctx context.Context, tenantID uint64, reference, messageID string,
) (*types.MessageFileBindings, error) {
	physical, resource, err := s.ResolvePath(ctx, reference)
	if err != nil {
		return nil, err
	}
	if resource == nil {
		resource, err = s.repo.GetByTenantLocation(ctx, tenantID, resourceLocationHash(physical))
		if err != nil {
			return nil, err
		}
	}
	if resource == nil || resource.TenantID != tenantID {
		return &types.MessageFileBindings{}, nil
	}
	return s.repo.GetMessageFileBindings(ctx, tenantID, resource.ID, messageID)
}

// Release implements interfaces.ResourceCatalog.
//
// Unbinding and counting are deliberately not a single transaction. A racing
// bind that lands between them makes the count too high, which keeps a live
// file — the safe direction. The opposite ordering could delete bytes another
// owner had just claimed.
func (s *resourceCatalog) Release(
	ctx context.Context, reference, ownerType, ownerID string,
) (int64, error) {
	if strings.TrimSpace(ownerType) == "" || strings.TrimSpace(ownerID) == "" {
		return -1, fmt.Errorf("resource release requires owner type and id")
	}
	if _, ok := types.ParseResourcePath(reference); !ok {
		// A raw provider path predates the catalog and has no bindings to
		// account for; the caller keeps its previous delete behaviour.
		return -1, nil
	}
	resource, err := s.Resolve(ctx, reference)
	if err != nil {
		return -1, err
	}
	if err := s.repo.DeleteBinding(ctx, resource.ID, ownerType, ownerID); err != nil {
		return -1, err
	}
	return s.repo.CountBindings(ctx, resource.ID)
}

func (s *resourceCatalog) MarkDeleted(ctx context.Context, reference string) error {
	resource, err := s.Resolve(ctx, reference)
	if err != nil {
		return err
	}
	return s.repo.MarkDeleted(ctx, resource.ID)
}

// CheckAssetResourceDeletion is a storage-layer extension to the catalog.
func (s *resourceCatalog) CheckAssetResourceDeletion(ctx context.Context, reference string) error {
	if guard, ok := s.repo.(interface {
		CheckAssetResourceDeletion(context.Context, string) error
	}); ok {
		return guard.CheckAssetResourceDeletion(ctx, reference)
	}
	return nil
}

func (s *resourceCatalog) checkAssetResourceRead(ctx context.Context, reference string) error {
	if guard, ok := s.repo.(interface {
		CheckAssetResourceRead(context.Context, string) error
	}); ok {
		return guard.CheckAssetResourceRead(ctx, reference)
	}
	return nil
}

func (s *resourceCatalog) CreateAccessGrant(ctx context.Context, reference string, ttl time.Duration) (string, error) {
	if err := s.checkAssetResourceRead(ctx, reference); err != nil {
		return "", err
	}
	resource, err := s.Resolve(ctx, reference)
	if err != nil {
		return "", err
	}
	// A capability is only as good as the server-owned issuer recorded on it.
	// Without a live adapter there is no one to revalidate at redemption, so
	// issuance fails closed instead of minting an unattributable row.
	if s.authority == nil {
		return "", access.ErrForbidden
	}
	authority, err := s.authority.IssueGrantAuthority(ctx, resource)
	if err != nil {
		return "", err
	}
	if ttl <= 0 {
		ttl = defaultResourceGrantTTL
	}
	// Opportunistic cleanup keeps high-volume IM rendering from accumulating
	// expired capability rows; failure is non-fatal to the current grant.
	_ = s.repo.DeleteExpiredGrants(ctx, time.Now().UTC())

	// Prefer reusing this resource's live grant for the same issuer. Rendering
	// an answer or re-reading a message history would otherwise insert one row
	// per image per request, which turns a read endpoint into a write-heavy one;
	// keying by issuer keeps revocation per-actor instead of per-object.
	token, err := s.reuseOrCreateDerivedGrant(ctx, resource.ID, authority, ttl)
	if err != nil {
		return "", err
	}
	if token != "" {
		return token, nil
	}

	// No reusable grant: either this deployment cannot derive tokens, or the
	// derived one is not usable. Mint a fresh random token.
	for attempt := 0; attempt < 4; attempt++ {
		token, tokenErr := randomResourceToken()
		if tokenErr != nil {
			return "", tokenErr
		}
		grant := newResourceAccessGrant(resource.ID, authority, time.Now().UTC().Add(ttl))
		grant.TokenHash = resourceLocationHash(token)
		if err := s.repo.CreateGrant(ctx, grant); err == nil {
			return token, nil
		} else if !isUniqueViolation(err) {
			return "", err
		}
	}
	return "", fmt.Errorf("failed to allocate unique resource access token")
}

// newResourceAccessGrant copies the server-produced issuance evidence onto the
// row. HTTP request bodies never reach this function, so no client can populate
// the issuer, operation or document evidence.
func newResourceAccessGrant(
	resourceID string, authority access.GrantAuthority, expiresAt time.Time,
) *types.ResourceAccessGrant {
	return &types.ResourceAccessGrant{
		ResourceID:          resourceID,
		AccessScope:         string(authority.Operation),
		ExpiresAt:           expiresAt,
		AuthorityVersion:    types.ResourceGrantAuthorityVersion,
		IssuerPrincipalType: authority.PrincipalType,
		IssuerPrincipalID:   authority.PrincipalID,
		IssuerUserID:        authority.UserID,
		IssuerTenantID:      authority.TenantID,
		CredentialKeyID:     authority.CredentialKeyID,
		OwnerType:           authority.OwnerType,
		OwnerID:             authority.OwnerID,
		KnowledgeBaseID:     authority.KnowledgeBaseID,
		KnowledgeID:         authority.KnowledgeID,
		DocumentVersion:     authority.DocumentVersion,
		ContentHash:         authority.ContentHash,
		Operation:           string(authority.Operation),
	}
}

// reuseOrCreateDerivedGrant returns the token of a live grant for
// (resourceID, issuer) in the current window, creating the row on first use.
// It returns ("", nil) when the caller must fall back to a random token.
//
// The token is derived rather than random so it can be recomputed without ever
// storing it: the table holds only the hash, as before, and the plaintext token
// cannot be reconstructed from a database dump without SYSTEM_AES_KEY.
// Authorization still lives entirely in the row — a revoked or expired grant
// stops resolving even though the token derives to the same value.
func (s *resourceCatalog) reuseOrCreateDerivedGrant(
	ctx context.Context, resourceID string, authority access.GrantAuthority, ttl time.Duration,
) (string, error) {
	token, expiresAt, ok := derivedGrantToken(resourceID, authority, ttl)
	if !ok {
		return "", nil
	}
	tokenHash := resourceLocationHash(token)
	now := time.Now().UTC()

	existing, err := s.repo.GetValidGrant(ctx, tokenHash, now)
	if err != nil {
		return "", err
	}
	if existing != nil {
		// Reuse only when the persisted row records exactly the authority this
		// issuance just derived AND that authority still passes live policy.
		// Comparing the issuer alone would hand a token minted under another
		// credential, owner or content version to the caller who asked now.
		if !grantMatchesAuthority(existing, resourceID, authority) {
			return "", nil
		}
		if s.revalidator == nil || s.revalidator.RevalidateIssuedGrant(ctx, existing) != nil {
			return "", nil
		}
		return token, nil
	}

	grant := newResourceAccessGrant(resourceID, authority, expiresAt)
	// The row stores only the hash; redemption recomputes it from the presented
	// token. Omitting it would create a row that can never resolve and would
	// collide with the next insert on the unique token_hash index.
	grant.TokenHash = tokenHash
	err = s.repo.CreateGrant(ctx, grant)
	switch {
	case err == nil:
		return token, nil
	case isUniqueViolation(err):
		// Another request may have won the race; a revoked row blocks re-insert.
		// The winner is only reusable when it records this exact authority and
		// still passes live revalidation — the unique index proves identity of
		// the token, not of the capability.
		winner, lookupErr := s.repo.GetValidGrant(ctx, tokenHash, now)
		if lookupErr != nil {
			return "", lookupErr
		}
		if winner != nil && grantMatchesAuthority(winner, resourceID, authority) &&
			s.revalidator != nil && s.revalidator.RevalidateIssuedGrant(ctx, winner) == nil {
			return token, nil
		}
		return "", nil
	default:
		return "", err
	}
}

// derivedGrantToken computes the token for (resourceID, issuer) in the current
// time window, together with the expiry a newly created row must carry. The
// window is half the TTL, so a reused grant always has at least ttl/2 of life
// left and one row covers every request in that window.
//
// Returns ok=false when SYSTEM_AES_KEY is not configured, in which case grants
// stay random and per-request as they were.
func derivedGrantToken(
	resourceID string, authority access.GrantAuthority, ttl time.Duration,
) (string, time.Time, bool) {
	key := secutils.SystemHMACKey()
	window := ttl / 2
	if key == nil || window <= 0 || resourceID == "" || authority.PrincipalID == "" {
		return "", time.Time{}, false
	}
	windowStart := time.Now().UTC().Truncate(window)
	mac := hmac.New(sha256.New, key)
	// The complete bound authority identity is part of the derivation, encoded
	// canonically (length-prefixed, no delimiter ambiguity): a token minted for
	// one principal, credential, owner, document version, content, tenant or
	// operation cannot be replayed for another, and per-issuer revocation is
	// enforceable. Leaving any part out would let the same resource hand one
	// actor's token to another whenever their unhashed fields differed.
	//
	// The window start is appended last so the same authority re-derives to the
	// same token across the reuse window.
	fields := []string{
		grantAuthorityKey, resourceID,
		string(authority.PrincipalType), authority.PrincipalID, authority.UserID,
		strconv.FormatUint(authority.TenantID, 10),
		strconv.FormatUint(authority.CredentialKeyID, 10),
		authority.OwnerType, authority.OwnerID,
		authority.KnowledgeBaseID, authority.KnowledgeID,
		strconv.FormatInt(authority.DocumentVersion, 10), authority.ContentHash,
		string(authority.Operation),
		strconv.FormatInt(windowStart.Unix(), 10),
	}
	for _, field := range fields {
		_, _ = fmt.Fprintf(mac, "%d:%s|", len(field), field)
	}
	token := base64.RawURLEncoding.EncodeToString(mac.Sum(nil)[:16])
	return token, windowStart.Add(ttl), true
}

// grantMatchesAuthority reports whether a persisted grant records exactly the
// server-owned authority an issuance just derived. The token derivation covers
// the same fields; this comparison keeps a reused row from being handed out
// when its stored evidence differs, so a matching hash can never stand in for
// a matching capability.
func grantMatchesAuthority(
	grant *types.ResourceAccessGrant, resourceID string, authority access.GrantAuthority,
) bool {
	if grant == nil {
		return false
	}
	return grant.ResourceID == resourceID &&
		grant.AuthorityVersion == types.ResourceGrantAuthorityVersion &&
		grant.IssuerPrincipalType == authority.PrincipalType &&
		grant.IssuerPrincipalID == authority.PrincipalID &&
		grant.IssuerUserID == authority.UserID &&
		grant.IssuerTenantID == authority.TenantID &&
		grant.CredentialKeyID == authority.CredentialKeyID &&
		grant.OwnerType == authority.OwnerType && grant.OwnerID == authority.OwnerID &&
		grant.KnowledgeBaseID == authority.KnowledgeBaseID &&
		grant.KnowledgeID == authority.KnowledgeID &&
		grant.DocumentVersion == authority.DocumentVersion &&
		grant.ContentHash == authority.ContentHash &&
		grant.Operation == string(authority.Operation) &&
		grant.AccessScope == string(authority.Operation)
}

// isUniqueViolation reports whether err is a duplicate-key error. Prefer
// gorm.ErrDuplicatedKey when TranslateError is enabled; fall back to the
// driver message for raw errors.
func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "duplicate") || strings.Contains(msg, "unique constraint")
}

func (s *resourceCatalog) ResolveAccessGrant(ctx context.Context, token string) (*types.StoredResource, error) {
	resource, _, err := s.ResolveAccessGrantContext(ctx, token)
	return resource, err
}

// ResolveAccessGrantContext returns verified issuer context for storage reads.
// Callers must preserve this context through the physical file boundary.
func (s *resourceCatalog) ResolveAccessGrantContext(
	ctx context.Context, token string,
) (*types.StoredResource, context.Context, error) {
	grant, err := s.repo.GetValidGrant(ctx, resourceLocationHash(strings.TrimSpace(token)), time.Now().UTC())
	if err != nil {
		return nil, nil, err
	}
	if grant == nil {
		return nil, nil, fmt.Errorf("resource access grant is invalid or expired")
	}
	// The token is transport only. Re-derive every live authorization fact for
	// the persisted issuer before any storage read; a missing adapter or a
	// legacy/foreign row denies rather than falling back to the row's existence.
	if s.revalidator == nil {
		return nil, nil, fmt.Errorf("resource access grant is invalid or expired")
	}
	if contextual, ok := s.revalidator.(interface {
		RevalidateIssuedGrantContext(context.Context, *types.ResourceAccessGrant) (context.Context, error)
	}); ok {
		ctx, err = contextual.RevalidateIssuedGrantContext(ctx, grant)
	} else {
		err = s.revalidator.RevalidateIssuedGrant(ctx, grant)
	}
	if err != nil || ctx == nil {
		return nil, nil, fmt.Errorf("resource access grant is invalid or expired")
	}
	resource, err := s.repo.GetByID(ctx, grant.ResourceID)
	if err != nil {
		return nil, nil, err
	}
	if resource == nil {
		return nil, nil, fmt.Errorf("resource not found")
	}
	if err := s.checkAssetResourceRead(ctx, resource.ID); err != nil {
		return nil, nil, err
	}
	return resource, ctx, nil
}
