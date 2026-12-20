package access_test

import (
	"context"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type n1KeyTap struct {
	context.Context
	key chan any
}

func (c n1KeyTap) Value(key any) any {
	t := reflect.TypeOf(key)
	if t != nil && t.Name() == "nativeNContextKey" && t.PkgPath() == "github.com/Tencent/WeKnora/internal/types" {
		select {
		case c.key <- key:
		default:
		}
	}
	return c.Context.Value(key)
}

type n1PromotedPool struct {
	gorm.ConnPool
	calls *atomic.Int32
}

func (p *n1PromotedPool) NativeWikiNamespaceProtocol(*gorm.DB) (types.NativeWikiNamespaceProtocol, error) {
	p.calls.Add(1)
	return types.NativeWikiNamespaceProtocolN, nil
}

func TestNativeWikiN1ActiveCheckedHeadersRefuseMalformedPartners(t *testing.T) {
	for _, mode := range []string{"nil_marker", "typed_nil_marker", "missing_carrier", "nil_carrier", "wrapped_pool", "foreign_pool", "changed_caller", "new_capability", "query_fields", "zero_protocol", "duplicate_profile", "wrong_generation", "k1_only"} {
		t.Run(mode, func(t *testing.T) {
			barrier := &n1DriverBarrier{}
			f, _ := n1BarrierFixture(t, barrier)
			var h *access.NativeWikiN1ForTest
			var key any
			var fired atomic.Bool
			var promoted atomic.Int32
			var foreign *gorm.DB
			if mode == "foreign_pool" {
				foreign = n1Real(t, true).db
			}
			require.NoError(t, f.db.Callback().Query().Before("gorm:query").Register("test:n1_malformed_checked_header", func(tx *gorm.DB) {
				if h == nil || tx.Statement.Schema == nil || tx.Statement.Schema.Table != "knowledge_bases" || !fired.CompareAndSwap(false, true) {
					return
				}
				charges := h.CallChargesForTest()
				for j := 0; j < 3; j++ {
					protocol, err := h.CheckProtocolForTest(tx)
					require.NoError(t, err)
					require.Equal(t, types.NativeWikiNamespaceProtocolN, protocol)
				}
				require.Equal(t, charges, h.CallChargesForTest(), "pure repeated selection opens no phase and charges nothing")
				bad := tx.Session(&gorm.Session{NewDB: true, Initialized: true, Context: tx.Statement.Context})
				switch mode {
				case "nil_marker":
					bad = bad.WithContext(context.WithValue(tx.Statement.Context, key, nil))
				case "typed_nil_marker":
					bad = bad.WithContext(context.WithValue(tx.Statement.Context, key, (*int)(nil)))
				case "missing_carrier", "nil_carrier":
					plugins := make(map[string]gorm.Plugin, len(bad.Plugins))
					for name, p := range bad.Plugins {
						plugins[name] = p
					}
					if mode == "missing_carrier" {
						delete(plugins, "knowhub.native_wiki_default_namespace")
					} else {
						plugins["knowhub.native_wiki_default_namespace"] = nil
					}
					bad.Config.Plugins = plugins
				case "wrapped_pool":
					wrapped := &n1PromotedPool{bad.Statement.ConnPool, &promoted}
					bad.Config.ConnPool = wrapped
					bad.Statement.ConnPool = wrapped
				case "foreign_pool":
					bad.Config.ConnPool = foreign.Statement.ConnPool
					bad.Statement.ConnPool = foreign.Statement.ConnPool
				case "changed_caller":
					bad = bad.WithContext(types.WithCaller(tx.Statement.Context, types.Caller{UserID: "A", TenantID: 1, Role: types.TenantRoleViewer}))
				case "new_capability":
					bad = bad.WithContext(types.WithTenantAPIKeyScope(tx.Statement.Context, types.TenantAPIKeyScope{KeyID: 4}))
				case "query_fields":
					bad.Config.QueryFields = true
				default:
					h.GraftProtocolForTest(mode)
				}
				var bindingErr error
				if mode == "k1_only" {
					bindingErr = tx.Statement.ConnPool.(interface {
						NativeWikiNamespaceKBStepBegin(*gorm.DB, string, types.NativeWikiKBReadStep) error
					}).NativeWikiNamespaceKBStepBegin(tx, "public-kb", types.NativeWikiKBPrivateOwner)
				} else {
					_, bindingErr = h.CheckProtocolForTest(bad)
				}
				require.Error(t, bindingErr, "valid same-phase control succeeded before changing partner")
				err := types.CheckPrivateKBRead(bad, "public-doc", "")
				require.Error(t, err)
				_ = tx.AddError(err)
			}))
			var err error
			h, err = access.NewNativeWikiN1ForTest(f.db, f.ctx, "public-kb", []string{"public-doc"})
			require.NoError(t, err)
			t.Cleanup(func() { _ = h.Abort(nil) })
			// Fault-selection wrapper only: no key getter or context issuer exists in production.
			tap := n1KeyTap{h.Context(), make(chan any, 1)}
			_ = types.CheckPrivateKBRead(h.Frame().WithContext(tap), "", "")
			select {
			case key = <-tap.key:
			default:
				t.Fatal("actual private marker was not observed at checked seam")
			}
			before := barrier.queries.Load()
			row, err := h.KBs().GetKnowledgeBaseByIDOnly(h.Context(), "public-kb")
			require.Error(t, err)
			require.Nil(t, row)
			require.True(t, fired.Load())
			require.Equal(t, before, barrier.queries.Load(), "malformed partner refused before original driver")
			require.Zero(t, promoted.Load(), "outer nominal pin precedes optional discriminator")
			row, err = h.KBs().GetKnowledgeBaseByIDOnly(h.Context(), "public-kb")
			require.Error(t, err)
			require.Nil(t, row)
			require.Equal(t, before, barrier.queries.Load())
		})
	}
}

func TestNativeWikiN1ContextChildrenRetainAuthorityAndCancellation(t *testing.T) {
	f := n1Real(t, true)
	h, err := access.NewNativeWikiN1ForTest(f.db, f.ctx, "public-kb", []string{"public-doc"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.Abort(nil) })
	child, cancel := context.WithCancel(h.Context())
	row, err := h.Documents().GetKnowledgeByIDOnly(child, "public-doc")
	require.NoError(t, err)
	require.NotNil(t, row)
	cancel()
	row, err = h.Documents().GetKnowledgeByIDOnly(child, "public-doc")
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, row)
	require.NoError(t, h.Check())
	require.NoError(t, h.Complete())
}

func TestNativeWikiN1HiddenPoolHasNoCompletionOrDBGetter(t *testing.T) {
	f := n1Real(t, false)
	h, err := access.NewNativeWikiN1ForTest(f.db, f.ctx, "public-kb", []string{"public-doc"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.Abort(nil) })
	typ := reflect.TypeOf(h.Frame().Statement.ConnPool)
	for _, name := range []string{"Commit", "Rollback", "BeginTx", "DB", "GetDB", "Conn"} {
		_, exists := typ.MethodByName(name)
		require.False(t, exists, name)
	}
	_, committer := h.Frame().Statement.ConnPool.(gorm.TxCommitter)
	require.False(t, committer, "D/N2 TxCommitter gate is not bypassed")
	before := h.OriginalObservedCount()
	require.NoError(t, h.Check())
	require.NoError(t, h.Complete())
	require.Equal(t, before+1, h.OriginalObservedCount(), "the one requested document was committed exactly once")
}

func TestNativeWikiN1EmptySourcesAndNativeEmptyIDKeepOriginalErrors(t *testing.T) {
	f := n1Real(t, true)
	h, err := access.NewNativeWikiN1ForTest(f.db, f.ctx, "public-kb", nil)
	require.ErrorIs(t, err, access.ErrDocumentFilterDenied)
	if h != nil {
		require.Zero(t, h.OriginalObservedCount())
		_ = h.Abort(err)
	}
	other := n1Real(t, true)
	h, err = access.NewNativeWikiN1ForTest(other.db, other.ctx, "public-kb", []string{"public-doc"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.Abort(nil) })
	row, err := h.KBs().GetKnowledgeBaseByIDOnly(h.Context(), "")
	require.Nil(t, row)
	require.EqualError(t, err, "knowledge base ID cannot be empty")
}

func TestNativeWikiN1NOnlyAPIOnK1PoisonsIdentifiableCall(t *testing.T) {
	b := &n1DriverBarrier{}
	f, _ := n1BarrierFixture(t, b)
	plain := context.WithValue(documentaccess.Web("B", 99), types.UserIDContextKey, "B")
	h, err := access.NewNativeWikiK1ForTest(f.db, plain, f.kbs)
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.Close(false, nil) })
	require.NoError(t, h.Activate())
	var fired atomic.Bool
	require.NoError(t, f.db.Callback().Query().Before("gorm:query").Register("test:n1_cross_profile", func(tx *gorm.DB) {
		if !fired.CompareAndSwap(false, true) {
			return
		}
		err := tx.Statement.ConnPool.(interface {
			NativeWikiNamespaceNBusinessBegin(*gorm.DB, string, string, types.NativeWikiNamespaceNBusiness) error
		}).NativeWikiNamespaceNBusinessBegin(tx, "", "public-kb", types.NativeWikiNamespaceNOwnerBusiness)
		require.Error(t, err)
		_ = tx.AddError(err)
	}))
	before := b.queries.Load()
	row, err := h.Read().GetKnowledgeBaseByIDOnly(h.Context(), "public-kb")
	require.Error(t, err)
	require.Nil(t, row)
	require.True(t, fired.Load())
	require.Equal(t, before, b.queries.Load())
	require.Error(t, h.Close(true, nil))
	require.Zero(t, b.counts.commits.Load())
}
