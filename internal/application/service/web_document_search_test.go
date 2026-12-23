package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

func TestWebDocumentMetadataUsesIndependentFinalBudget(t *testing.T) {
	hit := testWebDocumentHit("doc", 1)
	var validationDeadline time.Time
	var validationContext context.Context
	hit.validate = func(ctx context.Context) error {
		validationDeadline, _ = ctx.Deadline()
		validationContext = ctx
		return nil
	}
	s := &WebDocumentSearchService{
		resolve: func(context.Context, WebDocumentSearchRequest) ([]webDocumentTarget, []string, error) {
			return []webDocumentTarget{
				{id: "kb", search: func(context.Context, string) ([]WebDocumentHit, []string, error) {
					return []WebDocumentHit{hit}, nil, nil
				}},
			}, nil, nil
		},
		project: func(ctx context.Context, selected []WebDocumentHit) ([]WebDocumentHit, []string) {
			deadline, ok := ctx.Deadline()
			require.True(t, ok)
			require.False(t, ctx == validationContext, "metadata uses a separate bounded phase")
			require.False(
				t,
				deadline.Before(validationDeadline),
				"metadata does not inherit an exhausted validation deadline",
			)
			return selected, nil
		},
	}
	_, err := s.Search(context.Background(), WebDocumentSearchRequest{Query: "doc", Scope: "all", Limit: 1})
	require.NoError(t, err)
}

func TestWebDocumentSnippetExpandingLowercaseRetainsOriginalRuneWindow(t *testing.T) {
	original := strings.Repeat("Ⱥ", 700) + "near-end NEEDLE original"
	var snippet string
	require.NotPanics(t, func() {
		var err error
		snippet, _, err = webDocumentSnippet(original, "needle")
		require.NoError(t, err)
	})
	require.Contains(t, snippet, "NEEDLE original")
	require.True(t, strings.Contains(original, snippet), "window must remain exact contiguous original text")
	require.LessOrEqual(t, len([]rune(snippet)), 600)
}

func TestWebDocumentRequestScopeNeverBroadens(t *testing.T) {
	for _, r := range []WebDocumentSearchRequest{
		{Query: "query", Limit: 10},
		{Query: "query", Scope: "selected", Limit: 10},
		{Query: "query", Scope: "current_kb", Limit: 10},
		{Query: "query", Scope: "all", KBID: "untrusted", Limit: 10},
	} {
		s := &WebDocumentSearchService{
			resolve: func(context.Context, WebDocumentSearchRequest) ([]webDocumentTarget, []string, error) {
				t.Fatal("invalid request reached admission")
				return nil, nil, nil
			},
		}
		_, err := s.Search(context.Background(), r)
		require.ErrorIs(t, err, access.ErrForbidden)
	}
	calls := 0
	s := &WebDocumentSearchService{
		resolve: func(_ context.Context, r WebDocumentSearchRequest) ([]webDocumentTarget, []string, error) {
			calls++
			require.Equal(t, "current_kb", r.Scope)
			return nil, nil, access.ErrForbidden
		},
	}
	_, err := s.Search(
		context.Background(),
		WebDocumentSearchRequest{Query: "query", Scope: "current_kb", KBID: "denied", Limit: 10},
	)
	require.ErrorIs(t, err, access.ErrForbidden)
	require.Equal(t, 1, calls, "a denied current KB never retries global admission")
}

func testWebDocumentHit(id string, score float64) WebDocumentHit {
	return WebDocumentHit{DocumentID: id, Title: id, score: score, validate: func(context.Context) error { return nil }}
}

func TestWebDocumentDedupePaginationPartialAndFinalRevocation(t *testing.T) {
	high := testWebDocumentHit("same", 3)
	low := testWebDocumentHit("same", 1)
	revoked := testWebDocumentHit("revoked", 4)
	revoked.validate = func(context.Context) error { return access.ErrForbidden }
	s := &WebDocumentSearchService{
		resolve: func(context.Context, WebDocumentSearchRequest) ([]webDocumentTarget, []string, error) {
			return []webDocumentTarget{
				{id: "healthy", search: func(context.Context, string) ([]WebDocumentHit, []string, error) {
					return []WebDocumentHit{
							low,
							high,
							testWebDocumentHit("other", 2),
							revoked,
						}, []string{
							"index_not_ready",
						}, nil
				}},
				{id: "broken", search: func(context.Context, string) ([]WebDocumentHit, []string, error) {
					return nil, nil, errors.New("private internal driver detail must not be emitted")
				}},
			}, nil, nil
		},
	}
	r := WebDocumentSearchRequest{Query: "query", Scope: "all", Limit: 1}
	first, err := s.Search(context.Background(), r)
	require.NoError(t, err)
	require.Len(t, first.Documents, 1)
	require.Equal(t, "same", first.Documents[0].DocumentID)
	require.Equal(t, float64(3), first.Documents[0].score)
	require.True(t, first.Meta.HasMore)
	require.True(t, first.Meta.Partial)
	require.Equal(t, 1, first.Meta.Failed)
	require.ElementsMatch(
		t,
		[]string{"knowledge_unavailable", "revoked_or_changed"},
		first.Meta.Reasons,
	)
	require.Equal(t, []string{"index_not_ready"}, first.Meta.Warnings)
	r.Offset = 1
	second, err := s.Search(context.Background(), r)
	require.NoError(t, err)
	require.Equal(t, "other", second.Documents[0].DocumentID)
	require.False(t, second.Meta.HasMore)
}

func TestWebDocumentTargetCapAndCancelledBranchAreExplicit(t *testing.T) {
	targets := make([]webDocumentTarget, webDocumentTargetCap+1)
	for i := range targets {
		targets[i] = webDocumentTarget{
			id: fmt.Sprint(i),
			search: func(context.Context, string) ([]WebDocumentHit, []string, error) {
				return nil, nil, context.DeadlineExceeded
			},
		}
	}
	s := &WebDocumentSearchService{
		resolve: func(context.Context, WebDocumentSearchRequest) ([]webDocumentTarget, []string, error) {
			return targets, nil, nil
		},
	}
	result, err := s.Search(context.Background(), WebDocumentSearchRequest{Query: "query", Scope: "all", Limit: 10})
	require.NoError(t, err)
	require.True(t, result.Meta.Truncated)
	require.True(t, result.Meta.Partial)
	require.ElementsMatch(t, []string{"target_cap", "timeout"}, result.Meta.Reasons)
	require.Equal(t, webDocumentTargetCap, result.Meta.Failed)
	require.Empty(t, result.Documents)
}

func TestWebDocumentSnippetPreservesOriginalTextAndContainsLinks(t *testing.T) {
	original := "original <script>alert(1)</script> 文档原文\nsecond line"
	snippet, redacted, err := webDocumentSnippet(original, "原文")
	require.NoError(t, err)
	require.Equal(t, original, snippet)
	require.False(t, redacted)
	// DTOs are rendered as text; a storage/bearer capability is never retained.
	snippet, redacted, err = webDocumentSnippet("original resource://private-handle bytes", "original")
	require.NoError(t, err)
	require.NotContains(t, snippet, "private-handle")
	require.True(t, redacted)
}

type webDocumentModelFixture struct {
	interfaces.ModelService
	model *types.Model
}

func (m *webDocumentModelFixture) GetModelByID(context.Context, string) (*types.Model, error) {
	return m.model, nil
}

func TestWebDocumentModelReadProofInvalidatesChangedProviderBinding(t *testing.T) {
	model := &types.Model{ID: "embedding", TenantID: 7, Type: types.ModelTypeEmbedding, Status: types.ModelStatusActive}
	fixture := &webDocumentModelFixture{model: model}
	a := &webDocumentAdapters{models: fixture}
	proof, err := a.modelReadProof(
		context.Background(),
		access.PortalKBDescriptor{TenantID: 7, EmbeddingModelID: "embedding"},
	)
	require.NoError(t, err)
	require.NoError(t, proof(context.Background()))
	model.Parameters.EmbeddingParameters.Dimension = 1024
	require.ErrorIs(t, proof(context.Background()), access.ErrForbidden)
}
