package repository

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const resourceOwnerKnowledgeAsset = "knowledge_asset"

// ErrLegacyResourceHashConflict indicates that a legacy empty-hash CAS update
// could not be applied and the reloaded row did not match an identical active,
// non-protected concurrent winner.
var ErrLegacyResourceHashConflict = errors.New("legacy resource integrity initialization conflict")

// InitializeLegacyContentHash performs a narrow CAS initialization of an empty
// resources.content_hash (and zero size) for an active, non-deleted, unexpired
// legacy message or temporary_document resource with unchanged canonical
// identity and no knowledge/knowledge_asset bindings.
//
// It returns (true, nil) when this caller wrote the hash, (false, nil) when a
// concurrent writer already persisted the exact same hash/size for the exact
// same active non-protected resource, and (false, err) on any conflict,
// tombstone, expiry, identity drift, or protected binding.
func (r *resourceRepository) InitializeLegacyContentHash(
	ctx context.Context,
	init interfaces.LegacyResourceHashInit,
) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if r == nil || r.db == nil || !validLegacyHashInitInput(init) {
		return false, ErrLegacyResourceHashConflict
	}
	expected := init.Expected
	now := time.Now().UTC()
	if expected.ExpiresAt != nil && !expected.ExpiresAt.After(now) {
		return false, ErrLegacyResourceHashConflict
	}

	var updated bool
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current types.StoredResource
		if err := tx.Unscoped().Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ?", expected.ID).Take(&current).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrLegacyResourceHashConflict
			}
			return err
		}
		// The row lock may have waited past the resource's TTL. Use the time
		// after lock acquisition for both validation and the conditional write.
		now = time.Now().UTC()
		if current.ExpiresAt != nil && !current.ExpiresAt.After(now) {
			return ErrLegacyResourceHashConflict
		}
		// Require exact expiry identity on the locked row before any CAS write
		// so drift between two future timestamps never mutates the resource.
		if !sameOptionalTime(expected.ExpiresAt, current.ExpiresAt) {
			return ErrLegacyResourceHashConflict
		}

		expiresClause := "AND expires_at IS NULL"
		args := []any{
			init.ContentHash,
			init.Size,
			now,
			expected.ID,
			expected.TenantID,
			expected.Handle,
			expected.StorageBackendID,
			expected.Provider,
			expected.PhysicalPath,
			expected.LocationHash,
			expected.Lifecycle,
			types.ResourceStateActive,
		}
		if expected.ExpiresAt != nil {
			if tx.Dialector.Name() == "postgres" {
				expiresClause = "AND expires_at IS NOT NULL AND expires_at = ? AND expires_at > ?"
				args = append(args, expected.ExpiresAt.UTC(), now)
			} else {
				expiresClause = "AND expires_at IS NOT NULL AND expires_at > ?"
				args = append(args, now)
			}
		}
		args = append(args,
			expected.Size,
			types.ResourceOwnerKnowledge,
			resourceOwnerKnowledgeAsset,
			init.OwnerType,
			init.OwnerID,
		)

		query := `UPDATE resources
SET content_hash = ?,
    size = CASE WHEN size = 0 THEN ? ELSE size END,
    updated_at = ?
WHERE id = ?
  AND tenant_id = ?
  AND handle = ?
  AND COALESCE(storage_backend_id, '') = ?
  AND provider = ?
  AND physical_path = ?
  AND location_hash = ?
  AND lifecycle = ?
  AND state = ?
  AND deleted_at IS NULL
  ` + expiresClause + `
  AND content_hash = ''
  AND size = ?
  AND NOT EXISTS (
    SELECT 1 FROM resource_bindings b
    WHERE b.resource_id = resources.id
      AND b.owner_type IN (?, ?)
  )
  AND EXISTS (
    SELECT 1 FROM resource_bindings b
    WHERE b.resource_id = resources.id
      AND b.tenant_id = resources.tenant_id
      AND b.owner_type = ?
      AND b.owner_id = ?
  )`

		result := tx.Exec(query, args...)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 1 {
			if expected.ExpiresAt != nil && tx.Dialector.Name() != "postgres" {
				var after types.StoredResource
				if err := tx.Unscoped().Where("id = ?", expected.ID).Take(&after).Error; err != nil {
					return err
				}
				if !sameOptionalTime(expected.ExpiresAt, after.ExpiresAt) {
					return ErrLegacyResourceHashConflict
				}
			}
			updated = true
			return nil
		}

		// RowsAffected == 0: accept a concurrent winner ONLY if the reloaded
		// canonical identity, active/unexpired state, hash, size, and owner
		// constraints match identically and no protected owner appeared.
		var fresh types.StoredResource
		if err := tx.Unscoped().Where("id = ?", expected.ID).Take(&fresh).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrLegacyResourceHashConflict
			}
			return err
		}
		if !concurrentWinnerMatches(expected, &fresh, init.ContentHash, init.Size, now) {
			return ErrLegacyResourceHashConflict
		}
		var protectedCount int64
		if err := tx.Table("resource_bindings").
			Where("resource_id = ? AND owner_type IN ?", fresh.ID,
				[]string{types.ResourceOwnerKnowledge, resourceOwnerKnowledgeAsset}).
			Count(&protectedCount).Error; err != nil {
			return err
		}
		if protectedCount != 0 {
			return ErrLegacyResourceHashConflict
		}
		var ownerCount int64
		if err := tx.Table("resource_bindings").
			Where("resource_id = ? AND tenant_id = ? AND owner_type = ? AND owner_id = ?",
				fresh.ID, fresh.TenantID, init.OwnerType, init.OwnerID).
			Count(&ownerCount).Error; err != nil {
			return err
		}
		if ownerCount == 0 {
			return ErrLegacyResourceHashConflict
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return updated, nil
}

func validLegacyHashInitInput(init interfaces.LegacyResourceHashInit) bool {
	expected := init.Expected
	if expected == nil || expected.ID == "" || expected.TenantID == 0 || expected.Handle == "" ||
		expected.PhysicalPath == "" || expected.LocationHash == "" || expected.Lifecycle == "" {
		return false
	}
	provider := strings.ToLower(strings.TrimSpace(expected.Provider))
	if provider == "" || provider == "dummy" {
		return false
	}
	if expected.State != types.ResourceStateActive || expected.DeletedAt.Valid {
		return false
	}
	if expected.ContentHash != "" {
		return false
	}
	if expected.Size < 0 || init.Size < 0 {
		return false
	}
	if expected.Size > 0 && expected.Size != init.Size {
		return false
	}
	if !isValidSHA256Hex(init.ContentHash) {
		return false
	}
	if (init.OwnerType != types.ResourceOwnerMessage &&
		init.OwnerType != types.ResourceOwnerTemporaryDocument) ||
		strings.TrimSpace(init.OwnerID) == "" {
		return false
	}
	return true
}

func concurrentWinnerMatches(
	expected, fresh *types.StoredResource,
	wantHash string,
	wantSize int64,
	now time.Time,
) bool {
	if expected == nil || fresh == nil {
		return false
	}
	if fresh.State != types.ResourceStateActive || fresh.DeletedAt.Valid {
		return false
	}
	if fresh.ExpiresAt != nil && !fresh.ExpiresAt.After(now) {
		return false
	}
	if !sameOptionalTime(expected.ExpiresAt, fresh.ExpiresAt) {
		return false
	}
	return fresh.ID == expected.ID &&
		fresh.TenantID == expected.TenantID &&
		fresh.Handle == expected.Handle &&
		fresh.StorageBackendID == expected.StorageBackendID &&
		fresh.Provider == expected.Provider &&
		fresh.PhysicalPath == expected.PhysicalPath &&
		fresh.LocationHash == expected.LocationHash &&
		fresh.Lifecycle == expected.Lifecycle &&
		fresh.ContentHash == wantHash &&
		fresh.Size == wantSize
}

func sameOptionalTime(a, b *time.Time) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.UTC().Equal(b.UTC())
}

func isValidSHA256Hex(value string) bool {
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

var _ interfaces.ResourceIntegrityRepository = (*resourceRepository)(nil)
