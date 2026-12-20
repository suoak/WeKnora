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

func nativeEnabledContextIdentity(ctx context.Context, capture bool) (*nativeEnabledNamespaceContext, error) {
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
		len(u) > 256 || strings.TrimSpace(u) != u || IsSyntheticUserID(u) || p.ID != u || c.UserID != u ||
		c.TenantID == 0 || t != c.TenantID || !c.Role.IsValid() {
		return nil, ErrNativeWikiNamespaceN
	}
	if role := ctx.Value(TenantRoleContextKey); role != nil && role != c.Role {
		return nil, ErrNativeWikiNamespaceN
	}
	identity := &nativeEnabledNamespaceContext{principal: p, caller: c, execution: t}
	if raw := ctx.Value(TenantAPIKeyScopeContextKey); raw != nil {
		scope, ok := raw.(TenantAPIKeyScope)
		if !ok || scope.KeyID == 0 || scope.ScopeType != APIKeyScopeUserMCP || scope.FullAccess || len(scope.Name) > 256 || len(scope.Capabilities) > 4096 || len(scope.KnowledgeBaseIDs) > 4096 {
			return nil, ErrNativeWikiNamespaceN
		}
		for _, values := range []StringArray{scope.Capabilities, scope.KnowledgeBaseIDs} {
			for _, value := range values {
				if len(value) > 256 {
					return nil, ErrNativeWikiNamespaceN
				}
			}
		}
		retrieve := false
		for _, capability := range scope.Capabilities {
			if capability == string(APIKeyCapabilityRetrieve) {
				retrieve = true
			}
		}
		if !retrieve {
			return nil, ErrNativeWikiNamespaceN
		}
		copy := scope
		if capture {
			if scope.KnowledgeBaseIDs != nil {
				copy.KnowledgeBaseIDs = append(make(StringArray, 0, len(scope.KnowledgeBaseIDs)), scope.KnowledgeBaseIDs...)
			}
			if scope.Capabilities != nil {
				copy.Capabilities = append(make(StringArray, 0, len(scope.Capabilities)), scope.Capabilities...)
			}
		}
		identity.credential = &copy
	}
	return identity, nil
}

func (identity *nativeEnabledNamespaceContext) check(ctx context.Context) error {
	current, err := nativeEnabledContextIdentity(ctx, false)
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
	identity, err := nativeEnabledContextIdentity(ctx, false)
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
	identity, err := nativeEnabledContextIdentity(ctx, true)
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
		local: ctx.Value(localSourceContentReadContextKey), enabled: identity, d1: NativeWikiNamespaceD1PhaseFrame}
	return context.WithValue(ctx, nativeNContextKey{}, marker), nil
}

// Fixed private composition plumbing. Access nominally authenticates the exact
// service-owned implementation before invoking any of these methods.
type NativeEnabledDocumentComposition interface {
	ValidateNativeEnabledOriginal(*gorm.DB) error
	BuildNativeEnabledReads(*gorm.DB) (NativeEnabledReads, error)
	NativeEnabledOriginalReads() NativeEnabledReads
	AuthorizeNativeEnabledOriginalDocument(context.Context, string, string) (NativeEnabledOriginalGrant, error)
}

// NativeEnabledOriginalGrant is an opaque original-root read grant. Access
// compares its plain observation with the active frame receipt and may only
// register it through the original RetainForOutput path after full success.
type NativeEnabledOriginalGrant interface {
	PlainObservation() NativeEnabledDocumentObservation
	Revalidate(context.Context) error
}

type NativeEnabledKnowledgeRead interface {
	GetKnowledgeByIDOnly(context.Context, string) (*Knowledge, error)
}

type NativeEnabledDocumentRows interface {
	GetKnowledgeByIDOnly(context.Context, string) (*Knowledge, error)
	GetKnowledgeByID(context.Context, uint64, string) (*Knowledge, error)
}

// Closed persisted consumers used by the original enabled metadata graph.
// These names identify production bodies, never caller-supplied SQL.
type NativeEnabledStep uint8

const (
	NativeEnabledUserActive NativeEnabledStep = iota + 1
	NativeEnabledCredential
	NativeEnabledSnapshotAnchor
	NativeEnabledSpacePolicy
	NativeEnabledKBPolicy
	NativeEnabledSpaceVersion
	NativeEnabledKBVersion
	NativeEnabledKBVersionChildren
	NativeEnabledSnapshotDocuments
	NativeEnabledEpochCoverage
	NativeEnabledSnapshotPolicies
	NativeEnabledSnapshotDocumentRows
	NativeEnabledSnapshotEpochs
	NativeEnabledCanonicalChunks
	NativeEnabledSubjectGrant
	NativeEnabledKeyMode
	NativeEnabledKeyDynamic
	NativeEnabledKeyParent
	NativeEnabledKeyChildren
	NativeEnabledKeySharedChild
	NativeEnabledAccount
)

type NativeEnabledHeader struct {
	Count, MaxRowBytes, TotalBytes, Invalid uint64
}

type nativeEnabledStepPool interface {
	NativeEnabledStepBegin(*gorm.DB, NativeEnabledStep) error
	NativeEnabledStepHeaderDone(*gorm.DB, NativeEnabledStep, NativeEnabledHeader, error) error
	NativeEnabledStepMaterialBegin(*gorm.DB, NativeEnabledStep) error
	NativeEnabledStepMaterialDone(*gorm.DB, NativeEnabledStep, int64, error) error
}

func nativeEnabledStepOwner(db *gorm.DB) (nativeEnabledStepPool, bool, error) {
	if db == nil || db.Config == nil || db.Statement == nil || db.Statement.Context == nil {
		return nil, false, ErrNativeWikiNamespaceN
	}
	m, _ := db.Statement.Context.Value(nativeNContextKey{}).(*nativeNMarker)
	if m == nil || m.enabled == nil {
		if carrier, _ := db.Plugins[nativeNEnrollmentKey].(*nativeNCarrier); carrier != nil && carrier.marker != nil && carrier.marker.enabled != nil {
			return nil, true, ErrNativeWikiNamespaceN
		}
		return nil, false, nil
	}
	selection, err := selectNativeNamespaceProtocol(db)
	if err != nil {
		return nil, true, err
	}
	pool, ok := selection.n.(nativeEnabledStepPool)
	if !ok || selection.protocol != NativeWikiNamespaceProtocolN || !nativeNamespaceExactPool(db.Statement.ConnPool) || any(m.pool) != any(selection.n) {
		return nil, true, ErrNativeWikiNamespaceN
	}
	return pool, true, nil
}

func BeginNativeEnabledStep(db *gorm.DB, kind NativeEnabledStep) (bool, error) {
	pool, selected, err := nativeEnabledStepOwner(db)
	if err != nil || !selected {
		return selected, err
	}
	return true, pool.NativeEnabledStepBegin(db, kind)
}

func CompleteNativeEnabledStepHeader(db *gorm.DB, kind NativeEnabledStep, header NativeEnabledHeader, cause error) error {
	pool, selected, err := nativeEnabledStepOwner(db)
	if err != nil {
		return err
	}
	if !selected {
		return ErrNativeWikiNamespaceN
	}
	return pool.NativeEnabledStepHeaderDone(db, kind, header, cause)
}

func BeginNativeEnabledStepMaterial(db *gorm.DB, kind NativeEnabledStep) error {
	pool, selected, err := nativeEnabledStepOwner(db)
	if err != nil {
		return err
	}
	if !selected {
		return ErrNativeWikiNamespaceN
	}
	return pool.NativeEnabledStepMaterialBegin(db, kind)
}

func CompleteNativeEnabledStepMaterial(db *gorm.DB, kind NativeEnabledStep, rows int64, cause error) error {
	pool, selected, err := nativeEnabledStepOwner(db)
	if err != nil {
		return err
	}
	if !selected {
		return ErrNativeWikiNamespaceN
	}
	return pool.NativeEnabledStepMaterialDone(db, kind, rows, cause)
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

// NativeEnabledFreshCharge is a deny/charge-only runtime counter for the
// fresh original-root phase that runs after the enabled frame released. It
// grants nothing and is consulted only by the trusted bootstrap filter.
type NativeEnabledFreshCharge interface {
	NativeEnabledFreshAttempt(context.Context) error
}

type nativeEnabledFreshChargeKey struct{}

// WithNativeEnabledFreshCharge attaches the charge-only observer used by the
// fixed bootstrap filter for the fresh original-root phase. It never
// replaces the original scope, policy, credential or context identity.
func WithNativeEnabledFreshCharge(ctx context.Context, charge NativeEnabledFreshCharge) context.Context {
	return context.WithValue(ctx, nativeEnabledFreshChargeKey{}, charge)
}

func NativeEnabledFreshChargeOf(ctx context.Context) NativeEnabledFreshCharge {
	if ctx == nil {
		return nil
	}
	charge, _ := ctx.Value(nativeEnabledFreshChargeKey{}).(NativeEnabledFreshCharge)
	return charge
}

// NativeEnabledDocumentObservation is a plain copy of the values in one
// server-issued document read grant. It is evidence for consistency
// comparison between the active frame and a fresh original-root grant; it is
// never authority, a reusable grant or a receipt capability.
type NativeEnabledDocumentObservation struct {
	Public            bool
	User              string
	Key               uint64
	Tenant            uint64
	KB, Document      string
	Operation         DocumentOperation
	Caller            Caller
	CredentialContext *TenantAPIKeyScope
	Snapshot          *EnterpriseReadSnapshot
	Subject           *DocumentSubjectGrant
}

// Only the enabled metadata terminal is installed in this implementation.
// Plain identities are consistency inventory, never source authority.
type NativeEnabledReads struct {
	KnowledgeByID    NativeEnabledKnowledgeRead
	DocumentRows     NativeEnabledDocumentRows
	DocumentIdentity NativeEnabledDocumentIdentityRead
	Identity         NativeEnabledIdentitySet
	// OriginalReader is the freshly built fixed DocumentReader over the
	// bound factories; it is private construction plumbing used only for the
	// bounded fresh original-root reauthorization.
	OriginalReader any
}
