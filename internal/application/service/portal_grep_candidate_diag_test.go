//go:build portal_grep_candidate_diag

package service

import (
	"context"
	"errors"
	"regexp"
	"sync/atomic"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func TestGrepDiagnosticActualSearchPattern(t *testing.T) {
	for _, tc := range []struct {
		name   string
		branch grepBranch
		hard   bool
		kind   grepErrorKind
	}{
		{"stable", 0, false, grepOpaque},
		{"pg_partial", grepBatchBackend, false, grepTypedSQL},
		{"deadline_partial", grepBatchBackend, false, grepDeadline},
		{"wrong_candidate", grepBatchCandidateGate, true, grepOpaque},
		{"canonical_mismatch", grepCanonicalGate, true, grepOpaque},
		{"split_backend_guard", grepBatchBackend, true, grepOpaque},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, s, base, _ := globalPortalSearchFixture(t, 1)
			var original types.Chunk
			require.NoError(t, f.DB.Where("knowledge_base_id=? AND chunk_type=?", "public-kb", types.ChunkTypeText).First(&original).Error)
			ctx, sink := withGrepSink(base)
			var split atomic.Int32
			backend := &portalV1Driver{f: func(execution context.Context, p types.RetrieveParams) ([]*types.RetrieveResult, error) {
				require.Equal(t, 100, p.TopK)
				_, guardErr := access.GuardPortalRetrieval(execution, types.PostgresRetrieverEngineType, p)
				require.NoError(t, guardErr)
				if len(p.KnowledgeBaseIDs) == 1 && p.KnowledgeBaseIDs[0] == "parallel-00" {
					return nil, nil
				}
				switch tc.name {
				case "pg_partial":
					return nil, &pgconn.PgError{Code: "57014", Message: "SYNTHETIC_PRIVATE_MESSAGE"}
				case "deadline_partial":
					return nil, context.DeadlineExceeded
				case "split_backend_guard":
					if access.PortalRetrievalGrouped(execution) {
						return nil, errors.New("synthetic grouped execution failure")
					}
					split.Add(1)
					bad := p
					bad.KnowledgeBaseIDs = []string{"outside-authorized-synthetic-scope"}
					_, e := access.GuardPortalRetrieval(execution, types.PostgresRetrieverEngineType, bad)
					require.ErrorIs(t, e, access.ErrDocumentFilterDenied)
					return nil, e
				}
				candidate := &types.IndexWithScore{KnowledgeID: original.KnowledgeID, KnowledgeBaseID: original.KnowledgeBaseID, ChunkID: original.ID, SourceType: types.ChunkSourceType, Content: original.Content}
				if tc.name == "wrong_candidate" {
					candidate.KnowledgeID = "outside-authorized-synthetic-scope"
				}
				if tc.name == "canonical_mismatch" {
					candidate.Content += " synthetic stale candidate"
				}
				return []*types.RetrieveResult{{Results: []*types.IndexWithScore{candidate}}}, nil
			}}
			s.Engine = func(context.Context, access.PortalKBDescriptor) (access.DocumentRetriever, error) {
				return backend, nil
			}
			result, err := s.SearchPattern(ctx, []string{"public-kb", "parallel-00"}, "PUBLIC", regexp.MustCompile("(?i)PUBLIC"), 10)
			if tc.hard {
				if tc.name == "split_backend_guard" {
					require.ErrorIs(t, err, access.ErrDocumentFilterDenied)
				} else {
					require.ErrorIs(t, err, access.ErrForbidden)
				}
				require.Nil(t, result)
			} else {
				require.NoError(t, err)
				require.NotNil(t, result)
				if tc.name == "stable" {
					require.NotEmpty(t, result.Results)
				} else {
					require.Equal(t, "partial", result.Status)
					require.Empty(t, result.Results)
					require.NotEmpty(t, result.PartialFailures)
				}
			}
			first, counts := sink.snapshot()
			require.Equal(t, tc.branch, first.Branch)
			if tc.branch != 0 {
				require.Positive(t, counts[tc.branch])
				require.Equal(t, tc.kind, first.Error)
			}
			if tc.name == "pg_partial" {
				require.Equal(t, grepSQL57014, first.SQLState)
				require.Equal(t, grepContextLive, first.Context)
				require.Equal(t, "retrieval_failed", result.PartialFailures[0].Reason)
			}
			if tc.name == "deadline_partial" {
				require.Equal(t, "retrieval_timeout", result.PartialFailures[0].Reason)
			}
			if tc.name == "split_backend_guard" {
				require.Positive(t, split.Load())
				require.Positive(t, counts[grepSplitBackend])
			}
		})
	}
}
func TestGrepDiagnosticNilAndConcurrent(t *testing.T) {
	// A default build cannot reference this helper. Enabled build without a sink is a no-op.
	grepObserve(context.Background(), grepCanonicalGate, errors.New("not retained"))
	ctx, sink := withGrepSink(context.Background())
	done := make(chan struct{}, 32)
	for i := 0; i < 32; i++ {
		go func() { grepObserve(ctx, grepCanonicalGate, access.ErrForbidden); done <- struct{}{} }()
	}
	for i := 0; i < 32; i++ {
		<-done
	}
	first, counts := sink.snapshot()
	require.Equal(t, grepCanonicalGate, first.Branch)
	require.Equal(t, uint64(32), counts[grepCanonicalGate])
	counts[grepCanonicalGate] = 0
	_, fresh := sink.snapshot()
	require.Equal(t, uint64(32), fresh[grepCanonicalGate])
}
