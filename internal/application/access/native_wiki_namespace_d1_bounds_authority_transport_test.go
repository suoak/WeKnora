package access_test

import (
	"context"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"strings"
	"sync/atomic"
	"testing"
)

func TestD1OversizedOriginalFieldsRefuseBeforeMaterial(t *testing.T) {
	for _, name := range []string{"user", "kb", "document"} {
		t.Run(name, func(t *testing.T) {
			f := n1Real(t, true)
			large := strings.Repeat("x", 256*1024+1)
			kind := types.NativeWikiNamespaceD1User
			switch name {
			case "user":
				require.NoError(t, f.db.Exec("UPDATE users SET email=? WHERE id='B'", large).Error)
			case "kb":
				kind = types.NativeWikiNamespaceD1KnowledgeBase
				require.NoError(t, f.db.Exec("UPDATE knowledge_bases SET name=? WHERE id='public-kb'", large).Error)
			case "document":
				kind = types.NativeWikiNamespaceD1Document
				require.NoError(t, f.db.Exec("UPDATE knowledges SET title=? WHERE id='public-doc'", large).Error)
			}
			pool, err := f.db.DB()
			require.NoError(t, err)
			pool.SetMaxOpenConns(1)
			h, err := access.NewNativeWikiD1ForTest(f.db, f.ctx, "public-kb", []string{"public-doc"})
			require.Error(t, err)
			var budget *types.WikiMetadataReadBudgetError
			require.ErrorAs(t, err, &budget)
			require.NotNil(t, h)
			require.True(t, h.Released())
			require.Zero(t, h.OriginalObservedCount())
			r := h.D1Result()
			require.Positive(t, r.Headers[kind])
			require.Zero(t, r.Materials[kind], "oversized value never reaches its material scanner")
			require.Equal(t, r.Queries, r.DriverQueries)
			require.Zero(t, pool.Stats().InUse)
		})
	}
}

func TestD1OriginalSourceDenialsReleaseWithoutMerge(t *testing.T) {
	for _, name := range []string{"wrong_owner", "evaluation", "asset_hold", "resource_hold", "resource_revoked", "datasource_revoked", "personal_without_handoff", "exact_without_serving_proof", "local_revoked"} {
		t.Run(name, func(t *testing.T) {
			f := n1Real(t, name == "local_revoked")
			switch name {
			case "wrong_owner":
				require.NoError(t, f.db.Exec("INSERT INTO feishu_private_kbs(kb_id,owner_id) VALUES('public-kb','A')").Error)
			case "evaluation":
				require.NoError(t, f.db.Exec("UPDATE knowledge_bases SET type='evaluation' WHERE id='public-kb'").Error)
			case "asset_hold":
				require.NoError(t, f.db.Exec("INSERT INTO knowledge_asset_lifecycles(tenant_id,knowledge_id,state,version,updated_at) VALUES(99,'public-doc','trashed',1,CURRENT_TIMESTAMP)").Error)
			case "personal_without_handoff":
				require.NoError(t, f.db.Exec("UPDATE knowledges SET channel='feishu_personal' WHERE id='public-doc'").Error)
			case "exact_without_serving_proof":
				require.NoError(t, f.db.Exec("INSERT INTO task_pending_ops(task_type,tenant_id,scope,scope_id,dedup_key,op,payload) VALUES('d1-deny',99,?,'public-doc','d1-deny','pending','{}')", types.PersonalExactReceiptScope).Error)
			default:
				state := "revoked"
				if name == "resource_hold" {
					state = "hold"
				}
				require.NoError(t, f.db.Exec("INSERT INTO data_sources(id,tenant_id,knowledge_base_id,name,type,config,status,legacy_access_state) VALUES('d1-deny',99,'public-kb','D1 real policy denial','feishu_drive','{}','active',?)", state).Error)
				require.NoError(t, f.db.Exec("UPDATE knowledges SET metadata=? WHERE id='public-doc'", `{"datasource_id":"d1-deny"}`).Error)
				if name != "datasource_revoked" {
					require.NoError(t, f.db.Exec("INSERT INTO feishu_legacy_resources(id,tenant_id,knowledge_id,knowledge_base_id,data_source_id,external_id,state) VALUES('d1-deny',99,'public-doc','public-kb','d1-deny','d1-deny',?)", state).Error)
				}
			}
			pool, err := f.db.DB()
			require.NoError(t, err)
			pool.SetMaxOpenConns(1)
			h, err := access.NewNativeWikiD1ForTest(f.db, f.ctx, "public-kb", []string{"public-doc"})
			require.Error(t, err)
			require.NotNil(t, h)
			require.Zero(t, h.OriginalObservedCount())
			require.True(t, h.Released())
			require.Error(t, h.Check())
			if name == "resource_hold" {
				require.Positive(t, h.D1Result().Materials[types.NativeWikiNamespaceD1DocumentDenied], "real managed-document denial ran")
			}
			if name == "personal_without_handoff" {
				require.Positive(t, h.D1Result().Headers[types.NativeWikiNamespaceD1SourceHandoff], "actual bounded handoff consumer refused missing provenance")
			}
			require.Error(t, h.Complete())
			require.Zero(t, pool.Stats().InUse)
			t.Logf("original %s denial retained: %v", name, err)
		})
	}
}

func TestD1GenuineCrossWorkspaceManagedWholeKBDenial(t *testing.T) {
	f := n1Real(t, false)
	require.NoError(t, f.db.Exec("INSERT INTO tenant_members(user_id,tenant_id,role,status) VALUES('B',1,'viewer','active')").Error)
	auth := types.WithLegacyReadScope(context.WithValue(documentaccess.Web("B", 1), types.UserIDContextKey, "B"))
	ctx, err := access.NativeD1AuthenticatedWorkspaceForTest(f.ctx, auth, &types.KnowledgeScope{Mode: types.KnowledgeScopeModeSelected, TenantIDs: []uint64{99}})
	require.NoError(t, err)
	require.NoError(t, f.db.Exec("INSERT INTO data_sources(id,tenant_id,knowledge_base_id,name,type,config,status,legacy_access_state) VALUES('d1-cross-managed',99,'public-kb','D1 actual selected source','feishu_drive','{}','active','active')").Error)
	require.NoError(t, f.db.Exec("UPDATE knowledges SET metadata=? WHERE id='public-doc'", `{"datasource_id":"d1-cross-managed"}`).Error)
	pool, err := f.db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	healthy, err := access.NewNativeWikiD1ForTest(f.db, ctx, "public-kb", []string{"public-doc"})
	require.NoError(t, err)
	require.NoError(t, healthy.Check())
	require.NoError(t, healthy.Complete())
	require.Equal(t, 1, healthy.OriginalObservedCount())
	require.Zero(t, pool.Stats().InUse)
	require.Positive(t, healthy.D1Result().Materials[types.NativeWikiNamespaceD1WholeKBDenied])
	require.NoError(t, f.db.Exec("UPDATE data_sources SET legacy_access_state='hold' WHERE id='d1-cross-managed'").Error)
	h, err := access.NewNativeWikiD1ForTest(f.db, ctx, "public-kb", []string{"public-doc"})
	require.NotNil(t, h)
	require.ErrorIs(t, err, types.ErrLegacySourceRestricted)
	require.Equal(t, 1, h.OriginalObservedCount(), "old actual observations are retained, no failed-phase merge")
	require.Positive(t, h.D1Result().Materials[types.NativeWikiNamespaceD1WholeKBDenied])
	require.True(t, h.Released())
	require.Zero(t, pool.Stats().InUse)
}

func TestD1ZeroWorkspaceWebTenantRefusesBeforeIO(t *testing.T) {
	for _, name := range []string{"non_web", "zero_caller_tenant"} {
		t.Run(name, func(t *testing.T) {
			f := n1Real(t, false)
			ctx := f.ctx
			if name == "non_web" {
				ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalAPITenant, ID: "99"})
			} else {
				ctx = context.WithValue(ctx, types.CallerContextKey, types.Caller{UserID: "B", Role: types.TenantRoleViewer})
			}
			require.Zero(t, types.WorkspaceWebReadTenant(ctx))
			var io atomic.Int32
			count := func(*gorm.DB) { io.Add(1) }
			require.NoError(t, f.db.Callback().Query().Before("gorm:query").Register("test:d1_nonweb_query", count))
			require.NoError(t, f.db.Callback().Row().Before("gorm:row").Register("test:d1_nonweb_row", count))
			require.NoError(t, f.db.Callback().Raw().Before("gorm:raw").Register("test:d1_nonweb_raw", count))
			h, err := access.NewNativeWikiD1ForTest(f.db, ctx, "public-kb", []string{"public-doc"})
			require.Nil(t, h)
			require.ErrorIs(t, err, types.ErrNativeWikiNamespaceN)
			require.Zero(t, io.Load())
			pool, err := f.db.DB()
			require.NoError(t, err)
			require.Zero(t, pool.Stats().InUse)
		})
	}
}
