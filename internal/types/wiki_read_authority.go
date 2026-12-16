package types

import (
	"context"
	"reflect"
)

// Restrictive identity records, never permission grants. No method installs
// these values into the application's actual authorization context.
type WikiReadKBGrantIdentity struct {
	Caller     Caller
	KB         string
	Tenant     uint64
	Permission OrgMemberRole
	Task       bool
}

type WikiReadSharedScopeIdentity struct {
	Tenant               uint64
	All                  bool
	IDsNil, SelectionNil bool
	IDs                  []string
}

type WikiReadGrantIdentity struct {
	KBPresent, KBNil bool
	KB               []WikiReadKBGrantIdentity
	AgentPresent     bool
	AgentCaller      Caller
	AgentScope       WikiReadSharedScopeIdentity
}

type WikiReadGrantIdentityReader func(context.Context) (WikiReadGrantIdentity, error)

// WikiReadIdentity exposes private scope fields only as copied identity data.
// It preserves owner tenant and nil/empty/order distinctions, verifies map
// consistency, and never normalizes a malformed scope into a valid one.
func (s SharedAgentKBScope) WikiReadIdentity() (WikiReadSharedScopeIdentity, error) {
	if len(s.ids) > 4096 || len(s.selected) > 4096 || s.all && (s.ids != nil || s.selected != nil) ||
		!s.all && len(s.ids) != len(s.selected) || s.tenantID == 0 && (s.all || len(s.ids) != 0) {
		return WikiReadSharedScopeIdentity{}, ErrAssetNotVisible
	}
	seen := make(map[string]bool, len(s.ids))
	for _, id := range s.ids {
		if id == "" || len(id) > 36 || seen[id] {
			return WikiReadSharedScopeIdentity{}, ErrAssetNotVisible
		}
		if _, present := s.selected[id]; !present {
			return WikiReadSharedScopeIdentity{}, ErrAssetNotVisible
		}
		seen[id] = true
	}
	return WikiReadSharedScopeIdentity{
		Tenant: s.tenantID, All: s.all, IDsNil: s.ids == nil,
		SelectionNil: s.selected == nil, IDs: append([]string(nil), s.ids...),
	}, nil
}

func (a WikiReadGrantIdentity) Equal(b WikiReadGrantIdentity) bool {
	// Only the fixed value-only structs above: never opaque policy/cache state.
	return reflect.DeepEqual(a, b)
}

func wikiReadAuthorityKeys() []any {
	return []any{
		CallerContextKey, TenantIDContextKey, UserIDContextKey, PrincipalContextKey,
		WebWorkspaceAccessContextKey, WebKnowledgeAccessContextKey, legacyReadScopeContextKey,
		localSourceContentReadContextKey,
		syncExecutionContextKey{},
		legacyWikiCleanupKey{},
		evaluationCorpusScopeKey{},
		TenantRoleContextKey, SystemAdminContextKey,
		exactDocumentScopeKey{},
		ordinaryTaskReadKey{},
	}
}

// WikiReadAuthoritySnapshot is exact identity only. The reader is the fixed
// access-package exporter supplied by server composition, not a public field.
// Re-derive actual current grants on every Match; never trust a stale string.
type WikiReadAuthoritySnapshot struct {
	caller     Caller
	values     []any
	keyPresent bool
	key        TenantAPIKeyScope
	grants     WikiReadGrantIdentity
	readGrants WikiReadGrantIdentityReader
	valid      bool
}

func wikiReadRawAPIKey(ctx context.Context) (TenantAPIKeyScope, bool, error) {
	raw := ctx.Value(TenantAPIKeyScopeContextKey)
	if raw == nil {
		return TenantAPIKeyScope{}, false, nil
	}
	scope, ok := raw.(TenantAPIKeyScope)
	if !ok || len(scope.KnowledgeBaseIDs) > 4096 || len(scope.Capabilities) > 4096 {
		return TenantAPIKeyScope{}, false, ErrAssetNotVisible
	}
	// Copy only plain value arrays; preserve nil, order and malformed spellings.
	if scope.KnowledgeBaseIDs != nil {
		scope.KnowledgeBaseIDs = append(StringArray{}, scope.KnowledgeBaseIDs...)
	}
	if scope.Capabilities != nil {
		scope.Capabilities = append(StringArray{}, scope.Capabilities...)
	}
	return scope, true, nil
}

func CaptureWikiReadAuthority(ctx context.Context, reader WikiReadGrantIdentityReader) (WikiReadAuthoritySnapshot, error) {
	if ctx == nil {
		return WikiReadAuthoritySnapshot{}, ErrAssetNotVisible
	}
	if err := ctx.Err(); err != nil {
		return WikiReadAuthoritySnapshot{}, err
	}
	s := WikiReadAuthoritySnapshot{caller: CallerFromContext(ctx), readGrants: reader}
	for _, key := range wikiReadAuthorityKeys() {
		value := ctx.Value(key)
		if value != nil && !reflect.TypeOf(value).Comparable() {
			return WikiReadAuthoritySnapshot{}, ErrAssetNotVisible
		}
		s.values = append(s.values, value)
	}
	var err error
	s.key, s.keyPresent, err = wikiReadRawAPIKey(ctx)
	if err != nil {
		return WikiReadAuthoritySnapshot{}, err
	}
	if reader == nil {
		if ctx.Value(KBGrantsContextKey) != nil || ctx.Value(SharedAgentGrantContextKey) != nil {
			return WikiReadAuthoritySnapshot{}, ErrAssetNotVisible
		}
	} else if s.grants, err = reader(ctx); err != nil {
		return WikiReadAuthoritySnapshot{}, err
	}
	s.valid = true
	return s, nil
}

func (s WikiReadAuthoritySnapshot) Matches(ctx context.Context) bool {
	if !s.valid || ctx == nil || s.caller != CallerFromContext(ctx) {
		return false
	}
	current, err := CaptureWikiReadAuthority(ctx, s.readGrants)
	if err != nil || !s.grants.Equal(current.grants) || s.keyPresent != current.keyPresent || !reflect.DeepEqual(s.key, current.key) {
		return false
	}
	for i, value := range s.values {
		if value != current.values[i] { // comparable scalars/structs or exact opaque pointers
			return false
		}
	}
	return true
}
