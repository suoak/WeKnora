package service

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/perftrace"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

// portalNonComparableDriver is deliberately not comparable: the published
// batch context only groups comparable drivers, so this exercises the
// independent per-target candidate loop in portal_mcp.go.
type portalNonComparableDriver struct {
	results []*types.RetrieveResult
}

func (portalNonComparableDriver) EngineType() types.RetrieverEngineType {
	return types.PostgresRetrieverEngineType
}

func (d portalNonComparableDriver) Retrieve(context.Context, types.RetrieveParams) ([]*types.RetrieveResult, error) {
	return d.results, nil
}

// A candidate returned by the index but outside the live authorized snapshot
// must stay fail-closed and carry a precise diagnostic label instead of the
// generic unknown_execution_error used for opaque authorization failures.
func TestPortalCandidateOutsideSnapshotIsClassifiedAndStillFailClosed(t *testing.T) {
	for _, tc := range []struct {
		name      string
		batched   bool
		localRead bool
	}{
		{"single_target", false, true},
		{"batched_group", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fixture.New(t)
			f.PreparePublished(t)
			s := publishedServiceM7(t, f)
			s.Embed = func(context.Context, access.PortalKBDescriptor, string) ([]float32, error) {
				return []float32{1}, nil
			}
			rows := []*types.RetrieveResult{{
				Results: []*types.IndexWithScore{{
					KnowledgeID:     "sensitive",
					KnowledgeBaseID: "public-kb",
					ChunkID:         "sensitive-chunk",
					SourceType:      types.ChunkSourceType,
					Content:         fixture.Canary,
				}},
			}}
			driver := &portalV1Driver{
				f: func(context.Context, types.RetrieveParams) ([]*types.RetrieveResult, error) {
					return rows, nil
				},
			}
			s.Engine = func(context.Context, access.PortalKBDescriptor) (access.DocumentRetriever, error) {
				if tc.batched {
					return driver, nil
				}
				return portalNonComparableDriver{results: rows}, nil
			}
			base := fixture.Key("A", 1, 1, true)
			if tc.localRead {
				base = types.WithLocalSourceContentRead(base)
			}
			ctx, _ := perftrace.New(base)
			result, err := s.Search(ctx, []string{"public-kb"}, "PUBLIC", "keyword", 10)
			require.ErrorIs(t, err, access.ErrForbidden)
			require.Nil(t, result, "a rejected candidate must never expose partial or unauthorized output")
			perftrace.RecordFailure(ctx, perftrace.FailureCandidateRetrieval, err)
			detail, ok := perftrace.FailureFromContext(ctx)
			require.True(t, ok)
			require.Equal(t, "canonical_candidate", detail.Stage)
			require.Equal(t, "candidate_rejected", detail.Cause)
		})
	}
}
