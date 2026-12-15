package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

// ErrLegacyResourceIntegrityInvalid indicates that the bytes read from storage
// failed digest format or recorded-size validation during legacy hash bootstrap.
var ErrLegacyResourceIntegrityInvalid = errors.New("legacy resource integrity verification failed")

// InitializeLegacyContentHash lazily initializes an empty resources.content_hash
// for an active legacy Web message/temporary_document resource after proving
// live authorization both before and after hashing the resource's exact stored
// bytes.
//
// It returns (false, nil) when the resource already has a populated hash (no
// I/O or mutation) or when an identical concurrent CAS winner already populated
// the exact same hash and size; (true, nil) when this call won the CAS update;
// and (false, err) on any denial, read error, size mismatch, or CAS conflict.
func (s *resourceCatalog) InitializeLegacyContentHash(
	ctx context.Context,
	reference string,
	hashFn interfaces.ResourceContentHasher,
) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if s == nil || s.repo == nil || s.authority == nil || hashFn == nil {
		return false, access.ErrForbidden
	}
	if err := s.checkAssetResourceRead(ctx, reference); err != nil {
		return false, err
	}
	before, err := s.Resolve(ctx, reference)
	if err != nil {
		return false, err
	}
	if before == nil {
		return false, access.ErrForbidden
	}
	if before.ContentHash != "" {
		return false, nil
	}
	authorizer, ok := s.authority.(legacyContentHashInitAuthorizer)
	if !ok {
		return false, access.ErrForbidden
	}
	integrityRepo, ok := s.repo.(interfaces.ResourceIntegrityRepository)
	if !ok {
		return false, access.ErrForbidden
	}

	// Phase 1: pre-read live authorization gate before any storage I/O.
	if _, err := authorizer.AuthorizeLegacyContentHashInit(ctx, before); err != nil {
		return false, err
	}

	// Phase 2: stream exact physical bytes from the resource's stored backend.
	snapshot := *before
	digestHex, actualSize, err := hashFn(ctx, &snapshot)
	if err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if !isValidLowerSHA256(digestHex) || actualSize < 0 || (before.Size > 0 && actualSize != before.Size) {
		return false, fmt.Errorf("%w: size or digest mismatch", ErrLegacyResourceIntegrityInvalid)
	}

	// Phase 3: post-read live authorization gate before CAS persistence.
	postAuth, err := authorizer.AuthorizeLegacyContentHashInit(ctx, before)
	if err != nil {
		return false, err
	}
	if err := s.checkAssetResourceRead(ctx, reference); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}

	return integrityRepo.InitializeLegacyContentHash(ctx, interfaces.LegacyResourceHashInit{
		Expected:    before,
		OwnerType:   postAuth.OwnerType,
		OwnerID:     postAuth.OwnerID,
		ContentHash: digestHex,
		Size:        actualSize,
	})
}

// CreateAccessGrantWithLegacyHashInit runs ordinary CreateAccessGrant directly
// for already-hashed resources. When an active Web message/temporary_document
// resource has an empty content_hash, it performs guarded lazy initialization
// using hashFn and then replays ordinary CreateAccessGrant against the reloaded
// pinned row.
func (s *resourceCatalog) CreateAccessGrantWithLegacyHashInit(
	ctx context.Context,
	reference string,
	ttl time.Duration,
	hashFn interfaces.ResourceContentHasher,
) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := s.checkAssetResourceRead(ctx, reference); err != nil {
		return "", err
	}
	resource, err := s.Resolve(ctx, reference)
	if err != nil {
		return "", err
	}
	if resource != nil && resource.ContentHash == "" && hashFn != nil {
		_, initErr := s.InitializeLegacyContentHash(ctx, reference, hashFn)
		if initErr != nil {
			// Non-Web machine principals and knowledge/knowledge_asset-bound
			// resources are never mutated by H2; delegate to ordinary grant
			// issuance so existing knowledge grants and machine policy stay
			// intact. Every other failure (unauthorized Web caller, revoked
			// session/key/member, expired/deleted owner, backend/size/CAS error)
			// fails closed without attempting grant creation.
			if !errors.Is(initErr, errLegacyHashInitNonWeb) &&
				!errors.Is(initErr, errLegacyHashInitProtected) {
				return "", initErr
			}
		}
	}
	return s.CreateAccessGrant(ctx, reference, ttl)
}

func isValidLowerSHA256(value string) bool {
	if len(value) != 64 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

var _ interfaces.LegacyResourceGrantCatalog = (*resourceCatalog)(nil)
