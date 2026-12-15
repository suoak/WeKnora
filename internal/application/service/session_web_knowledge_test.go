package service

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Tencent/WeKnora/internal/agent/tools"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type webQAUser struct {
	interfaces.UserService
	user *types.User
}

func (s webQAUser) GetUserByID(context.Context, string) (*types.User, error) { return s.user, nil }

type webQAMembers struct{ interfaces.TenantMemberService }

func (s webQAMembers) GetMembership(_ context.Context, user string, tenant uint64) (*types.TenantMember, error) {
	if tenant == 0 || tenant > 3 {
		return nil, nil
	}
	return &types.TenantMember{
		UserID: user, TenantID: tenant,
		Role: types.TenantRoleViewer, Status: types.TenantMemberStatusActive,
	}, nil
}

func (s webQAMembers) ListByUser(ctx context.Context, user string) ([]*types.TenantMember, error) {
	var rows []*types.TenantMember
	for _, tenant := range []uint64{1, 2, 3} {
		row, _ := s.GetMembership(ctx, user, tenant)
		rows = append(rows, row)
	}
	return rows, nil
}

type webQATenants struct{ interfaces.TenantService }

func (webQATenants) GetTenantsByIDs(_ context.Context, ids []uint64) (map[uint64]*types.Tenant, error) {
	rows := map[uint64]*types.Tenant{}
	for _, id := range ids {
		rows[id] = &types.Tenant{ID: id, Status: "active"}
	}
	return rows, nil
}

type webQAKBs struct {
	interfaces.KnowledgeBaseService
	rows    map[string]*types.KnowledgeBase
	queried []uint64
}

func (s *webQAKBs) ListKnowledgeBasesByTenantID(_ context.Context, tenant uint64) ([]*types.KnowledgeBase, error) {
	s.queried = append(s.queried, tenant)
	var rows []*types.KnowledgeBase
	for _, kb := range s.rows {
		if kb.TenantID == tenant {
			rows = append(rows, kb)
		}
	}
	return rows, nil
}

func (s *webQAKBs) GetKnowledgeBaseByIDOnly(_ context.Context, id string) (*types.KnowledgeBase, error) {
	if row := s.rows[id]; row != nil {
		clone := *row
		return &clone, nil
	}
	return nil, access.ErrNotFound
}

type webQADocuments struct {
	interfaces.KnowledgeService
	rows map[string]*types.Knowledge
}

func (s *webQADocuments) GetKnowledgeByIDOnly(_ context.Context, id string) (*types.Knowledge, error) {
	if row := s.rows[id]; row != nil {
		clone := *row
		return &clone, nil
	}
	return nil, access.ErrNotFound
}

func (*webQADocuments) ListKnowledgeIDsByTagIDs(context.Context, uint64, string, []string) ([]string, error) {
	return []string{"a-denied"}, nil
}

type webQAPolicy map[string]access.WebDocumentSelection

func (webQAPolicy) CheckKnowledgeBaseRead(context.Context, types.Caller, *types.KnowledgeBase) error {
	return nil
}

func (p webQAPolicy) ResolveDocuments(_ context.Context, _ types.Caller,
	kb *types.KnowledgeBase,
) (access.WebDocumentSelection, error) {
	if selection, ok := p[kb.ID]; ok {
		return selection, nil
	}
	return access.WebDocumentSelection{Mode: access.WebDocumentsInherit}, nil
}

func webQAFixture(t *testing.T, selection *types.KnowledgeScope) (
	context.Context, *sessionService, *types.QARequest, *webQAKBs, *types.User,
) {
	t.Helper()
	require.NoError(t, types.LoadBuiltinAgentsConfig(filepath.Join("..", "..", "..", "config")))
	require.True(t, types.IsBuiltinAgentID(types.BuiltinSmartReasoningID))
	user := &types.User{ID: "web-user", IsActive: true}
	ctx := types.WithCaller(context.Background(), types.Caller{
		UserID: user.ID, TenantID: 1, Role: types.TenantRoleViewer,
	})
	ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: user.ID})
	ctx = types.WithExecutionTenant(ctx, 1)
	resolver := access.NewWebWorkspaceAccessResolver(webQAUser{user: user}, webQAMembers{}, webQATenants{})
	ws, err := resolver.Resolve(ctx, selection)
	require.NoError(t, err)
	ctx, err = ws.Context(ctx)
	require.NoError(t, err)
	kbs := &webQAKBs{rows: map[string]*types.KnowledgeBase{
		"a": {ID: "a", TenantID: 1}, "b": {ID: "b", TenantID: 2},
		"c": {ID: "c", TenantID: 3}, "d": {ID: "d", TenantID: 4},
	}}
	for _, kb := range kbs.rows {
		// Match repository-loaded document KBs: NULL indexing_strategy scans
		// into vector+keyword defaults, rather than an unconfigured zero struct.
		kb.Type = types.KnowledgeBaseTypeDocument
		kb.IndexingStrategy = types.DefaultIndexingStrategy()
	}
	documents := &webQADocuments{rows: map[string]*types.Knowledge{
		"a-allowed": {ID: "a-allowed", TenantID: 1, KnowledgeBaseID: "a"},
		"a-denied":  {ID: "a-denied", TenantID: 1, KnowledgeBaseID: "a"},
		"d-secret":  {ID: "d-secret", TenantID: 4, KnowledgeBaseID: "d"},
	}}
	svc := &sessionService{knowledgeBaseService: kbs, knowledgeService: documents}
	req := &types.QARequest{Session: &types.Session{TenantID: 1}, CustomAgent: &types.CustomAgent{
		ID: types.BuiltinSmartReasoningID, TenantID: 1,
		Config: types.CustomAgentConfig{KBSelectionMode: "all", AllowedTools: []string{tools.ToolSearchKnowledge}},
	}}
	return ctx, svc, req, kbs, user
}

func TestPrepareWebKnowledgeQAScopeAndForgery(t *testing.T) {
	ctx, svc, req, kbs, _ := webQAFixture(t, &types.KnowledgeScope{
		Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces,
	})
	scoped, err := svc.prepareWebKnowledgeQA(ctx, req)
	require.NoError(t, err)
	ids, docs, err := svc.resolveKnowledgeBases(scoped, req)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"a", "b", "c"}, ids)
	require.Empty(t, docs)
	require.ElementsMatch(t, []uint64{1, 2, 3}, kbs.queried)
	targets, err := svc.buildSearchTargets(scoped, 1, ids, docs, nil)
	require.NoError(t, err)
	require.Len(t, targets, 3)
	require.Equal(t, uint64(2), targets.GetTenantIDForKB("b"))
	require.False(t, targets.ContainsKB("d"))
	require.Equal(t, uint64(1), types.CallerFromContext(scoped).TenantID)

	req.KnowledgeBaseIDs = []string{"d"}
	_, err = svc.prepareWebKnowledgeQA(ctx, req)
	require.ErrorIs(t, err, access.ErrForbidden)
	req.KnowledgeBaseIDs = nil
	req.KnowledgeIDs = []string{"d-secret"}
	_, err = svc.prepareWebKnowledgeQA(ctx, req)
	require.ErrorIs(t, err, access.ErrForbidden)
}

func TestPrepareWebKnowledgeQARequiresServerAdmissionProof(t *testing.T) {
	ctx, svc, req, _, _ := webQAFixture(t, &types.KnowledgeScope{
		Mode: types.KnowledgeScopeModeSelected, TenantIDs: []uint64{2},
	})
	req.KnowledgeScope = &types.KnowledgeScope{Mode: types.KnowledgeScopeModeSelected, TenantIDs: []uint64{2}}
	_, err := svc.prepareWebKnowledgeQA(ctx, req)
	require.ErrorIs(t, err, access.ErrForbidden, "JSON scope alone is not admission proof")
	req.KnowledgeScopeAdmitted = true
	_, err = svc.prepareWebKnowledgeQA(context.Background(), req)
	require.ErrorIs(t, err, access.ErrForbidden, "a copied boolean without the server grant is not proof")
	_, err = svc.prepareWebKnowledgeQA(ctx, req)
	require.NoError(t, err)
	req.KnowledgeScope.TenantIDs = []uint64{4}
	_, err = svc.prepareWebKnowledgeQA(ctx, req)
	require.ErrorIs(t, err, access.ErrForbidden, "request changes cannot widen an admitted scope")
	legacy := context.Background()
	unchanged, err := (&sessionService{}).prepareWebKnowledgeQA(legacy, &types.QARequest{})
	require.NoError(t, err)
	require.Equal(t, legacy, unchanged)
}

func TestPrepareWebKnowledgeQABindsLiveEvidenceProvider(t *testing.T) {
	ctx, svc, req, _, user := webQAFixture(t, &types.KnowledgeScope{Mode: types.KnowledgeScopeModeCurrentWorkspace})
	var provider types.KnowledgeEvidenceProvider
	req.BindKnowledgeEvidence = func(bound types.KnowledgeEvidenceProvider) { provider = bound }
	_, err := svc.prepareWebKnowledgeQA(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, provider)
	evidence, err := provider(ctx)
	require.NoError(t, err)
	require.NotNil(t, evidence)
	require.Empty(t, evidence)
	user.IsActive = false
	_, err = provider(ctx)
	require.ErrorIs(t, err, access.ErrForbidden)
	user.IsActive = true
	provider = nil
	req.KnowledgeIDs = []string{"a-denied"}
	svc.webKnowledgePolicy = webQAPolicy{"a": {Mode: access.WebDocumentsNone}}
	_, err = svc.prepareWebKnowledgeQA(ctx, req)
	require.ErrorIs(t, err, access.ErrForbidden)
	require.Nil(t, provider, "failed document admission must not install a verified-empty provider")
}

func TestPrepareWebKnowledgeQACustomAgentIntersection(t *testing.T) {
	ctx, svc, req, _, _ := webQAFixture(t, &types.KnowledgeScope{
		Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces,
	})
	req.CustomAgent.ID = "custom-agent"
	scoped, err := svc.prepareWebKnowledgeQA(ctx, req)
	require.NoError(t, err)
	ids, _, err := svc.resolveKnowledgeBases(scoped, req)
	require.NoError(t, err)
	require.Equal(t, []string{"a"}, ids, "custom all keeps its owner workspace boundary")
	req.CustomAgent.Config.KBSelectionMode = "selected"
	req.CustomAgent.Config.KnowledgeBases = []string{"b"}
	scoped, err = svc.prepareWebKnowledgeQA(ctx, req)
	require.NoError(t, err)
	ids, _, err = svc.resolveKnowledgeBases(scoped, req)
	require.NoError(t, err)
	require.Equal(t, []string{"b"}, ids)
}

func TestPrepareWebKnowledgeQACurrentAgentOwnerOutsideSearchSelection(t *testing.T) {
	ctx, svc, req, _, _ := webQAFixture(t, &types.KnowledgeScope{
		Mode: types.KnowledgeScopeModeSelected, TenantIDs: []uint64{2},
	})
	req.CustomAgent.ID = "custom-agent"
	req.CustomAgent.Config.KBSelectionMode = "selected"
	req.CustomAgent.Config.KnowledgeBases = []string{"b"}
	scoped, err := svc.prepareWebKnowledgeQA(ctx, req)
	require.NoError(t, err)
	ids, _, err := svc.resolveKnowledgeBases(scoped, req)
	require.NoError(t, err)
	require.Equal(t, []string{"b"}, ids)
	require.Equal(t, uint64(1), types.CallerFromContext(scoped).TenantID)
	req.CustomAgent.TenantID = 4
	_, err = svc.prepareWebKnowledgeQA(ctx, req)
	require.ErrorIs(t, err, access.ErrForbidden)
}

func TestWebSearchTargetsDocumentACLAndEmptyIntersection(t *testing.T) {
	ctx, svc, req, _, _ := webQAFixture(t, &types.KnowledgeScope{
		Mode: types.KnowledgeScopeModeCurrentWorkspace,
	})
	policy := webQAPolicy{"a": {Mode: access.WebDocumentsSelected, IDs: []string{"a-allowed"}}}
	svc.webKnowledgePolicy = policy
	scoped, err := svc.prepareWebKnowledgeQA(ctx, req)
	require.NoError(t, err)
	targets, err := svc.buildSearchTargets(scoped, 1, []string{"a"}, nil, nil)
	require.NoError(t, err)
	require.Len(t, targets, 1)
	require.Equal(t, types.SearchTargetTypeKnowledge, targets[0].Type)
	require.Equal(t, []string{"a-allowed"}, targets[0].KnowledgeIDs)
	targets, err = svc.buildSearchTargets(scoped, 1, []string{"a"}, nil,
		[]types.TagScope{{KnowledgeBaseID: "a", TagIDs: []string{"denied-tag"}}})
	require.NoError(t, err)
	require.Empty(t, targets, "an empty ACL/tag intersection must not become whole-KB search")
	policy["a"] = access.WebDocumentSelection{Mode: access.WebDocumentsSelected}
	targets, err = svc.buildSearchTargets(scoped, 1, []string{"a"}, nil, nil)
	require.NoError(t, err)
	require.Empty(t, targets)
}

type webQAGuardChat struct {
	calls int
	hook  func()
}

func (*webQAGuardChat) GetModelName() string { return "original-model" }
func (*webQAGuardChat) GetModelID() string   { return "original-model-id" }
func (c *webQAGuardChat) Chat(context.Context, []chat.Message, *chat.ChatOptions) (*types.ChatResponse, error) {
	c.calls++
	c.hook()
	return &types.ChatResponse{}, nil
}

func (c *webQAGuardChat) ChatStream(context.Context, []chat.Message, *chat.ChatOptions) (
	<-chan types.StreamResponse, error,
) {
	c.calls++
	c.hook()
	stream := make(chan types.StreamResponse, 1)
	stream <- types.StreamResponse{Content: "must-not-leak"}
	close(stream)
	return stream, nil
}

func TestWebKnowledgeModelGuardRevocation(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		t.Run(map[bool]string{false: "chat", true: "stream"}[streaming], func(t *testing.T) {
			ctx, svc, req, _, user := webQAFixture(t, &types.KnowledgeScope{
				Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces,
			})
			scoped, err := svc.prepareWebKnowledgeQA(ctx, req)
			require.NoError(t, err)
			provider := &webQAGuardChat{hook: func() { user.IsActive = false }}
			guard := &webKnowledgeGuardedChat{inner: provider}
			require.Equal(t, "original-model-id", guard.GetModelID())
			if streaming {
				stream, err := guard.ChatStream(scoped, nil, nil)
				require.NoError(t, err)
				for chunk := range stream {
					require.NotContains(t, chunk.Content, "must-not-leak")
					require.Equal(t, types.ResponseTypeError, chunk.ResponseType)
				}
			} else {
				result, err := guard.Chat(scoped, nil, nil)
				require.Nil(t, result)
				require.ErrorIs(t, err, access.ErrForbidden)
			}
			require.Equal(t, 1, provider.calls)
			_, err = guard.Chat(scoped, nil, nil)
			require.ErrorIs(t, err, access.ErrForbidden)
			require.Equal(t, 1, provider.calls, "a disabled user must not cause another model request")
		})
	}
}
