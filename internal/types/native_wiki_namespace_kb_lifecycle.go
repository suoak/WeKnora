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
	if ctx.Value(nativeKBContextKey{}) != nil {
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
	var marker any
	var carrier gorm.Plugin
	var enrolled bool
	if db != nil && db.Config != nil {
		carrier, enrolled = db.Plugins[nativeKBEnrollmentKey]
	}
	if db != nil && db.Statement != nil && db.Statement.Context != nil {
		marker = db.Statement.Context.Value(nativeKBContextKey{})
	}
	// Exact private pool evidence independently detects missing marker even if
	// a cloned Config lost the carrier. Ordinary unissued roots are untouched.
	var pool any
	if db != nil && db.Statement != nil {
		pool = db.Statement.ConnPool
	}
	t := reflect.TypeOf(pool)
	exact := t != nil && t.Kind() == reflect.Pointer && t.Elem().PkgPath() == "github.com/Tencent/WeKnora/internal/application/access" && t.Elem().Name() == "nativeA0Pool"
	if marker == nil && !enrolled && !exact {
		return nil, false, nil
	}
	// A0's existing hidden pool is unissued K1: absent marker/carrier plus a
	// non-K1 presence answer remains ordinary only through its explicit predicate.
	if !exact || reflect.ValueOf(pool).IsNil() || db.Config == nil || db.Config.ConnPool != pool {
		return nil, true, ErrNativeWikiKBLifecycle
	}
	p, ok := pool.(nativeKBLifecyclePool)
	if !ok {
		return nil, true, ErrNativeWikiKBLifecycle
	}
	if marker == nil && !enrolled {
		issued, err := p.NativeWikiNamespaceKBPresence(db)
		if err != nil {
			return nil, true, err
		}
		if issued {
			return nil, true, ErrNativeWikiKBLifecycle
		}
		return nil, false, nil
	}
	m, ok := marker.(*nativeKBMarker)
	c, cok := carrier.(*nativeKBCarrier)
	if !ok || m == nil || m.inventory == nil || !cok || c == nil || c.marker != m {
		return nil, true, ErrNativeWikiKBLifecycle
	}
	if err := m.inventory.CheckContext(db.Statement.Context); err != nil {
		return nil, true, err
	}
	issued, err := p.NativeWikiNamespaceKBPresence(db)
	if err != nil {
		return nil, true, err
	}
	if !issued {
		return nil, true, ErrNativeWikiKBLifecycle
	}
	return p, true, nil
}
func checkNativeWikiKBPresence(db *gorm.DB) error { _, _, err := nativeKBPool(db); return err }
func checkNativeWikiKBSourceShape(db *gorm.DB, knowledge string) error {
	_, issued, err := nativeKBPool(db)
	if err != nil {
		return err
	}
	if issued && knowledge != "" {
		return ErrNativeWikiKBLifecycle
	}
	return nil
}

func enterNativeWikiKBHook(db *gorm.DB, k *KnowledgeBase) error {
	p, issued, err := nativeKBPool(db)
	if err != nil || !issued {
		return err
	}
	return p.NativeWikiNamespaceKBHookEnter(db, k)
}

func finishNativeWikiKBHook(db *gorm.DB, k *KnowledgeBase, result *error) {
	panicked := recover()
	p, issued, err := nativeKBPool(db)
	if !issued && err == nil {
		if panicked != nil {
			panic(panicked)
		}
		return
	}
	if panicked != nil {
		err = errors.Join(err, ErrNativeWikiKBLifecycle)
	}
	if issued && p != nil {
		err = errors.Join(err, p.NativeWikiNamespaceKBHookExit(db, k, errors.Join(*result, err)))
	}
	*result = errors.Join(*result, err)
	if panicked != nil {
		panic(panicked)
	}
}

func beginNativeWikiKBStep(db *gorm.DB, kb string, kind NativeWikiKBReadStep) error {
	p, issued, err := nativeKBPool(db)
	if err != nil || !issued {
		return err
	}
	return p.NativeWikiNamespaceKBStepBegin(db, kb, kind)
}

func endNativeWikiKBStep(db *gorm.DB, kb string, kind NativeWikiKBReadStep, readErr error) error {
	p, issued, err := nativeKBPool(db)
	if !issued && err == nil {
		return readErr
	}
	if issued && p != nil {
		err = errors.Join(err, p.NativeWikiNamespaceKBStepEnd(db, kb, kind, readErr))
	}
	return errors.Join(readErr, err)
}
