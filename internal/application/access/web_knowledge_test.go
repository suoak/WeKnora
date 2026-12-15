package access

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type webKBLookup map[string]*types.KnowledgeBase

func (m webKBLookup) GetKnowledgeBaseByIDOnly(_ context.Context, id string) (*types.KnowledgeBase, error) {
	if kb := m[id]; kb != nil {
		kbCopy := *kb
		return &kbCopy, nil
	}
	return nil, ErrNotFound
}

type webTestPolicy struct {
	selection WebDocumentSelection
	err       error
}

func (p *webTestPolicy) CheckKnowledgeBaseRead(context.Context, types.Caller, *types.KnowledgeBase) error {
	return p.err
}

func (p *webTestPolicy) ResolveDocuments(context.Context, types.Caller,
	*types.KnowledgeBase,
) (WebDocumentSelection, error) {
	return p.selection, p.err
}

func TestWebKnowledgeReadScopeAuthorizationAndDetach(t *testing.T) {
	resolver, _, members, _ := newWebWorkspaceFixture()
	ctx := webUserContext("user-a", 1, types.TenantRoleAdmin)
	ws, err := resolver.Resolve(ctx, &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces})
	require.NoError(t, err)
	ctx, err = ws.Context(ctx)
	require.NoError(t, err)
	lookup := webKBLookup{"kb-b": {ID: "kb-b", TenantID: 2}, "kb-d": {ID: "kb-d", TenantID: 4}}
	_, err = NewWebKnowledgeReadScope(ctx, ws, []*types.KnowledgeBase{lookup["kb-d"]}, lookup, nil)
	require.ErrorIs(t, err, ErrForbidden)
	scope, err := NewWebKnowledgeReadScope(ctx, ws, []*types.KnowledgeBase{lookup["kb-b"]}, lookup, nil)
	require.NoError(t, err)
	ctx, err = scope.Context(ctx)
	require.NoError(t, err)
	for _, detached := range []context.Context{logger.CloneContext(ctx), logger.CloneContextWithoutTrace(ctx)} {
		loaded, strict, err := WebKnowledgeReadScopeFromContext(detached)
		require.True(t, strict)
		require.NoError(t, err)
		require.Same(t, scope, loaded)
		require.NoError(t, loaded.CheckKnowledgeBase(detached, "kb-b", 2))
		require.Equal(t, uint64(1), types.CallerFromContext(detached).TenantID)
		permissions := NewKBPermissions(detached, &shareLookup{permission: types.OrgRoleAdmin})
		allowed, err := permissions.Check("kb-b", 2, types.OrgRoleViewer)
		require.NoError(t, err)
		require.True(t, allowed)
		allowed, _ = permissions.Check("kb-b", 2, types.OrgRoleEditor)
		require.False(t, allowed)
		allowed, _ = permissions.Check("kb-d", 4, types.OrgRoleViewer)
		require.False(t, allowed, "an org share must not expand the strict Web scope")
	}
	lookup["kb-b"].PrivateOwnerID = "another-user"
	require.ErrorIs(t, scope.CheckKnowledgeBase(ctx, "kb-b", 2), ErrForbidden)
	lookup["kb-b"].PrivateOwnerID = ""
	for _, member := range members.members["user-a"] {
		if member.TenantID == 2 {
			member.Status = types.TenantMemberStatusSuspended
		}
	}
	require.ErrorIs(t, scope.CheckKnowledgeBase(ctx, "kb-b", 2), ErrForbidden)
}

func TestWebKnowledgeReadScopeDocumentACLAndEmptySet(t *testing.T) {
	resolver, _, members, _ := newWebWorkspaceFixture()
	members.members["user-a"][0].Role = types.TenantRoleViewer
	ctx := webUserContext("user-a", 1, types.TenantRoleViewer)
	ws, err := resolver.Resolve(ctx, &types.KnowledgeScope{Mode: types.KnowledgeScopeModeCurrentWorkspace})
	require.NoError(t, err)
	lookup := webKBLookup{"kb": {ID: "kb", TenantID: 1}}
	policy := &webTestPolicy{selection: WebDocumentSelection{Mode: WebDocumentsSelected, IDs: []string{"allowed"}}}
	scope, err := NewWebKnowledgeReadScope(ctx, ws, []*types.KnowledgeBase{lookup["kb"]}, lookup, policy)
	require.NoError(t, err)
	allowed := &types.Knowledge{ID: "allowed", KnowledgeBaseID: "kb", TenantID: 1}
	require.NoError(t, scope.CheckDocument(ctx, allowed))
	denied := &types.Knowledge{ID: "denied", KnowledgeBaseID: "kb", TenantID: 1}
	foreign := &types.Knowledge{ID: "allowed", KnowledgeBaseID: "kb", TenantID: 4}
	require.ErrorIs(t, scope.CheckDocument(ctx, denied), ErrForbidden)
	require.ErrorIs(t, scope.CheckDocument(ctx, foreign), ErrForbidden)
	policy.selection.IDs = nil
	selection, err := scope.Documents(ctx, "kb", 1)
	require.NoError(t, err)
	require.Equal(t, WebDocumentsNone, selection.Mode)
	require.ErrorIs(t, scope.CheckDocument(ctx, allowed), ErrForbidden)
	policy.selection = WebDocumentSelection{Mode: ""}
	_, err = scope.Documents(ctx, "kb", 1)
	require.ErrorIs(t, err, ErrForbidden)
	policy.err = errors.New("policy unavailable")
	require.ErrorIs(t, scope.CheckDocument(ctx, allowed), policy.err)
}

func TestWebKnowledgeReadScopeMalformedContextCannotFallBack(t *testing.T) {
	ctx := webUserContext("user-a", 1, types.TenantRoleAdmin)
	ctx = context.WithValue(ctx, types.WebWorkspaceAccessContextKey, "forged")
	_, strict, err := WebKnowledgeReadScopeFromContext(ctx)
	require.True(t, strict)
	require.ErrorIs(t, err, ErrForbidden)
	permissions := NewKBPermissions(ctx, &shareLookup{permission: types.OrgRoleAdmin})
	allowed, err := permissions.Check("own-kb", 1, types.OrgRoleViewer)
	require.False(t, allowed)
	require.ErrorIs(t, err, ErrForbidden)
}

func TestWebKnowledgeCoverageFailureRemainsIncomplete(t *testing.T) {
	resolver, _, members, _ := newWebWorkspaceFixture()
	members.members["user-a"][0].Role = types.TenantRoleViewer
	ctx := webUserContext("user-a", 1, types.TenantRoleViewer)
	ws, err := resolver.Resolve(ctx, &types.KnowledgeScope{Mode: types.KnowledgeScopeModeCurrentWorkspace})
	require.NoError(t, err)
	scope, err := NewWebKnowledgeReadScope(ctx, ws, nil, webKBLookup{}, nil)
	require.NoError(t, err)
	require.NoError(t, scope.ValidateOutput(ctx))
	ctx, err = scope.Context(ctx)
	require.NoError(t, err)
	scope.RecordCoverageFailure()
	require.ErrorIs(t, scope.ValidateOutput(ctx), ErrWebKnowledgeCoverageIncomplete)
	detached, strict, err := WebKnowledgeReadScopeFromContext(logger.CloneContext(ctx))
	require.True(t, strict)
	require.NoError(t, err)
	require.ErrorIs(t, detached.ValidateOutput(ctx), ErrWebKnowledgeCoverageIncomplete)
}

func TestWebKnowledgeSourceMetadataUsesLiveAuthorizedOwner(t *testing.T) {
	resolver, _, members, _ := newWebWorkspaceFixture()
	ctx := webUserContext("user-a", 1, types.TenantRoleAdmin)
	ws, err := resolver.Resolve(ctx, &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces})
	require.NoError(t, err)
	kb := &types.KnowledgeBase{ID: "b", TenantID: 2, Name: "Controlled knowledge B"}
	scope, err := NewWebKnowledgeReadScope(ctx, ws, []*types.KnowledgeBase{kb}, webKBLookup{kb.ID: kb}, nil)
	require.NoError(t, err)
	metadata, err := scope.SourceMetadata(ctx, kb.ID)
	require.NoError(t, err)
	require.Equal(t, map[string]string{
		"tenant_id": "2", "workspace_name": "Workspace B",
		"knowledge_base_name": kb.Name,
	}, metadata)
	metadata, err = scope.SourceMetadata(ctx, "d-public")
	require.ErrorIs(t, err, ErrForbidden)
	require.Nil(t, metadata)
	for _, member := range members.members["user-a"] {
		if member.TenantID == 2 {
			member.Status = types.TenantMemberStatusSuspended
		}
	}
	metadata, err = scope.SourceMetadata(ctx, kb.ID)
	require.ErrorIs(t, err, ErrForbidden)
	require.Nil(t, metadata)
}

func TestWebKnowledgeDocumentGrantAdditionsDoNotWidenRound(t *testing.T) {
	resolver, _, _, _ := newWebWorkspaceFixture()
	ctx := webUserContext("user-a", 1, types.TenantRoleAdmin)
	ws, err := resolver.Resolve(ctx, &types.KnowledgeScope{Mode: types.KnowledgeScopeModeCurrentWorkspace})
	require.NoError(t, err)
	kb := &types.KnowledgeBase{ID: "a", TenantID: 1}
	lookup := webKBLookup{kb.ID: kb}
	policy := &webTestPolicy{selection: WebDocumentSelection{Mode: WebDocumentsSelected, IDs: []string{"original"}}}
	scope, err := NewWebKnowledgeReadScope(ctx, ws, []*types.KnowledgeBase{kb}, lookup, policy)
	require.NoError(t, err)
	for _, fresh := range []WebDocumentSelection{
		{Mode: WebDocumentsInherit},
		{Mode: WebDocumentsSelected, IDs: []string{"added", "original"}},
	} {
		policy.selection = fresh
		selection, err := scope.Documents(ctx, kb.ID, kb.TenantID)
		require.NoError(t, err)
		require.Equal(t, WebDocumentsSelected, selection.Mode)
		require.Equal(t, []string{"original"}, selection.IDs)
		require.NoError(t, scope.ValidateOutput(ctx))
	}
	policy.selection = WebDocumentSelection{Mode: WebDocumentsSelected, IDs: []string{"added"}}
	require.ErrorIs(t, scope.ValidateOutput(ctx), ErrForbidden, "removing an original grant invalidates output")
	policy.selection = WebDocumentSelection{Mode: WebDocumentsNone}
	empty, err := NewWebKnowledgeReadScope(ctx, ws, []*types.KnowledgeBase{kb}, lookup, policy)
	require.NoError(t, err)
	policy.selection = WebDocumentSelection{Mode: WebDocumentsInherit}
	selection, err := empty.Documents(ctx, kb.ID, kb.TenantID)
	require.NoError(t, err)
	require.Equal(t, WebDocumentsNone, selection.Mode)
	require.Empty(t, selection.IDs)
	require.NoError(t, empty.ValidateOutput(ctx))
}

func TestWebKnowledgeEvidenceSnapshotIncludesUncitedSourcesAndVersions(t *testing.T) {
	resolver, _, _, _ := newWebWorkspaceFixture()
	ctx := webUserContext("user-a", 1, types.TenantRoleAdmin)
	ws, err := resolver.Resolve(ctx, &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces})
	require.NoError(t, err)
	kbs := webKBLookup{"a": {ID: "a", TenantID: 1}, "b": {ID: "b", TenantID: 2}}
	documents := webGraphDocuments{
		"a-doc": {ID: "a-doc", KnowledgeBaseID: "a", TenantID: 1, UpdatedAt: time.Unix(100, 0)},
		"b-doc": {ID: "b-doc", KnowledgeBaseID: "b", TenantID: 2, UpdatedAt: time.Unix(200, 0)},
	}
	scope, err := NewWebKnowledgeReadScope(ctx, ws, []*types.KnowledgeBase{kbs["a"], kbs["b"]}, kbs, nil, documents)
	require.NoError(t, err)
	// The model may cite only A; the round still observed and depended on B.
	for _, document := range documents {
		require.NoError(t, scope.CheckDocument(ctx, document))
	}
	evidence, err := scope.EvidenceSnapshot(ctx)
	require.NoError(t, err)
	require.Len(t, evidence, 2)
	require.NoError(t, scope.CheckEvidence(ctx, true, evidence))
	require.ErrorIs(t, scope.CheckEvidence(ctx, false, evidence), ErrForbidden)
	require.ErrorIs(t, scope.CheckEvidence(ctx, true, types.References{{KnowledgeID: "a-doc"}}), ErrForbidden)
	require.Equal(t, "a-doc", evidence[0].KnowledgeID)
	require.Equal(t, "b-doc", evidence[1].KnowledgeID)
	scoped, err := scope.Context(ctx)
	require.NoError(t, err)
	message := &types.Message{Role: "assistant", IsCompleted: true, ExecutionContext: types.MessageExecutionContext{
		KnowledgeScope:    &types.KnowledgeScope{Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces},
		KnowledgeEvidence: evidence, KnowledgeEvidenceVerified: true,
	}}
	require.NoError(t, CheckWebHistoryMessage(scoped, message))
	message.KnowledgeReferences = types.References{{KnowledgeID: "a-doc", KnowledgeBaseID: "a"}}
	require.NoError(t, CheckWebHistoryMessage(scoped, message))
	message.KnowledgeReferences[0].CitationSources = []*types.SearchResult{{
		KnowledgeID: "not-in-evidence", KnowledgeBaseID: "b",
	}}
	require.ErrorIs(t, CheckWebHistoryMessage(scoped, message), ErrForbidden,
		"a nested history citation must belong to the persisted full source closure")
	message.KnowledgeReferences = nil
	require.ErrorIs(t, CheckWebHistoryMessage(context.Background(), message), ErrForbidden,
		"a nil-scope legacy entry must not replay a scoped answer")
	message.ExecutionContext.KnowledgeEvidenceVerified = false
	require.ErrorIs(t, CheckWebHistoryMessage(scoped, message), ErrForbidden)
	message.ExecutionContext.KnowledgeEvidenceVerified = true
	message.IsCompleted = false
	require.ErrorIs(t, CheckWebHistoryMessage(scoped, message), ErrForbidden)
	message.IsCompleted = true
	require.ErrorIs(t, CheckWebHistoryMessage(scoped, &types.Message{Role: "assistant"}), ErrForbidden)
	require.NoError(t, CheckWebHistoryMessage(context.Background(), &types.Message{Role: "assistant"}))
	for _, source := range evidence {
		require.Empty(t, source.Content)
		require.Empty(t, source.ImageInfo)
		require.NotEmpty(t, source.Metadata["web_source_updated_at"])
	}
	documents["b-doc"].UpdatedAt = documents["b-doc"].UpdatedAt.Add(time.Second)
	fresh, err := NewWebKnowledgeReadScope(ctx, ws, []*types.KnowledgeBase{kbs["a"], kbs["b"]}, kbs, nil, documents)
	require.NoError(t, err)
	require.ErrorIs(t, fresh.CheckReferences(ctx, evidence), ErrForbidden, "old evidence versions cannot be replayed")
	freshCtx, err := fresh.Context(ctx)
	require.NoError(t, err)
	require.ErrorIs(t, CheckWebHistoryMessage(freshCtx, message), ErrForbidden,
		"an uncited source version change invalidates the whole historical answer")
	empty, err := NewWebKnowledgeReadScope(ctx, ws, nil, kbs, nil, documents)
	require.NoError(t, err)
	zeroEvidence, err := empty.EvidenceSnapshot(ctx)
	require.NoError(t, err)
	require.NotNil(t, zeroEvidence, "a proven empty closure differs from missing proof")
	require.Empty(t, zeroEvidence)
	require.NoError(t, empty.CheckEvidence(ctx, true, zeroEvidence))
	require.ErrorIs(t, empty.CheckEvidence(ctx, false, zeroEvidence), ErrForbidden)
}
