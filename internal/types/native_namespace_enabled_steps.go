package types

import (
	"context"
	"reflect"
	"strings"

	"gorm.io/gorm"
)

// The enabled context is a separate deny-only enrollment mode. In particular,
// admitting a persisted user Key here does not relax the ordinary N profile.
// The actual access owner and exact pool still have to authenticate every use.
type nativeEnabledNamespaceContext struct {
	principal  Principal
	caller     Caller
	execution  uint64
	credential *TenantAPIKeyScope
}

func nativeEnabledContextIdentity(ctx context.Context) (*nativeEnabledNamespaceContext, error) {
	if ctx == nil {
		return nil, ErrNativeWikiKBNilContext
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p, pok := ctx.Value(PrincipalContextKey).(Principal)
	c, cok := ctx.Value(CallerContextKey).(Caller)
	u, uok := ctx.Value(UserIDContextKey).(string)
	t, tok := ctx.Value(TenantIDContextKey).(uint64)
	if !pok || !cok || !uok || !tok || p.Type != PrincipalWebUser || u == "" ||
		strings.TrimSpace(u) != u || IsSyntheticUserID(u) || p.ID != u || c.UserID != u ||
		c.TenantID == 0 || t != c.TenantID || !c.Role.IsValid() {
		return nil, ErrNativeWikiNamespaceN
	}
	if role := ctx.Value(TenantRoleContextKey); role != nil && role != c.Role {
		return nil, ErrNativeWikiNamespaceN
	}
	identity := &nativeEnabledNamespaceContext{principal: p, caller: c, execution: t}
	if raw := ctx.Value(TenantAPIKeyScopeContextKey); raw != nil {
		scope, ok := raw.(TenantAPIKeyScope)
		if !ok || scope.KeyID == 0 || scope.ScopeType != APIKeyScopeUserMCP || scope.FullAccess || !scope.HasCapability(APIKeyCapabilityRetrieve) {
			return nil, ErrNativeWikiNamespaceN
		}
		copy := scope.Normalize()
		copy.KnowledgeBaseIDs = append(StringArray(nil), copy.KnowledgeBaseIDs...)
		copy.Capabilities = append(StringArray(nil), copy.Capabilities...)
		identity.credential = &copy
	}
	return identity, nil
}

func (identity *nativeEnabledNamespaceContext) check(ctx context.Context) error {
	current, err := nativeEnabledContextIdentity(ctx)
	if err != nil {
		return err
	}
	if identity == nil || !reflect.DeepEqual(identity, current) {
		return ErrNativeWikiNamespaceN
	}
	return nil
}

// Pure caller/context admission, before an enabled owner can acquire a Conn.
// Persisted document ownership is deliberately not inferred from its opaque ID.
func CheckNativeEnabledDocumentContext(ctx context.Context) error {
	identity, err := nativeEnabledContextIdentity(ctx)
	if err != nil {
		return err
	}
	if ctx.Value(nativeNContextKey{}) != nil || ctx.Value(KBGrantsContextKey) != nil || ctx.Value(SharedAgentGrantContextKey) != nil {
		return ErrNativeWikiNamespaceN
	}
	return nativeNRefuseEnrollmentCapabilities(ctx, identity)
}

// This marker supplies no source or policy authority. Only the existing exact
// native pool can attach it to a frame, and live enrollment checks retain the
// original principal, caller, credential, scope and observation identities.
func EnrollNativeEnabledDocumentContext(ctx context.Context, inventory *NativeWikiKBGuardInventory) (context.Context, error) {
	if inventory == nil {
		return nil, ErrNativeWikiNamespaceN
	}
	if err := CheckNativeEnabledDocumentContext(ctx); err != nil {
		return nil, err
	}
	identity, err := nativeEnabledContextIdentity(ctx)
	if err != nil {
		return nil, err
	}
	legacy, ok := ctx.Value(legacyReadScopeContextKey).(*legacyReadScope)
	if !ok || legacy == nil {
		return nil, ErrNativeWikiNamespaceN
	}
	marker := &nativeNMarker{inventory: inventory, execution: identity.execution,
		principal: identity.principal, caller: identity.caller, user: identity.principal.ID,
		role: ctx.Value(TenantRoleContextKey), workspace: ctx.Value(WebWorkspaceAccessContextKey),
		scope: ctx.Value(WebKnowledgeAccessContextKey), legacy: legacy,
		local: ctx.Value(localSourceContentReadContextKey), enabled: identity}
	return context.WithValue(ctx, nativeNContextKey{}, marker), nil
}

// Fixed private composition plumbing. Access nominally authenticates the exact
// service-owned implementation before invoking any of these methods.
type NativeEnabledDocumentComposition interface {
	ValidateNativeEnabledOriginal(*gorm.DB) error
	BuildNativeEnabledReads(*gorm.DB) (NativeEnabledReads, error)
	NativeEnabledOriginalReads() NativeEnabledReads
}

type NativeEnabledKnowledgeRead interface {
	GetKnowledgeByIDOnly(context.Context, string) (*Knowledge, error)
}

// Plain persisted identity, never permission or a source receipt. Count zero
// leaves ordinary missing-row mapping to the actual document consumer.
type NativeEnabledDocumentIdentity struct {
	Count  uint64
	Tenant uint64
	KB     string
}

type NativeEnabledDocumentIdentityRead interface {
	ReadNativeEnabledDocumentIdentity(context.Context, string) (NativeEnabledDocumentIdentity, error)
}

type NativeEnabledIdentitySet struct {
	Original [12]any
	Active   [12]any
}

// Only the enabled metadata terminal is installed in this implementation.
// Plain identities are consistency inventory, never source authority.
type NativeEnabledReads struct {
	KnowledgeByID    NativeEnabledKnowledgeRead
	DocumentIdentity NativeEnabledDocumentIdentityRead
	Identity         NativeEnabledIdentitySet
}
