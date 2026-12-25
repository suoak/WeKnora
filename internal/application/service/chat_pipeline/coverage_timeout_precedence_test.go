package chatpipeline

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

type strictSearchUserLookup struct {
	user *types.User
}

func (l *strictSearchUserLookup) GetUserByID(context.Context, string) (*types.User, error) {
	return l.user, nil
}

func (l *strictSearchUserLookup) member(user string) *types.TenantMember {
	return &types.TenantMember{
		UserID: user, TenantID: 1, Role: types.TenantRoleViewer, Status: types.TenantMemberStatusActive,
	}
}

func (l *strictSearchUserLookup) GetMembership(
	_ context.Context, user string, tenant uint64,
) (*types.TenantMember, error) {
	if tenant != 1 {
		return nil, nil
	}
	return l.member(user), nil
}

func (l *strictSearchUserLookup) ListByUser(context.Context, string) ([]*types.TenantMember, error) {
	return []*types.TenantMember{l.member(l.user.ID)}, nil
}

func (l *strictSearchUserLookup) GetTenantsByIDs(_ context.Context, ids []uint64) (map[uint64]*types.Tenant, error) {
	out := map[uint64]*types.Tenant{}
	for _, id := range ids {
		out[id] = &types.Tenant{ID: id, Status: "active"}
	}
	return out, nil
}

func (l *strictSearchUserLookup) GetKnowledgeBaseByIDOnly(_ context.Context, id string) (*types.KnowledgeBase, error) {
	if id != "kb-1" {
		return nil, access.ErrNotFound
	}
	return &types.KnowledgeBase{
		ID: "kb-1", TenantID: 1, Type: types.KnowledgeBaseTypeDocument,
		IndexingStrategy: types.IndexingStrategy{VectorEnabled: true, KeywordEnabled: true},
	}, nil
}

type strictSearchKBService struct {
	interfaces.KnowledgeBaseService
	err error
}

func (s *strictSearchKBService) GetKnowledgeBasesByIDsOnly(
	context.Context, []string,
) ([]*types.KnowledgeBase, error) {
	return []*types.KnowledgeBase{{
		ID: "kb-1", TenantID: 1, Type: types.KnowledgeBaseTypeDocument,
		EmbeddingModelID: "embedding-1",
		IndexingStrategy: types.IndexingStrategy{VectorEnabled: true, KeywordEnabled: true},
	}}, nil
}

func (s *strictSearchKBService) ResolveEmbeddingModelKeys(
	context.Context, []*types.KnowledgeBase,
) map[string]string {
	return map[string]string{"kb-1": "model-group-1"}
}

func (s *strictSearchKBService) GetQueryEmbedding(
	context.Context, string, string,
) ([]float32, error) {
	return []float32{1}, nil
}

func (s *strictSearchKBService) HybridSearch(
	context.Context, string, types.SearchParams,
) ([]*types.SearchResult, error) {
	return nil, s.err
}

func strictSearchPipelineContext(t *testing.T, err error) (
	context.Context, *access.WebKnowledgeReadScope, *PluginSearch,
) {
	t.Helper()
	u := &types.User{ID: "strict-user", IsActive: true}
	ctx := types.WithCaller(context.Background(), types.Caller{
		UserID: u.ID, TenantID: 1, Role: types.TenantRoleViewer,
	})
	ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: u.ID})
	ctx = types.WithExecutionTenant(ctx, 1)
	lookup := &strictSearchUserLookup{user: u}
	ws, resolveErr := access.NewWebWorkspaceAccessResolver(lookup, lookup, lookup).Resolve(
		ctx, &types.KnowledgeScope{Mode: types.KnowledgeScopeModeCurrentWorkspace})
	if resolveErr != nil {
		t.Fatalf("resolve workspace: %v", resolveErr)
	}
	ctx, resolveErr = ws.Context(ctx)
	if resolveErr != nil {
		t.Fatalf("workspace context: %v", resolveErr)
	}
	scope, scopeErr := access.NewWebKnowledgeReadScope(ctx, ws, []*types.KnowledgeBase{{
		ID: "kb-1", TenantID: 1, Type: types.KnowledgeBaseTypeDocument,
	}}, lookup, nil)
	if scopeErr != nil {
		t.Fatalf("new scope: %v", scopeErr)
	}
	ctx, scopeErr = scope.Context(ctx)
	if scopeErr != nil {
		t.Fatalf("scope context: %v", scopeErr)
	}
	return ctx, scope, &PluginSearch{knowledgeBaseService: &strictSearchKBService{err: err}}
}

func strictSearchChatManage() *types.ChatManage {
	return &types.ChatManage{
		PipelineRequest: types.PipelineRequest{
			SearchTargets: types.SearchTargets{{
				Type:            types.SearchTargetTypeKnowledgeBase,
				KnowledgeBaseID: "kb-1", TenantID: 1,
			}},
			EmbeddingTopK: 10,
		},
		PipelineState: types.PipelineState{RewriteQuery: "strict query"},
	}
}

func TestStrictSearchConcurrentDeadlineDoesNotMaskAuthorizationDenial(t *testing.T) {
	for _, denial := range []error{
		access.ErrForbidden, access.ErrUnauthorized,
		access.ErrWebKnowledgeCoverageIncomplete,
	} {
		ctx, scope, plugin := strictSearchPipelineContext(t, denial)
		// The caller's deadline expires concurrently with the real denial.
		expired, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
		defer cancel()
		err := plugin.OnEvent(expired, types.CHUNK_SEARCH, strictSearchChatManage(), func() *PluginError {
			return nil
		})
		if err == nil || err.ErrorType != ErrSearch.ErrorType {
			t.Fatalf("expected search error, got %#v", err)
		}
		if !errors.Is(err.Err, access.ErrWebKnowledgeCoverageIncomplete) {
			t.Fatalf("denial %v must keep authorization coverage classification: %v", denial, err.Err)
		}
		if errors.Is(err.Err, access.ErrWebKnowledgeCoverageTimeout) ||
			access.IsWebKnowledgeCoverageTimeout(err.Err) {
			t.Fatalf("denial %v must not be reported as coverage_timeout: %v", denial, err.Err)
		}
		outErr := scope.ValidateOutput(context.Background())
		if !errors.Is(outErr, access.ErrWebKnowledgeCoverageIncomplete) {
			t.Fatalf("scope must stay fail-closed as coverage incomplete: %v", outErr)
		}
		if access.IsWebKnowledgeCoverageTimeout(outErr) {
			t.Fatalf("scope must not record a timeout for denial %v: %v", denial, outErr)
		}
	}
}

func TestStrictSearchTimeoutWithConcurrentDeadlineReportsCoverageTimeout(t *testing.T) {
	ctx, scope, plugin := strictSearchPipelineContext(t,
		access.NewWebKnowledgeCoverageTimeoutError(context.DeadlineExceeded))
	expired, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer cancel()
	err := plugin.OnEvent(expired, types.CHUNK_SEARCH, strictSearchChatManage(), func() *PluginError {
		return nil
	})
	if err == nil || err.ErrorType != ErrSearch.ErrorType {
		t.Fatalf("expected search error, got %#v", err)
	}
	if !access.IsWebKnowledgeCoverageTimeout(err.Err) {
		t.Fatalf("expected coverage_timeout classification, got %v", err.Err)
	}
	if !access.IsWebKnowledgeCoverageTimeout(scope.ValidateOutput(context.Background())) {
		t.Fatal("scope must record the coverage timeout")
	}
}
