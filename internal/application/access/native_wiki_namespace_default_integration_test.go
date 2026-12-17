package access_test

import (
	"context"
	"reflect"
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

type n1RealFixture struct {
	db        *gorm.DB
	ctx       context.Context
	scope     *access.WebKnowledgeReadScope
	documents interfaces.KnowledgeService
	kbs       interfaces.KnowledgeBaseService
}

func n1Real(t *testing.T, local bool) *n1RealFixture {
	t.Helper()
	f := documentaccess.NewFromMigratedTemplate(t)
	return n1RealOnDB(t, local, f.DB)
}

func n1RealOnDB(t *testing.T, local bool, original *gorm.DB) *n1RealFixture {
	t.Helper()
	db := types.EnablePrivateKBGuards(types.EnableLegacyReadGuards(original))
	var err error
	db, err = types.EnableAssetLifecycleGuards(db)
	require.NoError(t, err)
	db, err = types.EnableEvaluationCorpusGuards(db)
	require.NoError(t, err)
	ctx := types.WithLegacyReadScope(context.WithValue(documentaccess.Web("B", 99), types.UserIDContextKey, "B"))
	if local {
		ctx = types.WithLocalSourceContentRead(ctx)
	}
	users := service.NewUserService(nil, repository.NewUserRepository(db), nil, nil, nil, nil)
	members := service.NewTenantMemberService(repository.NewTenantMemberRepository(db), nil, nil, nil)
	tenants := service.NewTenantService(repository.NewTenantRepository(db), nil)
	kbs := service.NewKnowledgeBaseService(repository.NewKnowledgeBaseRepository(db), nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	// The actual native service, actual disabled policy object, nil Recovery.
	docs, err := service.NewKnowledgeService(nil, repository.NewKnowledgeRepository(db), nil, kbs, repository.NewTenantRepository(db), tenants, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	require.NoError(t, err)
	docs, err = service.ConfigureKnowledgeDocumentReads(docs, service.NewDocumentReadPolicy(false, nil))
	require.NoError(t, err)
	resolver := access.NewWebWorkspaceAccessResolver(users, members, tenants)
	workspaces, err := resolver.Resolve(ctx, &types.KnowledgeScope{Mode: types.KnowledgeScopeModeCurrentWorkspace})
	require.NoError(t, err)
	ctx, err = workspaces.Context(ctx)
	require.NoError(t, err)
	kb, err := kbs.GetKnowledgeBaseByIDOnly(ctx, "public-kb")
	require.NoError(t, err)
	scope, err := access.NewWebKnowledgeReadScope(ctx, workspaces, []*types.KnowledgeBase{kb}, kbs, nil, docs)
	require.NoError(t, err)
	ctx, err = scope.Context(ctx)
	require.NoError(t, err)
	return &n1RealFixture{db, ctx, scope, docs, kbs}
}

func TestNativeWikiN1MigratedNamespaceAndAtomicCompletion(t *testing.T) {
	for _, local := range []bool{false, true} {
		name := "nonlocal"
		if local {
			name = "local"
		}
		t.Run(name, func(t *testing.T) {
			f := n1Real(t, local)
			var h *access.NativeWikiN1ForTest
			var before, held, after, owned atomic.Int32
			count := func(tx *gorm.DB) {
				typ := reflect.TypeOf(tx.Statement.ConnPool)
				if typ != nil && typ.String() == "*access.nativeA0Pool" {
					owned.Add(1)
					return
				}
				if h == nil {
					before.Add(1)
				} else if h.Released() {
					after.Add(1)
				} else {
					held.Add(1)
				}
			}
			require.NoError(t, f.db.Callback().Query().Before("gorm:query").Register("test:n1_root_query_sentinel", count))
			require.NoError(t, f.db.Callback().Row().Before("gorm:row").Register("test:n1_root_row_sentinel", count))
			var err error
			h, err = access.NewNativeWikiN1ForTest(f.db, f.ctx, "public-kb", []string{"public-doc"})
			require.NoError(t, err)
			t.Cleanup(func() { _ = h.Abort(nil) })
			require.Positive(t, before.Load(), "planned original-root validation occurred before acquisition")
			require.Zero(t, h.OriginalObservedCount(), "preparation wrote only owned scratch records")
			require.NoError(t, h.Check())
			require.Positive(t, owned.Load())
			require.Zero(t, held.Load(), "no original-root lookup while protected Conn held")
			require.Zero(t, h.OriginalObservedCount(), "active proof is not early observation commit")
			require.NoError(t, h.Complete())
			require.True(t, h.Released())
			require.Positive(t, after.Load(), "fresh checks occurred only after confirmed release")
			require.Equal(t, 1, h.OriginalObservedCount())
			require.Equal(t, uint64(1), h.OriginalVersion())
			require.Zero(t, held.Load())
			require.Error(t, h.Check())
			require.Error(t, h.Complete())
			_, err = f.documents.GetKnowledgeByIDOnly(f.ctx, "public-doc")
			require.NoError(t, err, "same original root remains usable after cleanup")
		})
	}
}

func TestNativeWikiN1OrdinarySourceDenialsAndHealthyControls(t *testing.T) {
	for _, mode := range []string{"private_owner", "wrong_owner", "evaluation", "asset_hold", "resource_hold", "resource_revoked", "datasource_revoked", "personal_without_handoff", "exact_without_serving_proof", "local_hold_retained", "local_revoked_denied"} {
		t.Run(mode, func(t *testing.T) {
			local := mode == "local_hold_retained" || mode == "local_revoked_denied"
			f := n1Real(t, local)
			switch mode {
			case "private_owner", "wrong_owner":
				owner := "B"
				if mode == "wrong_owner" {
					owner = "A"
				}
				require.NoError(t, f.db.Exec("INSERT INTO feishu_private_kbs(kb_id,owner_id) VALUES('public-kb',?)", owner).Error)
			case "evaluation":
				require.NoError(t, f.db.Exec("UPDATE knowledge_bases SET type='evaluation' WHERE id='public-kb'").Error)
			case "asset_hold":
				require.NoError(t, f.db.Exec("INSERT INTO knowledge_asset_lifecycles(tenant_id,knowledge_id,state,version,updated_at) VALUES(99,'public-doc','trashed',1,CURRENT_TIMESTAMP)").Error)
			case "resource_hold", "resource_revoked", "local_hold_retained", "local_revoked_denied", "datasource_revoked":
				state := "hold"
				if mode == "resource_revoked" || mode == "local_revoked_denied" || mode == "datasource_revoked" {
					state = "revoked"
				}
				require.NoError(t, f.db.Exec("INSERT INTO data_sources(id,tenant_id,knowledge_base_id,name,type,config,status,legacy_access_state) VALUES('n1-source',99,'public-kb','N1 policy fixture','feishu_drive','{}','active',?)", state).Error)
				require.NoError(t, f.db.Exec("UPDATE knowledges SET metadata=? WHERE id='public-doc'", `{"datasource_id":"n1-source"}`).Error)
				if mode != "datasource_revoked" {
					require.NoError(t, f.db.Exec("INSERT INTO feishu_legacy_resources(id,tenant_id,knowledge_id,knowledge_base_id,data_source_id,external_id,state) VALUES('n1-resource',99,'public-doc','public-kb','n1-source','n1-external',?)", state).Error)
				}
			case "personal_without_handoff":
				require.NoError(t, f.db.Exec("UPDATE knowledges SET channel='feishu_personal' WHERE id='public-doc'").Error)
			case "exact_without_serving_proof":
				require.NoError(t, f.db.Exec("INSERT INTO task_pending_ops(task_type,tenant_id,scope,scope_id,dedup_key,op,payload) VALUES('n1-fixture',99,?,'public-doc','n1-deny','pending','{}')", types.PersonalExactReceiptScope).Error)
			}
			ordinaryErr := f.scope.ValidateOutput(f.ctx)
			if ordinaryErr == nil {
				ordinaryErr = f.scope.CheckSourceDocuments(f.ctx, "public-kb", []string{"public-doc"})
			}
			h, err := access.NewNativeWikiN1ForTest(f.db, f.ctx, "public-kb", []string{"public-doc"})
			if ordinaryErr != nil {
				require.Error(t, err)
				require.ErrorIs(t, err, ordinaryErr)
				if h != nil {
					_ = h.Abort(err)
				}
			} else {
				require.NoError(t, err)
				t.Cleanup(func() { _ = h.Abort(nil) })
				require.NoError(t, h.Check())
				require.NoError(t, h.Complete())
			}
		})
	}
}

func TestNativeWikiN1FailureDoesNotPartiallyMerge(t *testing.T) {
	f := n1Real(t, true)
	h, err := access.NewNativeWikiN1ForTest(f.db, f.ctx, "public-kb", []string{"public-doc"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.Abort(nil) })
	require.NoError(t, h.Check())
	f.scope.RecordCoverageFailure()
	require.Error(t, h.Complete())
	require.Zero(t, h.OriginalObservedCount())
	require.Zero(t, h.OriginalVersion())
	require.ErrorIs(t, f.scope.ValidateOutput(f.ctx), access.ErrWebKnowledgeCoverageIncomplete)
}

func TestNativeWikiN1EnabledPolicyAndForeignWrapperRefuseBeforeRootIO(t *testing.T) {
	for _, mode := range []string{"enabled", "nil_policy", "foreign_root", "prepared", "dry_run", "query_fields", "skip_hooks", "parent_transaction"} {
		t.Run(mode, func(t *testing.T) {
			f := n1Real(t, true)
			root := f.db
			switch mode {
			case "enabled":
				_, err := service.ConfigureKnowledgeDocumentReads(f.documents, service.NewDocumentReadPolicy(true, nil))
				require.NoError(t, err)
			case "nil_policy":
				_, err := service.ConfigureKnowledgeDocumentReads(f.documents, nil)
				require.NoError(t, err)
			case "foreign_root":
				root = n1Real(t, true).db
			case "prepared":
				root.Config.PrepareStmt = true
			case "dry_run":
				root.Config.DryRun = true
			case "query_fields":
				root.Config.QueryFields = true
			case "skip_hooks":
				root.Statement.SkipHooks = true
			case "parent_transaction":
				root = root.Begin()
				require.NoError(t, root.Error)
				defer root.Rollback()
			}
			var calls atomic.Int32
			require.NoError(t, f.db.Callback().Query().Before("gorm:query").Register("test:n1_refusal_zero_io", func(*gorm.DB) { calls.Add(1) }))
			require.NoError(t, f.db.Callback().Row().Before("gorm:row").Register("test:n1_refusal_zero_row", func(*gorm.DB) { calls.Add(1) }))
			h, err := access.NewNativeWikiN1ForTest(root, f.ctx, "public-kb", []string{"public-doc"})
			require.Error(t, err)
			require.Nil(t, h)
			require.Zero(t, calls.Load())
		})
	}
}
