package types

import "errors"

// ErrPersonalIdentityUnsupported identifies the PostgreSQL-only issuance boundary.
var ErrPersonalIdentityUnsupported = errors.New("BUSINESS_DATA_UNSUPPORTED")

// ErrPersonalIdentityUnavailable keeps audit/storage failures free of driver details.
var ErrPersonalIdentityUnavailable = errors.New("personal identity credential operation unavailable")

// ValidatePersonalIdentityKey validates the fixed empty authorization shape.
// It never infers issuance category from empty scopes or capabilities.
func (k *TenantAPIKey) ValidatePersonalIdentityKey() error {
	if k == nil || !k.IdentityOnly || k.ScopeType != APIKeyScopeUserMCP ||
		k.OwnerUserID == nil || *k.OwnerUserID == "" || k.TenantID != nil || k.FullAccess ||
		k.PersonalScopeMode != "fixed" || len(k.Capabilities) != 0 ||
		len(k.KnowledgeBaseIDs) != 0 || len(k.TenantScopes) != 0 {
		return errors.New("identity-only MCP key cannot carry knowledge authorization")
	}
	return nil
}
