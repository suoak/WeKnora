package access_test

import (
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestD1BasicThreeOwnedLifetimesTransport(t *testing.T) {
	f := n1Real(t, true)
	pool, err := f.db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	result, err := access.RunNativeD1BasicLifetimesForTest(f.db, f.ctx, "public-kb")
	require.NoError(t, err)
	require.Equal(t, uint8(3), result.Lifetimes)
	require.Equal(t, uint64(24), result.Queries, "six profiles plus three headers/material pairs per phase")
	require.Positive(t, result.Rows)
	require.Positive(t, result.Raw)
	t.Logf("BASIC-LIFETIME ONLY queries=%d reserved_rows=%d raw_reservation=%d", result.Queries, result.Rows, result.Raw)
}

func TestD1BasicSwappedFreshScopeRefusesBeforeData(t *testing.T) {
	f := n1Real(t, true)
	pool, err := f.db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	result, err := access.RunNativeD1SwappedFreshScopeForTest(f.db, f.ctx, "public-kb")
	require.Error(t, err)
	require.Equal(t, uint8(3), result.Lifetimes)
	require.Equal(t, uint64(18), result.Queries, "fresh profile ran, then identity refusal preceded any fresh data SQL")
}

func TestD1KBThreeOwnedLifetimesTransport(t *testing.T) {
	f := n1Real(t, true)
	var clocks, additions int64
	require.NoError(t, f.db.Raw("SELECT COUNT(*) FROM knowledge_base_content_clocks WHERE knowledge_base_id='public-kb'").Scan(&clocks).Error)
	require.NoError(t, f.db.Raw("SELECT COUNT(*) FROM knowledges WHERE knowledge_base_id='public-kb' AND tenant_id=99 AND deleted_at IS NULL AND COALESCE(channel,'')<>'feishu_personal'").Scan(&additions).Error)
	// Migration003060's real ordinary-document insert trigger creates this
	// semantic clock. The latest-addition relation contains live ordinary docs.
	require.Equal(t, int64(1), clocks)
	require.Positive(t, additions)
	pool, err := f.db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	result, err := access.RunNativeD1KBLifetimesForTest(f.db, f.ctx, "public-kb")
	t.Logf("KB-LIFETIME ONLY queries=%d reserved_rows=%d raw_reservation=%d lifetimes=%d", result.Queries, result.Rows, result.Raw, result.Lifetimes)
	require.NoError(t, err)
	require.Equal(t, uint8(3), result.Lifetimes)
	require.Equal(t, uint64(72), result.Queries)
	assertD1KBMeasuredKinds(t, result, false)
}

func assertD1KBMeasuredKinds(t *testing.T, r access.NativeD1BasicLifetimeResultForTest, empty bool) {
	t.Helper()
	require.Equal(t, r.Queries, r.DriverQueries)
	require.Equal(t, r.DriverQueries, r.RegisteredRows)
	require.Equal(t, uint64(3), r.Profiles[types.NativeWikiNamespaceD1ProfileEncoding])
	require.Equal(t, uint64(3), r.Profiles[types.NativeWikiNamespaceD1ProfileOctetLength])
	require.Equal(t, uint64(3), r.Headers[types.NativeWikiNamespaceD1KnowledgeBase])
	require.Equal(t, uint64(18), r.Headers[types.NativeWikiNamespaceD1PrivateOwner])
	require.Equal(t, uint64(9), r.ZeroFences[types.NativeWikiNamespaceD1PrivateOwner])
	require.Equal(t, uint64(3), r.Materials[types.NativeWikiNamespaceD1KnowledgeBase])
	require.Equal(t, uint64(9), r.Materials[types.NativeWikiNamespaceD1PrivateOwner])
	require.Equal(t, uint64(6), r.Materials[types.NativeWikiNamespaceD1Evaluation])
	require.Equal(t, uint64(3), r.Materials[types.NativeWikiNamespaceD1LocalAlive])
	for _, kind := range []types.NativeWikiNamespaceD1Kind{types.NativeWikiNamespaceD1User, types.NativeWikiNamespaceD1MemberGet, types.NativeWikiNamespaceD1Tenants} {
		require.Equal(t, uint64(3), r.Headers[kind])
		require.Equal(t, uint64(3), r.Materials[kind])
	}
	for _, kind := range []types.NativeWikiNamespaceD1Kind{types.NativeWikiNamespaceD1KnowledgeBaseClock, types.NativeWikiNamespaceD1KnowledgeBaseAddition} {
		if empty {
			require.Equal(t, uint64(6), r.Headers[kind])
			require.Equal(t, uint64(3), r.ZeroFences[kind])
		} else {
			require.Equal(t, uint64(3), r.Headers[kind])
			require.Zero(t, r.ZeroFences[kind])
		}
	}
	var total uint64
	for i := range r.Headers {
		total += r.Headers[i] + r.Materials[i] + r.Profiles[i]
	}
	require.Equal(t, r.Queries, total)
	t.Logf("profiles=%v headers=%v zero_fences=%v material_guards=%v driver=%d registered=%d", r.Profiles, r.Headers, r.ZeroFences, r.Materials, r.DriverQueries, r.RegisteredRows)
}

func TestD1KBEmptyOrdinaryClockSources(t *testing.T) {
	f := n1Real(t, true)
	const id = "d1-empty-ordinary-kb"
	// An ordinary empty KB has no semantic content event and no document
	// addition. Use normal persisted data; no clock/receipt is manufactured.
	require.NoError(t, f.db.Exec("INSERT INTO knowledge_bases(id,name,tenant_id,embedding_model_id,summary_model_id,type) VALUES(?,?,99,'synthetic','synthetic','document')", id, id).Error)
	var clocks, docs int64
	require.NoError(t, f.db.Raw("SELECT COUNT(*) FROM knowledge_base_content_clocks WHERE knowledge_base_id=?", id).Scan(&clocks).Error)
	require.NoError(t, f.db.Raw("SELECT COUNT(*) FROM knowledges WHERE knowledge_base_id=?", id).Scan(&docs).Error)
	require.Zero(t, clocks)
	require.Zero(t, docs)
	kb, err := f.kbs.GetKnowledgeBaseByIDOnly(f.ctx, id)
	require.NoError(t, err)
	workspace, err := access.WebWorkspaceAccessFromContext(f.ctx)
	require.NoError(t, err)
	scope, err := access.NewWebKnowledgeReadScope(f.ctx, workspace, []*types.KnowledgeBase{kb}, f.kbs, nil, f.documents)
	require.NoError(t, err)
	ctx, err := scope.Context(f.ctx)
	require.NoError(t, err)
	pool, err := f.db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	result, err := access.RunNativeD1KBLifetimesForTest(f.db, ctx, id)
	t.Logf("EMPTY-KB LIFETIME ONLY queries=%d rows=%d bytes=%d", result.Queries, result.Rows, result.Raw)
	require.NoError(t, err)
	require.Equal(t, uint64(78), result.Queries)
	require.Equal(t, uint8(3), result.Lifetimes)
	assertD1KBMeasuredKinds(t, result, true)
}
