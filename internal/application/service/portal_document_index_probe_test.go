//go:build portal_document_index_probe

package service

import (
	"context"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type documentIndexProbeChunkHook struct {
	interfaces.ChunkRepository
	reader portalDocumentIndexReader
	calls  int
	before func(int) error
	after  func(int)
}

func (h *documentIndexProbeChunkHook) ReadDocumentIndexProbeRows(ctx context.Context,
	tenant uint64, doc, kb, anchor string, neighbors bool, budget int,
) ([]*types.Chunk, error) {
	h.calls++
	if h.before != nil {
		if err := h.before(h.calls); err != nil {
			return nil, err
		}
	}
	rows, err := h.reader.ReadDocumentIndexProbeRows(ctx, tenant, doc, kb, anchor, neighbors, budget)
	if h.after != nil {
		h.after(h.calls)
	}
	return rows, err
}

func documentIndexProbeFixture(
	t *testing.T,
) (*fixture.Fixture, *PortalMCPKnowledge, context.Context, *types.IndexWithScore, *documentIndexProbeChunkHook) {
	t.Helper()
	f := fixture.New(t)
	f.PreparePublished(t)
	s := publishedServiceM7(t, f)
	const text = "ÄBC [manual](https://example.invalid/PROBE_URL_SECRET)"
	require.NoError(t, f.DB.Exec("UPDATE chunks SET content=? WHERE id='public-doc-chunk'", text).Error)
	candidate := &types.IndexWithScore{
		ID: "synthetic-index", KnowledgeID: "public-doc", KnowledgeBaseID: "public-kb",
		ChunkID: "public-doc-chunk", SourceID: "public-doc-chunk", SourceType: types.ChunkSourceType, Content: text,
	}
	reader, ok := s.Chunks.(portalDocumentIndexReader)
	require.True(t, ok)
	hook := &documentIndexProbeChunkHook{ChunkRepository: s.Chunks, reader: reader}
	s.Chunks = hook
	s.Engine = func(_ context.Context, d access.PortalKBDescriptor) (access.DocumentRetriever, error) {
		require.Equal(t, "public-kb", d.ID)
		return portalV1Driver{f: func(ctx context.Context, p types.RetrieveParams) ([]*types.RetrieveResult, error) {
			require.Equal(t, []string{"public-doc"}, p.KnowledgeIDs)
			require.Equal(t, []string{"public-kb"}, p.KnowledgeBaseIDs)
			require.Equal(t, types.KeywordsRetrieverType, p.RetrieverType)
			require.Equal(t, 100, p.TopK)
			again, err := access.GuardPortalRetrieval(ctx, types.PostgresRetrieverEngineType, p)
			require.NoError(t, err)
			require.Equal(t, p.KnowledgeIDs, again.KnowledgeIDs, "driver guard must not expand the document")
			return []*types.RetrieveResult{
				{RetrieverType: types.KeywordsRetrieverType, Results: []*types.IndexWithScore{candidate}},
			}, nil
		}}, nil
	}
	s.Embed = func(context.Context, access.PortalKBDescriptor, string) ([]float32, error) {
		t.Fatal("document keyword probe cannot embed")
		return nil, nil
	}
	s.Consumers = []func(context.Context, []PortalMCPHit) error{
		func(context.Context, []PortalMCPHit) error { t.Fatal("read probe cannot call consumers"); return nil },
	}
	return f, s, fixture.Key("A", 1, 1, true), candidate, hook
}

func TestDocumentIndexProbePartialTruthAndCanonicalNeighbors(t *testing.T) {
	f, s, ctx, _, _ := documentIndexProbeFixture(t)
	for _, row := range []struct {
		id, kind, status string
		enabled          bool
	}{
		{"aaa-before", "text", "failed", true},
		{"bbb-disabled", "text", "ready", false},
		{"ccc-image", "image", "ready", true},
		{"zzz-after", "text", "processing", true},
	} {
		require.NoError(t, f.DB.Exec(`INSERT INTO chunks
		 (id,tenant_id,knowledge_base_id,knowledge_id,content,chunk_type,is_enabled,chunk_index,index_status,start_at,end_at)
		 VALUES(?,99,'public-kb','public-doc','neighbor',?,?,0,?,0,8)`, row.id, row.kind, row.enabled, row.status).Error)
	}
	result, err := s.ReadDocumentIndexedQuery(ctx, "public-doc", "äbc", 0, 20)
	require.NoError(t, err)
	require.Equal(t, "partial", result.Status)
	require.True(t, result.Partial)
	require.Equal(t, "unknown", result.CandidateCoverage)
	require.False(t, result.TotalKnown)
	require.Nil(t, result.Total)
	require.Equal(t, 1, result.LiteralMatches)
	require.Equal(t, 3, result.TotalLowerBound)
	require.Equal(t, []string{"aaa-before", "public-doc-chunk", "zzz-after"}, []string{
		result.Chunks[0].ChunkID, result.Chunks[1].ChunkID, result.Chunks[2].ChunkID,
	})
	require.NotContains(t, result.Chunks[1].Text, "PROBE_URL_SECRET")
	result, err = s.ReadDocumentIndexedQuery(ctx, "public-doc", "no literal match", 0, 20)
	require.NoError(t, err)
	require.Empty(t, result.Chunks)
	require.Equal(t, "partial", result.Status, "zero candidates/matches is not proof of absence")
	require.False(t, result.TotalKnown)
	s.Engine = func(context.Context, access.PortalKBDescriptor) (access.DocumentRetriever, error) {
		return portalV1Driver{
			f: func(context.Context, types.RetrieveParams) ([]*types.RetrieveResult, error) { return nil, nil },
		}, nil
	}
	result, err = s.ReadDocumentIndexedQuery(ctx, "public-doc", "äbc", 0, 20)
	require.NoError(t, err)
	require.Zero(t, result.Candidates)
	require.Empty(t, result.Chunks)
	require.Equal(t, "partial", result.Status)
	require.Equal(t, "unknown", result.CandidateCoverage)
	require.False(t, result.TotalKnown)
}

func TestDocumentIndexProbeWrongCandidatesNeverReachCanonicalReader(t *testing.T) {
	for _, kind := range []string{"foreign_document", "foreign_kb", "non_chunk", "wrong_source"} {
		t.Run(kind, func(t *testing.T) {
			_, s, ctx, candidate, hook := documentIndexProbeFixture(t)
			switch kind {
			case "foreign_document":
				candidate.KnowledgeID = "sensitive"
			case "foreign_kb":
				candidate.KnowledgeBaseID = "private-kb"
			case "non_chunk":
				candidate.SourceType = types.SourceType(999)
			case "wrong_source":
				candidate.SourceID = "foreign"
			}
			result, err := s.ReadDocumentIndexedQuery(ctx, "public-doc", "äbc", 0, 20)
			require.Error(t, err)
			require.Nil(t, result)
			require.Zero(t, hook.calls)
		})
	}
}

func TestDocumentIndexProbeRevokeAndStaleCanonicalWithholdAllOutput(t *testing.T) {
	for _, kind := range []string{
		"stale_index", "disabled", "nontext", "revoke_after_window", "mutate_after_final_read", "stale_source",
	} {
		t.Run(kind, func(t *testing.T) {
			f, s, ctx, candidate, hook := documentIndexProbeFixture(t)
			switch kind {
			case "stale_index":
				candidate.Content = "stale body"
			case "disabled":
				require.NoError(t, f.DB.Exec("UPDATE chunks SET is_enabled=false WHERE id='public-doc-chunk'").Error)
			case "nontext":
				require.NoError(t, f.DB.Exec("UPDATE chunks SET chunk_type='image' WHERE id='public-doc-chunk'").Error)
			case "revoke_after_window":
				hook.after = func(call int) {
					if call == 2 {
						require.NoError(
							t,
							f.DB.Exec("UPDATE tenant_api_keys SET revoked_at=CURRENT_TIMESTAMP WHERE id=1").Error,
						)
					}
				}
			case "mutate_after_final_read":
				hook.after = func(call int) {
					if call == 3 {
						require.NoError(
							t,
							f.DB.Exec(
								"UPDATE chunks SET content='changed after re-read' WHERE id='public-doc-chunk'",
							).Error,
						)
					}
				}
			case "stale_source":
				hook.before = func(call int) error {
					if call == 3 {
						return types.ErrExactDocumentScope
					}
					return nil
				}
			}
			result, err := s.ReadDocumentIndexedQuery(ctx, "public-doc", "äbc", 0, 20)
			require.Error(t, err)
			require.Nil(t, result, "no earlier candidate text may escape a later failure")
		})
	}
}

func TestDocumentIndexProbeByteBudgetsAndDeniedIdentity(t *testing.T) {
	remaining := 4
	require.NoError(t, documentIndexProbeSpend(&remaining, 4))
	require.Error(t, documentIndexProbeSpend(&remaining, 1))
	require.Zero(t, remaining)
	_, s, ctx, candidate, _ := documentIndexProbeFixture(t)
	candidate.Content = strings.Repeat("x", (2<<20)+1)
	result, err := s.ReadDocumentIndexedQuery(ctx, "public-doc", "äbc", 0, 20)
	require.Error(t, err)
	require.Nil(t, result)
	_, s, ctx, _, _ = documentIndexProbeFixture(t)
	for _, foreign := range []context.Context{fixture.Key("B", 1, 1, true), fixture.Key("A", 1, 8, true)} {
		result, err = s.ReadDocumentIndexedQuery(foreign, "public-doc", "äbc", 0, 20)
		require.Error(t, err)
		require.Nil(t, result)
	}
	result, err = s.ReadDocumentIndexedQuery(ctx, "sensitive", "äbc", 0, 20)
	require.Error(t, err)
	require.Nil(t, result)
}

func TestDocumentIndexProbeOutputByteCeilingRejectsWholeResult(t *testing.T) {
	f, s, ctx, _, _ := documentIndexProbeFixture(t)
	largeNeighbor := strings.Repeat("n", (1<<20)+1)
	require.NoError(t, f.DB.Exec(`INSERT INTO chunks
	 (id,tenant_id,knowledge_base_id,knowledge_id,content,chunk_type,is_enabled,chunk_index,start_at,end_at)
	 VALUES('neighbor-large',99,'public-kb','public-doc',?,'text',true,1,0,?)`, largeNeighbor, len(largeNeighbor)).Error)
	result, err := s.ReadDocumentIndexedQuery(ctx, "public-doc", "äbc", 0, 20)
	require.Error(t, err)
	require.Nil(t, result, "oversized output is rejected rather than silently clipped")
}
