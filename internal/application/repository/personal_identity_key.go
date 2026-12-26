package repository

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/utils"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var errPersonalIdentityMutation = types.ErrPersonalIdentityUnavailable

func fixedPersonalIdentityError(err error) error {
	if err == nil || errors.Is(err, ErrTenantAPIKeyNotFound) {
		return err
	}
	return errPersonalIdentityMutation
}

// SupportsPersonalIdentityKeys reports the versioned PostgreSQL-only capability.
func (r *tenantAPIKeyRepository) SupportsPersonalIdentityKeys() bool {
	return r != nil && r.db != nil && r.db.Dialector.Name() == "postgres"
}

func lockPersonalIdentityOwner(tx *gorm.DB, ctx context.Context, userID string) error {
	principal, ok := types.PrincipalFromContext(ctx)
	_, machine := types.TenantAPIKeyScopeFromContext(ctx)
	if !ok || principal.Type != types.PrincipalWebUser || principal.ID != userID || userID == "" ||
		machine || (tx.Dialector.Name() != "postgres" && tx.Dialector.Name() != "sqlite") {
		return errPersonalIdentityMutation
	}
	var owner struct{ ID string }
	if err := tx.Table("users").Clauses(clause.Locking{Strength: "SHARE"}).Select("id").
		Where("id=? AND is_active=true AND deleted_at IS NULL", userID).Take(&owner).Error; err != nil {
		return errPersonalIdentityMutation
	}
	return nil
}

func (r *tenantAPIKeyRepository) revokePersonalIdentityKey(ctx context.Context, userID string, id uint64) error {
	if !r.SupportsPersonalIdentityKeys() {
		return types.ErrPersonalIdentityUnsupported
	}
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockPersonalIdentityOwner(tx, ctx, userID); err != nil {
			return err
		}
		// Revocation may disable an owned identity credential with corrupted
		// scope rows; it never repairs or grants that invalid authorization.
		current, err := lockUserMCPMutationKey(tx, userID, id)
		if err != nil || !current.IdentityOnly {
			return ErrTenantAPIKeyNotFound
		}
		now := time.Now().UTC()
		if err := tx.Model(&types.TenantAPIKey{}).Where("id=? AND key_hash=?", id, current.KeyHash).
			Update("revoked_at", &now).Error; err != nil {
			return errPersonalIdentityMutation
		}
		return personalIdentityAudit(tx, current, userID, types.AuditActionUserMCPKeyRevoked)
	})
	return fixedPersonalIdentityError(err)
}

// CommitUserMCPKeyAccess commits a system-scope audit before releasing an empty
// scope credential's metadata or revealed secret. It verifies the live hash.
func (r *tenantAPIKeyRepository) CommitUserMCPKeyAccess(ctx context.Context, userID string,
	id uint64, expectedHash string, action types.AuditAction,
) error {
	if action != types.AuditActionUserMCPKeyRead && action != types.AuditActionUserMCPKeyRevealed {
		return errPersonalIdentityMutation
	}
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockPersonalIdentityOwner(tx, ctx, userID); err != nil {
			return err
		}
		var current types.TenantAPIKey
		err := tx.Session(&gorm.Session{SkipHooks: true}).Clauses(clause.Locking{Strength: "SHARE"}).
			Where("id=? AND owner_user_id=? AND scope_type=? AND key_hash=?", id, userID,
				types.APIKeyScopeUserMCP, expectedHash).First(&current).Error
		if err != nil {
			return ErrTenantAPIKeyNotFound
		}
		if current.IdentityOnly && tx.Dialector.Name() != "postgres" {
			return errPersonalIdentityMutation
		}
		if action == types.AuditActionUserMCPKeyRevealed && (current.RevokedAt != nil ||
			current.ExpiresAt != nil && !current.ExpiresAt.After(time.Now().UTC())) {
			return ErrTenantAPIKeyNotFound
		}
		var scopes int64
		err = tx.Model(&types.APIKeyTenantScope{}).Where("api_key_id=?", id).Count(&scopes).Error
		if err != nil || scopes != 0 {
			return errPersonalIdentityMutation
		}
		return personalIdentityAudit(tx, &current, userID, action)
	})
	return fixedPersonalIdentityError(err)
}

func personalIdentityAudit(tx *gorm.DB, key *types.TenantAPIKey, userID string, action types.AuditAction) error {
	if key == nil || key.ID == 0 || key.OwnerUserID == nil || *key.OwnerUserID != userID {
		return errPersonalIdentityMutation
	}
	id := strconv.FormatUint(key.ID, 10)
	details, _ := json.Marshal(map[string]any{"credential_id": key.ID, "identity_only": key.IdentityOnly})
	entry := &types.AuditLog{
		TenantID: 0, ActorUserID: userID, Action: action, ScopeType: "personal_identity",
		ScopeID: id, TargetType: "user_mcp_key", TargetID: id,
		Outcome: types.AuditOutcomeSuccess, Details: types.JSON(details),
	}
	if err := tx.Create(entry).Error; err != nil {
		return errPersonalIdentityMutation
	}
	return nil
}

func lockPersonalIdentityKey(tx *gorm.DB, userID string, id uint64) (*types.TenantAPIKey, error) {
	if tx.Dialector.Name() != "postgres" {
		return nil, errPersonalIdentityMutation
	}
	current, err := lockUserMCPMutationKey(tx, userID, id)
	if err != nil || !current.IdentityOnly || current.ValidatePersonalIdentityKey() != nil {
		return nil, ErrTenantAPIKeyNotFound
	}
	empty, err := personalKeyHasNoScopes(tx, id)
	if err != nil || !empty {
		return nil, errPersonalIdentityMutation
	}
	return current, nil
}

func lockUserMCPMutationKey(tx *gorm.DB, userID string, id uint64) (*types.TenantAPIKey, error) {
	var current types.TenantAPIKey
	err := tx.Session(&gorm.Session{SkipHooks: true}).Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("id=? AND owner_user_id=? AND scope_type=? AND revoked_at IS NULL", id, userID,
			types.APIKeyScopeUserMCP).First(&current).Error
	if err != nil {
		return nil, ErrTenantAPIKeyNotFound
	}
	return &current, nil
}

func personalKeyHasNoScopes(tx *gorm.DB, id uint64) (bool, error) {
	var scopes int64
	if err := tx.Model(&types.APIKeyTenantScope{}).Where("api_key_id=?", id).Count(&scopes).Error; err != nil {
		return false, errPersonalIdentityMutation
	}
	return scopes == 0, nil
}

func (r *tenantAPIKeyRepository) replacePersonalIdentityKey(ctx context.Context, userID string,
	key *types.TenantAPIKey,
) (*types.TenantAPIKey, error) {
	if key.ValidatePersonalIdentityKey() != nil {
		return nil, errPersonalIdentityMutation
	}
	var result *types.TenantAPIKey
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockPersonalIdentityOwner(tx, ctx, userID); err != nil {
			return err
		}
		current, err := lockPersonalIdentityKey(tx, userID, key.ID)
		if err != nil {
			return err
		}
		if current.KeyHash != key.KeyHash || key.UpdatedAt.IsZero() || !current.UpdatedAt.Equal(key.UpdatedAt) {
			return ErrTenantAPIKeyNotFound
		}
		changedAt := time.Now().UTC().Truncate(time.Microsecond)
		updates := map[string]any{
			"name": key.Name, "client_type": key.ClientType,
			"expires_at": key.ExpiresAt, "updated_at": changedAt,
		}
		if err := tx.Model(&types.TenantAPIKey{}).Where("id=? AND key_hash=?", current.ID,
			current.KeyHash).Updates(updates).Error; err != nil {
			return errPersonalIdentityMutation
		}
		current.Name, current.ClientType, current.ExpiresAt = key.Name, key.ClientType, key.ExpiresAt
		current.UpdatedAt = changedAt
		current.APIKeyEncrypted = strings.HasPrefix(current.APIKey, utils.EncPrefix)
		if err := personalIdentityAudit(tx, current, userID, types.AuditActionUserMCPKeyUpdated); err != nil {
			return err
		}
		result = current
		return nil
	})
	return result, fixedPersonalIdentityError(err)
}

// RotateIdentityOnlyUserMCPAPIKey preserves issuance category and compares the
// server-owned snapshot under the same lock/transaction as mutation and audit.
func (r *tenantAPIKeyRepository) RotateIdentityOnlyUserMCPAPIKey(ctx context.Context, userID string, id uint64,
	expectedHash string, expectedUpdatedAt time.Time, newHash, tokenHint string,
	expiresAt *time.Time, secret string,
) (*types.TenantAPIKey, error) {
	if expectedUpdatedAt.IsZero() || (secret != "" && !strings.HasPrefix(secret, utils.EncPrefix)) {
		return nil, errPersonalIdentityMutation
	}
	var result *types.TenantAPIKey
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockPersonalIdentityOwner(tx, ctx, userID); err != nil {
			return err
		}
		current, err := lockPersonalIdentityKey(tx, userID, id)
		if err != nil || current.KeyHash != expectedHash || !current.UpdatedAt.Equal(expectedUpdatedAt) {
			return ErrTenantAPIKeyNotFound
		}
		changedAt := time.Now().UTC().Truncate(time.Microsecond)
		if err := tx.Model(&types.TenantAPIKey{}).Where("id=? AND key_hash=?", id, expectedHash).
			Updates(map[string]any{
				"key_hash": newHash, "token_hint": tokenHint,
				"api_key": secret, "expires_at": expiresAt, "updated_at": changedAt,
			}).Error; err != nil {
			return errPersonalIdentityMutation
		}
		current.KeyHash, current.TokenHint, current.APIKey, current.ExpiresAt = newHash, tokenHint, secret, expiresAt
		current.UpdatedAt = changedAt
		current.APIKeyEncrypted = secret != ""
		if err := personalIdentityAudit(tx, current, userID, types.AuditActionUserMCPKeyRotated); err != nil {
			return err
		}
		result = current
		return nil
	})
	return result, fixedPersonalIdentityError(err)
}

func (r *tenantAPIKeyRepository) personalIdentityCategory(ctx context.Context, userID string,
	id uint64,
) (bool, error) {
	current, err := r.personalIdentitySnapshot(ctx, userID, id)
	if err != nil {
		return false, err
	}
	return current.IdentityOnly, nil
}

func (r *tenantAPIKeyRepository) personalIdentitySnapshot(ctx context.Context, userID string,
	id uint64,
) (*types.TenantAPIKey, error) {
	var current types.TenantAPIKey
	err := r.db.WithContext(ctx).Session(&gorm.Session{SkipHooks: true}).
		Where("id=? AND owner_user_id=? AND scope_type=?", id, userID, types.APIKeyScopeUserMCP).First(&current).Error
	if err != nil {
		return nil, ErrTenantAPIKeyNotFound
	}
	return &current, nil
}
