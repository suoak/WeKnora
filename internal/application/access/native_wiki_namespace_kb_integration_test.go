package access_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func k1NativeFixture(t *testing.T) (*gorm.DB, context.Context, interfaces.KnowledgeBaseService) {
	t.Helper()
	f := documentaccess.NewFromMigratedTemplate(t) // distinct copy of the fully migrated synthetic template; no AutoMigrate authority
	db := types.EnablePrivateKBGuards(types.EnableLegacyReadGuards(f.DB))
	db, err := types.EnableAssetLifecycleGuards(db)
	require.NoError(t, err)
	db, err = types.EnableEvaluationCorpusGuards(db)
	require.NoError(t, err)
	ctx := context.WithValue(documentaccess.Web("A", 1), types.UserIDContextKey, "A")
	users := service.NewUserService(nil, repository.NewUserRepository(db), nil, nil, nil, nil)
	members := service.NewTenantMemberService(repository.NewTenantMemberRepository(db), nil, nil, nil)
	tenants := service.NewTenantService(repository.NewTenantRepository(db), nil)
	_, err = users.GetUserByID(ctx, "A")
	require.NoError(t, err)
	_, err = members.GetMembership(ctx, "A", 1)
	require.NoError(t, err)
	_, err = tenants.GetTenantsByIDs(ctx, []uint64{1, 99})
	require.NoError(t, err)
	repo := repository.NewKnowledgeBaseRepository(db) // normal bootstrap probes BEFORE owner
	kbs := service.NewKnowledgeBaseService(repo, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	return db, ctx, kbs
}

func TestNativeWikiK1MigratedSQLiteNativeKBPaths(t *testing.T) {
	for _, mode := range []string{"unmanaged", "private_owner", "wrong_owner", "evaluation", "managed_same_workspace", "managed_full", "hold", "revoked", "missing", "empty"} {
		t.Run(mode, func(t *testing.T) {
			db, ctx, kbs := k1NativeFixture(t)
			id := "public-kb"
			switch mode {
			case "private_owner", "wrong_owner":
				id = "private-kb"
				owner := "A"
				if mode == "wrong_owner" {
					owner = "B"
				}
				require.NoError(t, db.Exec("INSERT INTO feishu_private_kbs(kb_id,owner_id) VALUES(?,?)", id, owner).Error)
			case "evaluation":
				require.NoError(t, db.Exec("UPDATE knowledge_bases SET type='evaluation' WHERE id=?", id).Error)
			case "managed_same_workspace", "managed_full", "hold", "revoked":
				state := "unmanaged"
				if mode == "hold" || mode == "revoked" {
					state = mode
				}
				require.NoError(t, db.Exec("INSERT INTO data_sources(id,tenant_id,knowledge_base_id,name,type,config,status,legacy_access_state) VALUES('k1-source',99,?,'Synthetic K1','feishu_drive','{}','active',?)", id, state).Error)
				if mode == "managed_same_workspace" {
					ctx = context.WithValue(documentaccess.Web("B", 99), types.UserIDContextKey, "B")
				}
			case "missing":
				id = "nonexistent-k1"
			case "empty":
				id = ""
			}
			ordinary, ordinaryErr := kbs.GetKnowledgeBaseByIDOnly(ctx, id)
			var queries atomic.Int32
			require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:k1_count_query", func(*gorm.DB) { queries.Add(1) }))
			require.NoError(t, db.Callback().Row().Before("gorm:row").Register("test:k1_count_row", func(*gorm.DB) { queries.Add(1) }))
			h, err := access.NewNativeWikiK1ForTest(db, ctx, kbs)
			require.NoError(t, err)
			t.Cleanup(func() { _ = h.Close(false, nil) })
			require.Zero(t, queries.Load(), "factory/inventory has no schema probes or data queries")
			require.NoError(t, h.Activate())
			actual, err := h.Read().GetKnowledgeBaseByIDOnly(h.Context(), id)
			if ordinaryErr != nil {
				require.Error(t, err)
				require.Nil(t, actual)
				if mode != "empty" {
					require.ErrorIs(t, err, ordinaryErr)
				} else {
					require.EqualError(t, err, ordinaryErr.Error())
				}
			} else {
				require.NoError(t, err)
				require.Equal(t, ordinary, actual)
				if mode == "private_owner" {
					require.Equal(t, "A", actual.PrivateOwnerID)
				}
				want := int32(7)
				if mode == "managed_same_workspace" {
					want = 8
				}
				if mode == "managed_full" {
					want = 9
				}
				require.Equal(t, want, queries.Load(), "actual fixed hook/Raw completion grammar")
			}
			if ordinaryErr == nil {
				require.NoError(t, h.Close(true, nil))
			} else {
				require.Error(t, h.Close(false, err))
			}
			_, rootErr := kbs.GetKnowledgeBaseByIDOnly(ctx, "public-kb")
			if mode != "evaluation" && mode != "hold" && mode != "revoked" {
				require.NoError(t, rootErr, "dedicated connection released; original root remains open")
			}
		})
	}
}

type k1MaskContext struct{ context.Context }

func (c k1MaskContext) Value(key any) any {
	// This wrapper deliberately loses ALL values; no claim of universal key
	// presence introspection. Retained issued DB/pool evidence must still deny.
	return nil
}

func TestNativeWikiK1IssuedPoolAndInventoryRefusals(t *testing.T) {
	for _, mode := range []string{"missing_context", "wrapper_context", "wrong_id", "skip_hooks", "foreign_pool", "plugin_removed", "carrier_removed", "carrier_nil", "root_plugin_removed", "foreign_service", "parent", "plain_missing_user", "expired"} {
		t.Run(mode, func(t *testing.T) {
			db, ctx, kbs := k1NativeFixture(t)
			if mode == "parent" {
				parent := db.Begin()
				require.NoError(t, parent.Error)
				h, err := access.NewNativeWikiK1ForTest(parent, ctx, kbs)
				require.Error(t, err)
				require.Nil(t, h)
				require.NoError(t, parent.Rollback().Error)
				return
			}
			if mode == "plain_missing_user" {
				ctx = context.WithValue(ctx, types.UserIDContextKey, nil)
				h, err := access.NewNativeWikiK1ForTest(db, ctx, kbs)
				require.Error(t, err)
				require.Nil(t, h)
				return
			}

			var queries atomic.Int32
			// These counters are intentionally outside the frozen official names;
			// test-only known-bootstrap instrumentation, not semantic certification.
			require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:k1_no_query", func(*gorm.DB) { queries.Add(1) }))
			require.NoError(t, db.Callback().Row().Before("gorm:row").Register("test:k1_no_row", func(*gorm.DB) { queries.Add(1) }))
			h, err := access.NewNativeWikiK1ForTest(db, ctx, kbs)
			require.NoError(t, err)
			t.Cleanup(func() { _ = h.Close(false, nil) })
			require.NoError(t, h.Activate())
			var row *types.KnowledgeBase
			switch mode {
			case "missing_context":
				_, err = types.PrivateKBOwner(h.Frame().WithContext(context.Background()), "public-kb")
			case "wrapper_context":
				_, err = types.PrivateKBOwner(h.Frame().WithContext(k1MaskContext{h.Context()}), "public-kb")
			case "wrong_id":
				err = access.CheckNativeWikiNamespaceKBResult(h.Frame(), h.Context(), &types.KnowledgeBase{ID: "other"})
			case "skip_hooks":
				h.Frame().Statement.SkipHooks = true
				row, err = h.Read().GetKnowledgeBaseByIDOnly(h.Context(), "public-kb")
			case "foreign_pool":
				other, _, _ := k1NativeFixture(t)
				otherPool, poolErr := other.DB()
				require.NoError(t, poolErr)
				q := h.Frame().Session(&gorm.Session{Initialized: true})
				q.Statement.ConnPool = otherPool
				_, err = types.PrivateKBOwner(q, "public-kb")
			case "plugin_removed":
				plugin := h.Frame().Plugins["knowhub.private_kb_guard"]
				delete(h.Frame().Plugins, "knowhub.private_kb_guard")
				row, err = h.Read().GetKnowledgeBaseByIDOnly(h.Context(), "public-kb")
				h.Frame().Plugins["knowhub.private_kb_guard"] = plugin
			case "carrier_removed", "carrier_nil":
				plugin := h.Frame().Plugins["knowhub.native_wiki_kb_lifecycle"]
				if mode == "carrier_removed" {
					delete(h.Frame().Plugins, "knowhub.native_wiki_kb_lifecycle")
				} else {
					h.Frame().Plugins["knowhub.native_wiki_kb_lifecycle"] = nil
				}
				row, err = h.Read().GetKnowledgeBaseByIDOnly(h.Context(), "public-kb")
				h.Frame().Plugins["knowhub.native_wiki_kb_lifecycle"] = plugin
			case "root_plugin_removed":
				plugin := db.Plugins["knowhub.private_kb_guard"]
				delete(db.Plugins, "knowhub.private_kb_guard")
				row, err = h.Read().GetKnowledgeBaseByIDOnly(h.Context(), "public-kb")
				db.Plugins["knowhub.private_kb_guard"] = plugin
			case "foreign_service":
				_, _, other := k1NativeFixture(t)
				_, err = access.BeginNativeWikiNamespaceKBFacadeRead(h.Frame(), h.Context(), other, "public-kb")
			case "expired":
				require.NoError(t, h.Close(true, nil))
				row, err = h.Read().GetKnowledgeBaseByIDOnly(h.Context(), "public-kb")
			}
			require.Error(t, err)
			require.Nil(t, row)
			require.Zero(t, queries.Load())
		})
	}
}

func TestNativeWikiK1OriginalHookErrorAndPanicDiscardOutput(t *testing.T) {
	for _, mode := range []string{"error", "panic", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			db, ctx, kbs := k1NativeFixture(t)
			cause := errors.New("original native KB hook dependency")
			panicValue := &struct{ n int }{1}
			var cancel context.CancelFunc
			ctx, cancel = context.WithCancel(ctx)
			defer cancel()
			require.NoError(t, db.Callback().Query().Before("gorm:after_query").After("gorm:query").Register("test:k1_original_failure", func(work *gorm.DB) {
				if work.Statement.Table != "knowledge_bases" {
					return
				}
				switch mode {
				case "error":
					work.AddError(cause)
				case "panic":
					panic(panicValue)
				case "cancel":
					cancel()
				}
			}))
			h, err := access.NewNativeWikiK1ForTest(db, ctx, kbs)
			require.NoError(t, err)
			t.Cleanup(func() { _ = h.Close(false, nil) })
			require.NoError(t, h.Activate())
			if mode == "panic" {
				func() {
					defer func() { require.Same(t, panicValue, recover()) }()
					_, _ = h.Read().GetKnowledgeBaseByIDOnly(h.Context(), "public-kb")
					t.Fatal("panic lost")
				}()
			} else {
				row, err := h.Read().GetKnowledgeBaseByIDOnly(h.Context(), "public-kb")
				require.Nil(t, row)
				if mode == "error" {
					require.ErrorIs(t, err, cause)
				} else {
					require.ErrorIs(t, err, context.Canceled)
				}
			}
			require.Error(t, h.Close(false, nil))
		})
	}
}

type k1WrappedService struct {
	interfaces.KnowledgeBaseService
	calls *atomic.Int32
}

func (s k1WrappedService) CheckNativeWikiNamespaceKBRoot(*gorm.DB) error { s.calls.Add(1); return nil }
func TestNativeWikiK1StrictBootstrapProfilesRefuseBeforeOwner(t *testing.T) {
	for _, mode := range []string{"missing_private", "missing_legacy", "missing_asset", "wrong_official_type", "unknown_plugin", "wrapped_service", "prepared", "dry_run"} {
		t.Run(mode, func(t *testing.T) {
			db, ctx, kbs := k1NativeFixture(t)
			var queries, calls atomic.Int32
			require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:k1_pure_query", func(*gorm.DB) { queries.Add(1) }))
			require.NoError(t, db.Callback().Row().Before("gorm:row").Register("test:k1_pure_row", func(*gorm.DB) { queries.Add(1) }))
			var candidate any = kbs
			switch mode {
			case "missing_private":
				delete(db.Plugins, "knowhub.private_kb_guard")
			case "missing_legacy":
				delete(db.Plugins, "knowhub.feishu_legacy_read_guard")
			case "missing_asset":
				delete(db.Plugins, "knowhub.asset_lifecycle_read")
			case "wrong_official_type":
				db.Plugins["knowhub.private_kb_guard"] = db.Plugins["knowhub.asset_lifecycle_read"]
			case "unknown_plugin":
				db.Plugins["test:unknown"] = db.Plugins["knowhub.asset_lifecycle_read"]
			case "wrapped_service":
				candidate = k1WrappedService{kbs, &calls}
			case "prepared":
				db = db.Session(&gorm.Session{PrepareStmt: true})
			case "dry_run":
				db = db.Session(&gorm.Session{DryRun: true})
			}
			h, err := access.NewNativeWikiK1ForTest(db, ctx, candidate)
			require.Error(t, err)
			require.Nil(t, h)
			require.Zero(t, queries.Load())
			require.Zero(t, calls.Load(), "outer nominal pin precedes optional methods")
		})
	}
}

func TestNativeWikiK1PanicInsideActualAfterFindRetainsBothSentinels(t *testing.T) {
	db, ctx, kbs := k1NativeFixture(t)
	value := &struct{ n int }{7}
	// Installed before capture as a known test fault, not a production callback
	// registration capability or evidence of arbitrary callback semantics.
	require.NoError(t, db.Callback().Row().Before("gorm:row").Register("test:k1_owner_scan_panic", func(work *gorm.DB) {
		if strings.Contains(work.Statement.SQL.String(), "SELECT owner_id FROM feishu_private_kbs") {
			panic(value)
		}
	}))
	h, err := access.NewNativeWikiK1ForTest(db, ctx, kbs)
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.Close(false, nil) })
	require.NoError(t, h.Activate())
	func() {
		defer func() { require.Same(t, value, recover()) }()
		_, _ = h.Read().GetKnowledgeBaseByIDOnly(h.Context(), "public-kb")
		t.Fatal("panic lost")
	}()
	err = h.Close(false, nil)
	require.ErrorIs(t, err, access.ErrNativeWikiNamespacePanic) // service's full-call Finish boundary
	require.ErrorIs(t, err, types.ErrNativeWikiKBLifecycle)     // types AfterFind's installed panic defer
}
