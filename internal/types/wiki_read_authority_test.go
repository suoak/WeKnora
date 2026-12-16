package types

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWikiReadSharedScopeIdentityPreservesMapAndNilDistinctions(t *testing.T) {
	for _, scope := range []SharedAgentKBScope{
		{tenantID: 1, ids: []string{"a"}, selected: map[string]struct{}{}},
		{tenantID: 1, ids: []string{"a"}, selected: map[string]struct{}{"b": {}}},
		{tenantID: 1, ids: []string{"a", "a"}, selected: map[string]struct{}{"a": {}, "b": {}}},
		{tenantID: 1, all: true, selected: map[string]struct{}{}},
		{tenantID: 0, ids: []string{"a"}, selected: map[string]struct{}{"a": {}}},
	} {
		_, err := scope.WikiReadIdentity()
		require.Error(t, err)
	}
	a, err := (SharedAgentKBScope{tenantID: 1}).WikiReadIdentity()
	require.NoError(t, err)
	b, err := (SharedAgentKBScope{tenantID: 1, selected: map[string]struct{}{}}).WikiReadIdentity()
	require.NoError(t, err)
	require.NotEqual(t, a.SelectionNil, b.SelectionNil)
	c, err := (SharedAgentKBScope{tenantID: 1, selected: map[string]struct{}{}, ids: []string{}}).WikiReadIdentity()
	require.NoError(t, err)
	require.NotEqual(t, b.IDsNil, c.IDsNil)
}

func TestWikiReadAuthorityCopiesRawKeyValuesAndBindsBypassKeys(t *testing.T) {
	ctx := WithCaller(context.Background(), Caller{TenantID: 1, UserID: "reader", Role: TenantRoleViewer})
	key := TenantAPIKeyScope{KeyID: 1, ScopeType: "RAW_UNNORMALIZED", KnowledgeBaseIDs: StringArray{"a", "b"}}
	ctx = context.WithValue(ctx, TenantAPIKeyScopeContextKey, key)
	identity, err := CaptureWikiReadAuthority(ctx, nil)
	require.NoError(t, err)
	require.True(t, identity.Matches(ctx))
	key.KnowledgeBaseIDs[0] = "changed"
	require.False(t, identity.Matches(ctx), "snapshot must not alias the raw API-key slice")
	base := WithCaller(context.Background(), Caller{TenantID: 1, UserID: "reader", Role: TenantRoleViewer})
	identity, err = CaptureWikiReadAuthority(base, nil)
	require.NoError(t, err)
	for _, changed := range []context.Context{
		context.WithValue(base, TenantRoleContextKey, TenantRoleAdmin),
		context.WithValue(base, SystemAdminContextKey, true),
		WithLocalSourceContentRead(base), WithSyncExecution(base, SyncExecution{TenantID: 1, Generation: 1}),
		WithLegacyWikiCleanup(base, 1, "kb"), WithEvaluationCorpusAccess(base, 1, "kb"),
		context.WithValue(base, KBGrantsContextKey, []string{"untrusted"}),
		context.WithValue(base, SharedAgentGrantContextKey, "untrusted"),
		context.WithValue(base, exactDocumentScopeKey{}, ExactDocumentScope{}),
		context.WithValue(base, ordinaryTaskReadKey{}, ordinaryTaskRead{}),
	} {
		require.False(t, identity.Matches(changed))
	}
}
