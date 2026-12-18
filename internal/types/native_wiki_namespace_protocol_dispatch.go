package types

import (
	"errors"
	"reflect"

	"gorm.io/gorm"
)

type NativeWikiNamespaceProtocol uint8

const (
	NativeWikiNamespaceProtocolOrdinary NativeWikiNamespaceProtocol = iota + 1
	NativeWikiNamespaceProtocolA0
	NativeWikiNamespaceProtocolK1
	NativeWikiNamespaceProtocolN
)

type (
	nativeNamespaceProtocolPool interface {
		NativeWikiNamespaceProtocol(*gorm.DB) (NativeWikiNamespaceProtocol, error)
	}
	nativeNamespaceProtocolSelection struct {
		protocol NativeWikiNamespaceProtocol
		a0       nativeNamespaceProtocolPool
		k1       nativeKBLifecyclePool
		n        nativeNamespaceNLifecyclePool
	}
)

func nativeNamespaceExactPool(pool any) bool {
	t := reflect.TypeOf(pool)
	return t != nil && t.Kind() == reflect.Pointer && t.Elem().PkgPath() == "github.com/Tencent/WeKnora/internal/application/access" && t.Elem().Name() == "nativeA0Pool" && !reflect.ValueOf(pool).IsNil()
}

func selectNativeNamespaceProtocol(db *gorm.DB) (nativeNamespaceProtocolSelection, error) {
	var out nativeNamespaceProtocolSelection
	var pool any
	var km, nm any
	var kc, nc bool
	if db != nil && db.Config != nil {
		_, kc = db.Plugins[nativeKBEnrollmentKey]
		_, nc = db.Plugins[nativeNEnrollmentKey]
	}
	if db != nil && db.Statement != nil {
		pool = db.Statement.ConnPool
		if ctx := db.Statement.Context; ctx != nil {
			km = ctx.Value(nativeKBContextKey{})
			nm = ctx.Value(nativeNContextKey{})
		}
	}
	exact := nativeNamespaceExactPool(pool)
	if !exact && km == nil && nm == nil && !kc && !nc {
		out.protocol = NativeWikiNamespaceProtocolOrdinary
		return out, nil
	}
	if !exact || db.Config == nil || db.Statement.Context == nil || db.Config.ConnPool != pool {
		if nm == nil && !nc && (km != nil || kc) {
			return out, ErrNativeWikiKBLifecycle
		}
		return out, ErrNativeWikiNamespaceN
	}
	p, ok := pool.(nativeNamespaceProtocolPool)
	if !ok {
		return out, ErrNativeWikiNamespaceN
	}
	protocol, err := p.NativeWikiNamespaceProtocol(db)
	if err != nil {
		return out, err
	}
	out.protocol = protocol
	switch protocol {
	case NativeWikiNamespaceProtocolA0:
		if km != nil || nm != nil || kc || nc {
			return nativeNamespaceProtocolSelection{}, ErrNativeWikiNamespaceN
		}
		out.a0 = p
	case NativeWikiNamespaceProtocolK1:
		if nm != nil || nc || !kc {
			return nativeNamespaceProtocolSelection{}, ErrNativeWikiNamespaceN
		}
		marker, ok := km.(*nativeKBMarker)
		if !ok || marker == nil || marker.inventory == nil {
			return nativeNamespaceProtocolSelection{}, ErrNativeWikiKBLifecycle
		}
		if err := marker.inventory.CheckEnrollment(db.Config, db.Statement.Context); err != nil {
			return nativeNamespaceProtocolSelection{}, err
		}
		out.k1, ok = pool.(nativeKBLifecyclePool)
		if !ok {
			return nativeNamespaceProtocolSelection{}, ErrNativeWikiKBLifecycle
		}
	case NativeWikiNamespaceProtocolN:
		if km != nil || kc || !nc {
			return nativeNamespaceProtocolSelection{}, ErrNativeWikiNamespaceN
		}
		marker, ok := nm.(*nativeNMarker)
		if !ok || marker == nil {
			return nativeNamespaceProtocolSelection{}, ErrNativeWikiNamespaceN
		}
		if err := CheckNativeWikiNamespaceNEnrollment(db, marker.inventory); err != nil {
			return nativeNamespaceProtocolSelection{}, err
		}
		out.n, ok = pool.(nativeNamespaceNLifecyclePool)
		if !ok || out.n != marker.pool {
			return nativeNamespaceProtocolSelection{}, ErrNativeWikiNamespaceN
		}
	default:
		return nativeNamespaceProtocolSelection{}, ErrNativeWikiNamespaceN
	}
	return out, nil
}

func nativeNFromKBStep(kind NativeWikiKBReadStep) NativeWikiNamespaceNSQL {
	switch kind {
	case NativeWikiKBPrivateOwner:
		return NativeWikiNamespaceNOwnerSQL
	case NativeWikiKBEvaluation:
		return NativeWikiNamespaceNEvaluationSQL
	case NativeWikiKBManaged:
		return NativeWikiNamespaceNClassificationSQL
	case NativeWikiKBTenant:
		return NativeWikiNamespaceNTenantSQL
	case NativeWikiKBDenied:
		return NativeWikiNamespaceNDeniedSQL
	}
	return 0
}

func enterNativeNamespaceKnowledgeHook(db *gorm.DB, k *Knowledge) error {
	selected, err := selectNativeNamespaceProtocol(db)
	if err != nil {
		return err
	}
	switch selected.protocol {
	case NativeWikiNamespaceProtocolN:
		if nativeEnabledWitnessPresent(db) {
			expected, ok := NativeEnabledKnowledgeHookOf(db)
			if !ok {
				return ErrNativeWikiNamespaceD1
			}
			owner, ok := selected.n.(nativeEnabledKnowledgeHookOwner)
			if !ok {
				return ErrNativeWikiNamespaceD1
			}
			return owner.NativeEnabledKnowledgeHookEnter(db, k, expected)
		}
		return selected.n.NativeWikiNamespaceNHookEnter(db, k.ID, k.KnowledgeBaseID, k)
	case NativeWikiNamespaceProtocolK1, NativeWikiNamespaceProtocolA0:
		return ErrNativeWikiKBLifecycle
	}
	return nil
}

func finishNativeNamespaceKnowledgeHook(db *gorm.DB, k *Knowledge, result *error) {
	value := recover()
	selected, err := selectNativeNamespaceProtocol(db)
	if err == nil && selected.protocol == NativeWikiNamespaceProtocolOrdinary {
		if value != nil {
			panic(value)
		}
		return
	}
	if value != nil {
		err = errors.Join(err, ErrNativeWikiNamespaceN)
	}
	if nativeEnabledWitnessPresent(db) {
		expected, ok := NativeEnabledKnowledgeHookOf(db)
		if !ok {
			err = errors.Join(err, ErrNativeWikiNamespaceD1)
		} else if selected.n == nil {
			err = errors.Join(err, ErrNativeWikiNamespaceD1)
		} else if owner, ok := selected.n.(nativeEnabledKnowledgeHookOwner); !ok {
			err = errors.Join(err, ErrNativeWikiNamespaceD1)
		} else {
			err = errors.Join(err, owner.NativeEnabledKnowledgeHookExit(db, k, expected, errors.Join(*result, err)))
		}
		*result = errors.Join(*result, err)
		if value != nil {
			panic(value)
		}
		return
	}
	if selected.n != nil {
		err = errors.Join(err, selected.n.NativeWikiNamespaceNHookExit(db, k.ID, k.KnowledgeBaseID, k, errors.Join(*result, err)))
	}
	*result = errors.Join(*result, err)
	if value != nil {
		panic(value)
	}
}
