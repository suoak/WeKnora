package types

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"reflect"
	"strings"

	"gorm.io/gorm"
)

var ErrNativeWikiNamespaceN = errors.New("native default namespace protocol refused")

const nativeNEnrollmentKey = "knowhub.native_wiki_default_namespace"

type (
	nativeNContextKey struct{}
	nativeNMarker     struct {
		inventory        *NativeWikiKBGuardInventory
		execution        uint64
		principal        Principal
		caller           Caller
		user             string
		role             any
		workspace, scope any
		legacy           *legacyReadScope
		local            any
		pool             nativeNamespaceNLifecyclePool
		enabled          *nativeEnabledNamespaceContext
		d1               NativeWikiNamespaceD1Phase
		d1Released       *NativeDefaultLegacyObservationBinding
		d1ReleasedData   *nativeDefaultLegacyData
		d1Origin         *nativeNMarker
	}
)
type nativeNCarrier struct{ marker *nativeNMarker }

func (*nativeNCarrier) Name() string              { return nativeNEnrollmentKey }
func (*nativeNCarrier) Initialize(*gorm.DB) error { return ErrNativeWikiNamespaceN }

// These finite identifiers describe fixed production call sites, never SQL,
// arbitrary callbacks, a document grant or source authorization.
type NativeWikiNamespaceNSQL uint8

const (
	NativeWikiNamespaceNOwnerSQL NativeWikiNamespaceNSQL = iota + 1
	NativeWikiNamespaceNEvaluationSQL
	NativeWikiNamespaceNAssetSQL
	NativeWikiNamespaceNRevocationSQL
	NativeWikiNamespaceNClassificationSQL
	NativeWikiNamespaceNHandoffSQL
	NativeWikiNamespaceNLocalSQL
	NativeWikiNamespaceNTenantSQL
	NativeWikiNamespaceNDeniedSQL
)

type NativeWikiNamespaceNBusiness uint8

const (
	NativeWikiNamespaceNSourceBusiness NativeWikiNamespaceNBusiness = iota + 1
	NativeWikiNamespaceNPrivateBusiness
	NativeWikiNamespaceNOwnerBusiness
	NativeWikiNamespaceNEvaluationBusiness
	NativeWikiNamespaceNAssetBusiness
	NativeWikiNamespaceNRevocationBusiness
	NativeWikiNamespaceNHandoffBusiness
	NativeWikiNamespaceNClassificationBusiness
	NativeWikiNamespaceNLocalBusiness
	NativeWikiNamespaceNTenantBusiness
	NativeWikiNamespaceNDeniedBusiness
)

type NativeWikiNamespaceNObservation uint8

const (
	NativeWikiNamespaceNKBRecord NativeWikiNamespaceNObservation = iota + 1
	NativeWikiNamespaceNPrivateRecord
	NativeWikiNamespaceNDocumentRecord
	NativeWikiNamespaceNHandoffRecord
	NativeWikiNamespaceNAssetRecord
	NativeWikiNamespaceNExclusionRecord
	NativeWikiNamespaceNWebRecord
	NativeWikiNamespaceNWikiRecord
)

type (
	NativeWikiNamespaceNBinding struct {
		ID, KB, Owner                       string
		Source, Attempt, Manifest, FileHash string
		Tenant                              uint64
		Version                             int64
	}
	nativeNamespaceNLifecyclePool interface {
		NativeWikiNamespaceNHandoffVerified(*gorm.DB, NativeWikiNamespaceNBinding) error
		NativeWikiNamespaceNSourceClassified(*gorm.DB, string, bool, bool, bool) error
		NativeWikiNamespaceNManagedTenant(*gorm.DB, string, uint64) error
		NativeWikiNamespaceNPrivateOwner(*gorm.DB, string, string) error
		NativeWikiNamespaceNKBOwnerStamped(*gorm.DB, *KnowledgeBase) error
		NativeWikiNamespaceNHookEnter(*gorm.DB, string, string, any) error
		NativeWikiNamespaceNHookExit(*gorm.DB, string, string, any, error) error
		NativeWikiNamespaceNReadBegin(*gorm.DB, string, NativeWikiNamespaceNSQL) error
		NativeWikiNamespaceNConsumerDone(*gorm.DB, string, NativeWikiNamespaceNSQL, error) error
		NativeWikiNamespaceNBusinessBegin(*gorm.DB, string, string, NativeWikiNamespaceNBusiness) error
		NativeWikiNamespaceNBusinessEnd(*gorm.DB, string, string, NativeWikiNamespaceNBusiness, error) error
		NativeWikiNamespaceNObservationBegin(context.Context, NativeWikiNamespaceNObservation, NativeWikiNamespaceNBinding) (NativeWikiNamespaceNBinding, error)
		NativeWikiNamespaceNObservationDone(context.Context, NativeWikiNamespaceNObservation, NativeWikiNamespaceNBinding) error
		NativeWikiNamespaceD1HeaderBegin(*gorm.DB, NativeWikiNamespaceD1Kind) error
		NativeWikiNamespaceD1HeaderDone(*gorm.DB, NativeWikiNamespaceD1Header, error) (NativeWikiNamespaceD1Predicate, error)
		NativeWikiNamespaceD1MaterialBegin(*gorm.DB, NativeWikiNamespaceD1Predicate) error
		NativeWikiNamespaceD1MaterialDone(*gorm.DB, NativeWikiNamespaceD1Kind, error) error
		NativeWikiNamespaceD1ReleasedBegin(*gorm.DB, NativeWikiNamespaceD1Released, string, string) (bool, error)
		NativeWikiNamespaceD1ReleasedDone(*gorm.DB, NativeWikiNamespaceD1Released, error) error
	}
)

// The N profile preserves actual Web scope/local/legacy identity. This is
// deny-only plumbing; access separately validates the exact native objects.
func CheckNativeWikiNamespaceNPlainContext(ctx context.Context) error {
	if ctx == nil {
		return ErrNativeWikiKBNilContext
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := nativeNRefuseCapabilities(ctx); err != nil {
		return err
	}
	if ctx.Value(nativeNContextKey{}) != nil {
		return ErrNativeWikiNamespaceN
	}

	p, pok := ctx.Value(PrincipalContextKey).(Principal)
	c, cok := ctx.Value(CallerContextKey).(Caller)
	u, uok := ctx.Value(UserIDContextKey).(string)
	t, tok := ctx.Value(TenantIDContextKey).(uint64)
	if !pok || !cok || !uok || !tok || p.Type != PrincipalWebUser || u == "" || strings.TrimSpace(u) != u || IsSyntheticUserID(u) || p.ID != u || c.UserID != u || c.TenantID == 0 || t == 0 || !c.Role.IsValid() {
		return ErrNativeWikiNamespaceN
	}
	if r := ctx.Value(TenantRoleContextKey); r != nil && r != c.Role {
		return ErrNativeWikiNamespaceN
	}
	if ctx.Value(WebWorkspaceAccessContextKey) == nil || ctx.Value(WebKnowledgeAccessContextKey) == nil {
		return ErrNativeWikiNamespaceN
	}
	if legacy, ok := ctx.Value(legacyReadScopeContextKey).(*legacyReadScope); !ok || legacy == nil {
		return ErrNativeWikiNamespaceN
	}
	if local := ctx.Value(localSourceContentReadContextKey); local != nil {
		if _, ok := local.(bool); !ok {
			return ErrNativeWikiNamespaceN
		}
	}
	return nil
}

func EnrollNativeWikiNamespaceNContext(ctx context.Context, i *NativeWikiKBGuardInventory) (context.Context, error) {
	if i == nil {
		return nil, ErrNativeWikiNamespaceN
	}
	if err := CheckNativeWikiNamespaceNPlainContext(ctx); err != nil {
		return nil, err
	}
	p, _ := ctx.Value(PrincipalContextKey).(Principal)
	c, _ := ctx.Value(CallerContextKey).(Caller)
	u, _ := ctx.Value(UserIDContextKey).(string)
	legacy, _ := ctx.Value(legacyReadScopeContextKey).(*legacyReadScope)
	execution, _ := ctx.Value(TenantIDContextKey).(uint64)
	m := &nativeNMarker{execution: execution, inventory: i, principal: p, caller: c, user: u, role: ctx.Value(TenantRoleContextKey), workspace: ctx.Value(WebWorkspaceAccessContextKey), scope: ctx.Value(WebKnowledgeAccessContextKey), legacy: legacy, local: ctx.Value(localSourceContentReadContextKey)}
	return context.WithValue(ctx, nativeNContextKey{}, m), nil
}

func CheckNativeWikiNamespaceNEnrollment(db *gorm.DB, i *NativeWikiKBGuardInventory) error {
	if db == nil || db.Config == nil || db.Statement == nil || db.Statement.Context == nil || i == nil {
		return ErrNativeWikiNamespaceN
	}
	ctx := db.Statement.Context
	m, ok := ctx.Value(nativeNContextKey{}).(*nativeNMarker)
	c, cok := db.Plugins[nativeNEnrollmentKey].(*nativeNCarrier)
	if !ok || m == nil || m.inventory != i || !cok || c == nil || (c.marker != m && (m.d1Released == nil || m.d1Origin != c.marker || m.d1 != NativeWikiNamespaceD1PhasePrefix && m.d1 != NativeWikiNamespaceD1PhaseFresh) && !nativeEnabledReleasedMarkerOK(ctx, m, c.marker)) || m.pool == nil {
		return ErrNativeWikiNamespaceN
	}
	if err := nativeNRefuseEnrollmentCapabilities(ctx, m.enabled); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if ctx.Value(TenantIDContextKey) != m.execution || ctx.Value(PrincipalContextKey) != m.principal || ctx.Value(CallerContextKey) != m.caller || ctx.Value(UserIDContextKey) != m.user || ctx.Value(TenantRoleContextKey) != m.role || ctx.Value(WebWorkspaceAccessContextKey) != m.workspace || ctx.Value(WebKnowledgeAccessContextKey) != m.scope || ctx.Value(legacyReadScopeContextKey) != m.legacy || ctx.Value(localSourceContentReadContextKey) != m.local {
		return ErrNativeWikiNamespaceN
	}
	if m.enabled != nil {
		if err := m.enabled.check(ctx); err != nil {
			return err
		}
		// An ordinary N pool cannot opt into enabled semantics merely because
		// a context marker is present. The exact owner must bind its mode too.
		owner, ok := m.pool.(interface{ NativeEnabledDocumentEnrollment(*gorm.DB) error })
		if !ok {
			return ErrNativeWikiNamespaceN
		}
		if err := owner.NativeEnabledDocumentEnrollment(db); err != nil {
			return err
		}
	}
	m.legacy.mu.Lock()
	conflicted := m.legacy.assetConflict || m.legacy.excluded
	m.legacy.mu.Unlock()
	if conflicted {
		return ErrAssetTaskSuperseded
	}
	if db.Error != nil {
		return db.Error
	}
	if db.PrepareStmt || db.DryRun || db.QueryFields || db.Statement.SkipHooks || len(db.Plugins) != 4 || db.Plugins[privateKBGuard] != i.private || db.Plugins[legacyReadGuardSetting] != i.legacy || db.Plugins[assetLifecyclePluginName] != i.asset || db.Callback() != i.callbacks {
		return ErrNativeWikiNamespaceN
	}
	codes := nativeKBCallbackCodes(db)
	if !reflect.DeepEqual(codes, i.codes) {
		return ErrNativeWikiNamespaceN
	}
	return nil
}

func AttachNativeWikiNamespaceNFrame(db *gorm.DB, i *NativeWikiKBGuardInventory) (*gorm.DB, error) {
	if db == nil || db.Statement == nil || db.Statement.Context == nil {
		return nil, ErrNativeWikiNamespaceN
	}
	if err := i.Check(db, false); err != nil {
		return nil, err
	}
	m, ok := db.Statement.Context.Value(nativeNContextKey{}).(*nativeNMarker)
	if !ok || m == nil || m.inventory != i || m.pool != nil {
		return nil, ErrNativeWikiNamespaceN
	}
	pool, ok := db.Statement.ConnPool.(nativeNamespaceNLifecyclePool)
	if !ok || !nativeNamespaceExactPool(db.Statement.ConnPool) || db.ConnPool != db.Statement.ConnPool {
		return nil, ErrNativeWikiNamespaceN
	}
	m.pool = pool
	m.legacy.mu.Lock()
	m.legacy.nativeObserver = m
	m.legacy.mu.Unlock()
	cloned := db.Session(&gorm.Session{Initialized: true})
	plugins := make(map[string]gorm.Plugin, len(db.Plugins)+1)
	for key, value := range db.Plugins {
		plugins[key] = value
	}
	plugins[nativeNEnrollmentKey] = &nativeNCarrier{m}
	cloned.Config.Plugins = plugins
	return cloned, nil
}

func beginNativeNBusiness(db *gorm.DB, id, kb string, kind NativeWikiNamespaceNBusiness) (bool, error) {
	s, err := selectNativeNamespaceProtocol(db)
	if err != nil {
		return false, err
	}
	if s.protocol != NativeWikiNamespaceProtocolN {
		return false, nil
	}
	return true, s.n.NativeWikiNamespaceNBusinessBegin(db, id, kb, kind)
}

func finishNativeNBusiness(db *gorm.DB, id, kb string, kind NativeWikiNamespaceNBusiness, result *error) {
	value := recover()
	s, err := selectNativeNamespaceProtocol(db)
	if value != nil {
		err = errors.Join(err, ErrNativeWikiNamespaceN)
	}
	if s.n != nil {
		err = errors.Join(err, s.n.NativeWikiNamespaceNBusinessEnd(db, id, kb, kind, errors.Join(*result, err)))
	}
	*result = errors.Join(*result, err)
	if value != nil {
		panic(value)
	}
}

func beginNativeNRead(db *gorm.DB, kb string, kind NativeWikiNamespaceNSQL) error {
	s, err := selectNativeNamespaceProtocol(db)
	if err != nil || s.protocol != NativeWikiNamespaceProtocolN {
		return err
	}
	return s.n.NativeWikiNamespaceNReadBegin(db, kb, kind)
}

func endNativeNRead(db *gorm.DB, kb string, kind NativeWikiNamespaceNSQL, cause error) error {
	s, err := selectNativeNamespaceProtocol(db)
	if err != nil {
		return errors.Join(cause, err)
	}
	if s.protocol != NativeWikiNamespaceProtocolN {
		return cause
	}
	return errors.Join(cause, s.n.NativeWikiNamespaceNConsumerDone(db, kb, kind, cause))
}

func beginNativeNObservation(ctx context.Context, kind NativeWikiNamespaceNObservation, b NativeWikiNamespaceNBinding) (bool, NativeWikiNamespaceNBinding, error) {
	if ctx == nil {
		return false, b, nil
	}
	raw := ctx.Value(nativeNContextKey{})
	m, ok := raw.(*nativeNMarker)
	if raw == nil {
		if scope, present := ctx.Value(legacyReadScopeContextKey).(*legacyReadScope); present && scope != nil {
			scope.mu.Lock()
			m = scope.nativeObserver
			scope.mu.Unlock()
			if m != nil {
				_, err := m.pool.NativeWikiNamespaceNObservationBegin(ctx, kind, b)
				return true, b, err
			}
		}
		return false, b, nil
	}
	if !ok || m == nil || m.pool == nil {
		return true, b, ErrNativeWikiNamespaceN
	}
	binding, err := m.pool.NativeWikiNamespaceNObservationBegin(ctx, kind, b)
	return true, binding, err
}

func finishNativeNObservation(ctx context.Context, kind NativeWikiNamespaceNObservation, b NativeWikiNamespaceNBinding) {
	value := recover()
	m, _ := ctx.Value(nativeNContextKey{}).(*nativeNMarker)
	if scope, ok := ctx.Value(legacyReadScopeContextKey).(*legacyReadScope); ok && scope != nil && m != nil {
		scope.mu.Lock()
		key := nativeDefaultLegacyBindingKey{kind, b.ID, b.KB}
		if scope.nativeBindings == nil {
			scope.nativeBindings = map[nativeDefaultLegacyBindingKey]NativeWikiNamespaceNBinding{}
		}
		if old, exists := scope.nativeBindings[key]; exists && old != b {
			scope.assetConflict = true
			scope.nativeFailureLocked()
		} else if !exists {
			scope.nativeBindings[key] = b
			scope.nativeMutationLocked()
		}
		scope.mu.Unlock()
	}
	if m != nil && m.pool != nil {
		_ = m.pool.NativeWikiNamespaceNObservationDone(ctx, kind, b)
	}
	if value != nil {
		panic(value)
	}
}

func finishNativeNPrivateOwner(db *gorm.DB, kb string, owner *string, result *error) {
	selected, err := selectNativeNamespaceProtocol(db)
	if selected.n != nil {
		err = errors.Join(err, selected.n.NativeWikiNamespaceNPrivateOwner(db, kb, *owner))
	}
	*result = errors.Join(*result, err)
}

func nativeNKBOwnerStamped(db *gorm.DB, k *KnowledgeBase) error {
	selected, err := selectNativeNamespaceProtocol(db)
	if err != nil {
		return err
	}
	if selected.n != nil {
		return selected.n.NativeWikiNamespaceNKBOwnerStamped(db, k)
	}
	return nil
}

func nativeNSourceClassified(db *gorm.DB, kb string, personal, exact, managed bool) error {
	selected, err := selectNativeNamespaceProtocol(db)
	if err != nil {
		return err
	}
	if selected.n != nil {
		return selected.n.NativeWikiNamespaceNSourceClassified(db, kb, personal, exact, managed)
	}
	return nil
}

func nativeNManagedTenant(db *gorm.DB, kb string, tenant uint64) error {
	selected, err := selectNativeNamespaceProtocol(db)
	if err != nil {
		return err
	}
	if selected.n != nil {
		return selected.n.NativeWikiNamespaceNManagedTenant(db, kb, tenant)
	}
	return nil
}

// Post-Scan unkeyed consistency only. This does not bound hydration, establish
// source authority, authenticate publication, or authorize any material read.
func NativeWikiNamespaceDocumentStamp(k *Knowledge) string {
	if k == nil {
		return ""
	}
	h := sha256.New()
	var size [8]byte
	for _, part := range [][]byte{[]byte(k.Channel), []byte(k.FileHash), k.Metadata} {
		binary.BigEndian.PutUint64(size[:], uint64(len(part)))
		_, _ = h.Write(size[:])
		_, _ = h.Write(part)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func nativeNHandoffVerified(db *gorm.DB, binding NativeWikiNamespaceNBinding) error {
	selected, err := selectNativeNamespaceProtocol(db)
	if err != nil {
		return err
	}
	if selected.n != nil {
		return selected.n.NativeWikiNamespaceNHandoffVerified(db, binding)
	}
	return nil
}

func nativeNRefuseCapabilities(ctx context.Context) error {
	return nativeNRefuseEnrollmentCapabilities(ctx, nil)
}

func nativeNRefuseEnrollmentCapabilities(ctx context.Context, enabled *nativeEnabledNamespaceContext) error {
	for _, key := range []any{ordinaryTaskReadKey{}, kbDeletionMetadataKey{}, evaluationCorpusScopeKey{}, legacyWikiCleanupKey{}, legacyKBAdminMetadataKey{}, exactDocumentScopeKey{}, exactPublishedScopeKey{}, wikiVerifiedReadKey{}, privateKBOwnerFactKey{}, syncExecutionContextKey{}, knowledgeBaseCatalogKey{}, wikiNativeOperationKey{}, wikiNativeExecutionKey{}, wikiMetadataSnapshotKey{}, wikiMetadataProbeKey{}, wikiMetadataSelectedKey{}, wikiMetadataStagingKey{}, wikiMetadataVerifiedPhaseKey{}, wikiMetadataOutputKey{}, TenantAPIKeyScopeContextKey, SystemAdminContextKey, privateKBCreationKey{}, knowledgeProcessingMetadataKey{}, knowledgeDeletionMetadataKey{}, nativeKBContextKey{}} {
		if key == TenantAPIKeyScopeContextKey && enabled != nil {
			continue
		}
		if ctx.Value(key) != nil {
			return ErrNativeWikiNamespaceN
		}
	}
	return nil
}
