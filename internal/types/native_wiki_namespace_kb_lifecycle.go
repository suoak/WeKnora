package types

import (
	"context"
	"errors"
	"reflect"
	"strings"

	"gorm.io/gorm"
)

var (
	ErrNativeWikiKBLifecycle  = errors.New("native wiki KB lifecycle unsupported")
	ErrNativeWikiKBNilContext = errors.New("native wiki KB lifecycle nil context")
)

type NativeWikiKBReadStep uint8

const (
	NativeWikiKBPrivateOwner NativeWikiKBReadStep = iota + 1
	NativeWikiKBEvaluation
	NativeWikiKBManaged
	NativeWikiKBTenant
	NativeWikiKBDenied
)

const nativeKBEnrollmentKey = "knowhub.native_wiki_kb_lifecycle"

type (
	nativeKBContextKey struct{}
	nativeKBMarker     struct {
		inventory *NativeWikiKBGuardInventory
		principal Principal
		caller    Caller
		user      string
		role      any
	}
)
type nativeKBCarrier struct{ marker *nativeKBMarker }

func (*nativeKBCarrier) Name() string              { return nativeKBEnrollmentKey }
func (*nativeKBCarrier) Initialize(*gorm.DB) error { return ErrNativeWikiKBLifecycle }

// Pure immutable inventory, not authority. Callback PCs detect drift only;
// trusted immutable normal bootstrap remains a prerequisite, not a sandbox.
type NativeWikiKBGuardInventory struct {
	config    *gorm.Config
	private   privateKBPlugin
	legacy    *legacyReadGuardPlugin
	asset     assetLifecyclePlugin
	callbacks any
	codes     []uintptr
}

func nativeKBCallbackCodes(db *gorm.DB) []uintptr {
	var result []uintptr
	for _, name := range []string{privateKBGuard, legacyReadGuardSetting, assetLifecyclePluginName, "gorm:query", "gorm:after_query", "gorm:row"} {
		for _, fn := range []func(*gorm.DB){db.Callback().Query().Get(name), db.Callback().Row().Get(name)} {
			var pc uintptr
			if fn != nil {
				pc = reflect.ValueOf(fn).Pointer()
			}
			result = append(result, pc)
		}
	}
	return result
}

func CaptureNativeWikiKBGuardInventory(db *gorm.DB) (*NativeWikiKBGuardInventory, error) {
	if db == nil || db.Config == nil || db.Statement == nil || len(db.Plugins) != 3 {
		return nil, ErrNativeWikiKBLifecycle
	}
	p, ok := db.Plugins[privateKBGuard].(privateKBPlugin)
	l, lok := db.Plugins[legacyReadGuardSetting].(*legacyReadGuardPlugin)
	a, aok := db.Plugins[assetLifecyclePluginName].(assetLifecyclePlugin)
	if !ok || !p.private || !p.evaluation.typed || !p.evaluation.history || !lok || l == nil || !aok || !l.wikiNativeCallbackCodeReady(db) {
		return nil, ErrNativeWikiKBLifecycle
	}
	for _, name := range []string{privateKBGuard, assetLifecyclePluginName} {
		if db.Callback().Query().Get(name) == nil || db.Callback().Row().Get(name) == nil {
			return nil, ErrNativeWikiKBLifecycle
		}
	}
	return &NativeWikiKBGuardInventory{config: db.Config, private: p, legacy: l, asset: a, callbacks: db.Callback(), codes: nativeKBCallbackCodes(db)}, nil
}

func (i *NativeWikiKBGuardInventory) Check(db *gorm.DB, original bool) error {
	if i == nil || db == nil || db.Config == nil || db.Statement == nil || db.Statement.Context == nil {
		return ErrNativeWikiKBLifecycle
	}
	if err := db.Statement.Context.Err(); err != nil {
		return err
	}
	if db.Error != nil {
		return db.Error
	}
	if original && db.Config != i.config {
		return ErrNativeWikiKBLifecycle
	}
	want := 3
	if _, present := db.Plugins[nativeKBEnrollmentKey]; present {
		want++
	}
	if len(db.Plugins) != want || db.Plugins[privateKBGuard] != i.private || db.Plugins[legacyReadGuardSetting] != i.legacy || db.Plugins[assetLifecyclePluginName] != i.asset || db.Callback() != i.callbacks {
		return ErrNativeWikiKBLifecycle
	}
	if db.PrepareStmt || db.DryRun || db.QueryFields || db.Statement.SkipHooks {
		return ErrNativeWikiKBLifecycle
	}
	codes := nativeKBCallbackCodes(db)
	for n, code := range i.codes {
		if codes[n] != code {
			return ErrNativeWikiKBLifecycle
		}
	}
	if original && want != 3 {
		return ErrNativeWikiKBLifecycle
	}
	return nil
}

func nativeKBPlainIdentity(ctx context.Context) (Principal, Caller, string, any, error) {
	if ctx == nil {
		return Principal{}, Caller{}, "", nil, ErrNativeWikiKBNilContext
	}
	if err := ctx.Err(); err != nil {
		return Principal{}, Caller{}, "", nil, err
	}
	for _, key := range []any{ordinaryTaskReadKey{}, kbDeletionMetadataKey{}, evaluationCorpusScopeKey{}, legacyWikiCleanupKey{}, legacyKBAdminMetadataKey{}, localSourceContentReadContextKey, exactDocumentScopeKey{}, exactPublishedScopeKey{}, wikiVerifiedReadKey{}, privateKBOwnerFactKey{}, syncExecutionContextKey{}, knowledgeBaseCatalogKey{}, wikiNativeOperationKey{}, wikiNativeExecutionKey{}, wikiMetadataSnapshotKey{}, wikiMetadataProbeKey{}, wikiMetadataSelectedKey{}, wikiMetadataStagingKey{}, wikiMetadataVerifiedPhaseKey{}, wikiMetadataOutputKey{}, legacyReadScopeContextKey, TenantAPIKeyScopeContextKey, SystemAdminContextKey, WebWorkspaceAccessContextKey, WebKnowledgeAccessContextKey, KBGrantsContextKey, SharedAgentGrantContextKey, privateKBCreationKey{}, knowledgeProcessingMetadataKey{}, knowledgeDeletionMetadataKey{}} {
		if ctx.Value(key) != nil {
			return Principal{}, Caller{}, "", nil, ErrNativeWikiKBLifecycle
		}
	}
	p, pok := ctx.Value(PrincipalContextKey).(Principal)
	c, cok := ctx.Value(CallerContextKey).(Caller)
	u, uok := ctx.Value(UserIDContextKey).(string)
	t, tok := ctx.Value(TenantIDContextKey).(uint64)
	r := ctx.Value(TenantRoleContextKey)
	if !pok || !cok || !uok || !tok || p.Type != PrincipalWebUser || u == "" || strings.TrimSpace(u) != u || IsSyntheticUserID(u) || p.ID != u || c.UserID != u || c.TenantID == 0 || t != c.TenantID || !c.Role.IsValid() || (r != nil && r != c.Role) {
		return Principal{}, Caller{}, "", nil, ErrNativeWikiKBLifecycle
	}
	return p, c, u, r, nil
}

func CheckNativeWikiKBPlainContext(ctx context.Context) error {
	_, _, _, _, err := nativeKBPlainIdentity(ctx)
	if err != nil {
		return err
	}
	if ctx.Value(nativeKBContextKey{}) != nil || ctx.Value(nativeNContextKey{}) != nil {
		return ErrNativeWikiKBLifecycle
	}
	return nil
}

// Deny-only internal cross-package enrollment. This does not create an owner,
// pool, query permit, source scope or authorization; dispatch still requires
// the exact private access pool and its live operation on every checked seam.
func EnrollNativeWikiKBContext(ctx context.Context, i *NativeWikiKBGuardInventory) (context.Context, error) {
	if i == nil {
		return nil, ErrNativeWikiKBLifecycle
	}
	if err := CheckNativeWikiKBPlainContext(ctx); err != nil {
		return nil, err
	}
	p, c, u, r, _ := nativeKBPlainIdentity(ctx)
	return context.WithValue(ctx, nativeKBContextKey{}, &nativeKBMarker{i, p, c, u, r}), nil
}

func (i *NativeWikiKBGuardInventory) CheckContext(ctx context.Context) error {
	if ctx == nil {
		return ErrNativeWikiKBNilContext
	}
	m, ok := ctx.Value(nativeKBContextKey{}).(*nativeKBMarker)
	if !ok || m == nil || m.inventory != i {
		return ErrNativeWikiKBLifecycle
	}
	p, c, u, r, err := nativeKBPlainIdentity(ctx)
	if err != nil {
		return err
	}
	if p != m.principal || c != m.caller || u != m.user || r != m.role {
		return ErrNativeWikiKBLifecycle
	}
	return nil
}

func (i *NativeWikiKBGuardInventory) CheckEnrollment(config *gorm.Config, ctx context.Context) error {
	if ctx == nil {
		return ErrNativeWikiKBNilContext
	}
	if config == nil {
		return ErrNativeWikiKBLifecycle
	}
	carrier, ok := config.Plugins[nativeKBEnrollmentKey].(*nativeKBCarrier)
	if !ok || carrier == nil || carrier.marker == nil || carrier.marker.inventory != i || ctx.Value(nativeKBContextKey{}) != carrier.marker {
		return ErrNativeWikiKBLifecycle
	}
	return i.CheckContext(ctx)
}

func AttachNativeWikiKBFrame(db *gorm.DB, i *NativeWikiKBGuardInventory) (*gorm.DB, error) {
	if err := i.Check(db, false); err != nil {
		return nil, err
	}
	if err := i.CheckContext(db.Statement.Context); err != nil {
		return nil, err
	}
	if _, ok := db.Plugins[nativeKBEnrollmentKey]; ok {
		return nil, ErrNativeWikiKBLifecycle
	}
	cloned := db.Session(&gorm.Session{Initialized: true})
	plugins := make(map[string]gorm.Plugin, len(db.Plugins)+1)
	for key, plugin := range db.Plugins {
		plugins[key] = plugin
	}
	m := db.Statement.Context.Value(nativeKBContextKey{}).(*nativeKBMarker)
	plugins[nativeKBEnrollmentKey] = &nativeKBCarrier{m}
	cloned.Config.Plugins = plugins
	return cloned, nil
}

type nativeKBLifecyclePool interface {
	NativeWikiNamespaceKBPresence(*gorm.DB) (bool, error)
	NativeWikiNamespaceKBHookEnter(*gorm.DB, *KnowledgeBase) error
	NativeWikiNamespaceKBHookExit(*gorm.DB, *KnowledgeBase, error) error
	NativeWikiNamespaceKBStepBegin(*gorm.DB, string, NativeWikiKBReadStep) error
	NativeWikiNamespaceKBStepEnd(*gorm.DB, string, NativeWikiKBReadStep, error) error
}

func nativeKBPool(db *gorm.DB) (nativeKBLifecyclePool, bool, error) {
	selected, err := selectNativeNamespaceProtocol(db)
	if err != nil {
		return nil, true, err
	}
	switch selected.protocol {
	case NativeWikiNamespaceProtocolOrdinary, NativeWikiNamespaceProtocolA0:
		return nil, false, nil
	case NativeWikiNamespaceProtocolK1:
		return selected.k1, true, nil
	default:
		return nil, true, ErrNativeWikiKBLifecycle
	}
}

func checkNativeWikiKBPresence(db *gorm.DB) error {
	selected, err := selectNativeNamespaceProtocol(db)
	if err != nil {
		return err
	}
	if selected.protocol == NativeWikiNamespaceProtocolA0 {
		return ErrNativeWikiKBLifecycle
	}
	return nil
}

func checkNativeWikiKBSourceShape(db *gorm.DB, knowledge string) error {
	selected, err := selectNativeNamespaceProtocol(db)
	if err != nil {
		return err
	}
	if selected.protocol == NativeWikiNamespaceProtocolA0 || knowledge != "" && selected.protocol == NativeWikiNamespaceProtocolK1 {
		return ErrNativeWikiKBLifecycle
	}
	return nil
}

func enterNativeWikiKBHook(db *gorm.DB, k *KnowledgeBase) error {
	selected, err := selectNativeNamespaceProtocol(db)
	if err != nil {
		return err
	}
	switch selected.protocol {
	case NativeWikiNamespaceProtocolK1:
		return selected.k1.NativeWikiNamespaceKBHookEnter(db, k)
	case NativeWikiNamespaceProtocolN:
		if nativeEnabledWitnessPresent(db) {
			expected, ok := NativeEnabledKnowledgeHookOf(db)
			if !ok || expected.ModelKind != NativeEnabledModelKnowledgeBase || expected.KBDest != k {
				return ErrNativeWikiNamespaceD1
			}
			owner, ok := selected.n.(nativeEnabledKnowledgeBaseHookOwner)
			if !ok {
				return ErrNativeWikiNamespaceD1
			}
			return owner.NativeEnabledKnowledgeBaseHookEnter(db, k, expected)
		}
		return selected.n.NativeWikiNamespaceNHookEnter(db, "", k.ID, k)
	case NativeWikiNamespaceProtocolA0:
		return ErrNativeWikiKBLifecycle
	}
	return nil
}

func finishNativeWikiKBHook(db *gorm.DB, k *KnowledgeBase, result *error) {
	value := recover()
	selected, err := selectNativeNamespaceProtocol(db)
	if err == nil && selected.protocol == NativeWikiNamespaceProtocolOrdinary {
		if value != nil {
			panic(value)
		}
		return
	}
	if value != nil {
		err = errors.Join(err, ErrNativeWikiKBLifecycle)
	}
	switch selected.protocol {
	case NativeWikiNamespaceProtocolK1:
		err = errors.Join(err, selected.k1.NativeWikiNamespaceKBHookExit(db, k, errors.Join(*result, err)))
	case NativeWikiNamespaceProtocolN:
		if nativeEnabledWitnessPresent(db) {
			expected, ok := NativeEnabledKnowledgeHookOf(db)
			if !ok || expected.ModelKind != NativeEnabledModelKnowledgeBase || expected.KBDest != k {
				err = errors.Join(err, ErrNativeWikiNamespaceD1)
				break
			}
			owner, ok := selected.n.(nativeEnabledKnowledgeBaseHookOwner)
			if !ok {
				err = errors.Join(err, ErrNativeWikiNamespaceD1)
				break
			}
			err = errors.Join(err, owner.NativeEnabledKnowledgeBaseHookExit(db, k, expected, errors.Join(*result, err)))
			*result = errors.Join(*result, err)
			if value != nil {
				panic(value)
			}
			return
		}
		err = errors.Join(err, selected.n.NativeWikiNamespaceNHookExit(db, "", k.ID, k, errors.Join(*result, err)))
	}
	*result = errors.Join(*result, err)
	if value != nil {
		panic(value)
	}
}

func beginNativeWikiKBStep(db *gorm.DB, kb string, kind NativeWikiKBReadStep) error {
	selected, err := selectNativeNamespaceProtocol(db)
	if err != nil {
		return err
	}
	switch selected.protocol {
	case NativeWikiNamespaceProtocolK1:
		return selected.k1.NativeWikiNamespaceKBStepBegin(db, kb, kind)
	case NativeWikiNamespaceProtocolN:
		return selected.n.NativeWikiNamespaceNReadBegin(db, kb, nativeNFromKBStep(kind))
	case NativeWikiNamespaceProtocolA0:
		return ErrNativeWikiKBLifecycle
	}
	return nil
}

func endNativeWikiKBStep(db *gorm.DB, kb string, kind NativeWikiKBReadStep, cause error) error {
	selected, err := selectNativeNamespaceProtocol(db)
	if err != nil {
		return errors.Join(cause, err)
	}
	if selected.protocol == NativeWikiNamespaceProtocolOrdinary {
		return cause
	}
	switch selected.protocol {
	case NativeWikiNamespaceProtocolK1:
		err = selected.k1.NativeWikiNamespaceKBStepEnd(db, kb, kind, cause)
	case NativeWikiNamespaceProtocolN:
		err = selected.n.NativeWikiNamespaceNConsumerDone(db, kb, nativeNFromKBStep(kind), cause)
	case NativeWikiNamespaceProtocolA0:
		err = ErrNativeWikiKBLifecycle
	}
	return errors.Join(cause, err)
}
