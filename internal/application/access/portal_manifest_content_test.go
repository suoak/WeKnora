package access

import (
	"context"
	"errors"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type manifestContentFake struct {
	*manifestStoreFake
	mutate func(*types.PortalManifestContentPageResult)
	after  func()
	err    error
}

func (s *manifestContentFake) ReadPortalManifestContent(
	ctx context.Context,
	_ types.PortalManifestRequest,
	q types.PortalManifestContentQuery,
) (*types.PortalManifestContentPageResult, error) {
	s.fresh(ctx)
	if s.err != nil {
		return nil, s.err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m := s.m
	p := &types.PortalManifestContentPageResult{
		Manifest: &m,
		Document: &types.PortalManifestDocumentMetadata{
			ID:              q.DocumentID,
			TenantID:        99,
			KnowledgeBaseID: "kb",
			Type:            "file",
			ParseStatus:     "completed",
			EnableStatus:    "enabled",
		},
		Total: 1,
		Chunks: []*types.Chunk{
			{
				ID:              "chunk",
				KnowledgeID:     q.DocumentID,
				KnowledgeBaseID: "kb",
				TenantID:        99,
				IsEnabled:       true,
				ChunkType:       types.ChunkTypeText,
				Content:         "ordinary",
			},
		},
	}
	if q.Kind == types.PortalManifestContentMetadata {
		p.Chunks = nil
		p.Total = 0
	} else if q.Offset > 0 {
		p.Chunks = nil
	}
	if s.mutate != nil {
		s.mutate(p)
	}
	if s.after != nil {
		s.after()
	}
	return p, nil
}

func TestPortalManifestContentLiveBoundaryAndStrictTuples(t *testing.T) {
	for _, scenario := range []string{
		"valid",
		"missing_epoch",
		"wrong_tenant",
		"wrong_kb",
		"wrong_doc",
		"disabled",
		"non_text",
		"duplicate",
		"count",
		"revoked_after_read",
		"error",
		"cancel",
	} {
		t.Run(scenario, func(t *testing.T) {
			ctx, r, store := manifestFixture(t)
			s := &manifestContentFake{manifestStoreFake: store}
			r.Store = s
			g, err := r.Authorize(ctx, 99, "kb")
			require.NoError(t, err)
			cause := errors.New("content read failed")
			switch scenario {
			case "missing_epoch":
				s.mutate = func(p *types.PortalManifestContentPageResult) { p.Manifest.MissingOrInvalidEpochCount = 1 }
			case "wrong_tenant":
				s.mutate = func(p *types.PortalManifestContentPageResult) { p.Chunks[0].TenantID = 100 }
			case "wrong_kb":
				s.mutate = func(p *types.PortalManifestContentPageResult) { p.Document.KnowledgeBaseID = "other" }
			case "wrong_doc":
				s.mutate = func(p *types.PortalManifestContentPageResult) { p.Chunks[0].KnowledgeID = "foreign" }
			case "disabled":
				s.mutate = func(p *types.PortalManifestContentPageResult) { p.Chunks[0].IsEnabled = false }
			case "non_text":
				s.mutate = func(p *types.PortalManifestContentPageResult) { p.Chunks[0].ChunkType = "image" }
			case "duplicate":
				s.mutate = func(p *types.PortalManifestContentPageResult) {
					p.Total = 2
					p.Chunks = append(p.Chunks, p.Chunks[0])
				}
			case "count":
				s.mutate = func(p *types.PortalManifestContentPageResult) { p.Total = 2 }
			case "revoked_after_read":
				s.after = func() { store.m.BlockedDocumentCount = 1 }
			case "error":
				s.err = cause
			case "cancel":
				cancelled, cancel := context.WithCancel(ctx)
				cancel()
				ctx = cancelled
			}
			page, err := g.ReadDocumentPage(ctx, "doc", 0, 20)
			if scenario == "valid" {
				require.NoError(t, err)
				require.Len(t, page.Chunks, 1)
				require.Positive(t, store.checks)
			} else {
				require.Error(t, err)
				require.Nil(t, page)
			}
			if scenario == "error" {
				require.ErrorIs(t, err, cause)
			}
			if scenario == "cancel" {
				require.ErrorIs(t, err, context.Canceled)
			}
		})
	}
}

func TestPortalManifestContentBoundedEntrypoints(t *testing.T) {
	ctx, r, store := manifestFixture(t)
	s := &manifestContentFake{manifestStoreFake: store}
	r.Store = s
	g, err := r.Authorize(ctx, 99, "kb")
	require.NoError(t, err)
	_, err = g.DocumentMetadata(ctx, "doc")
	require.NoError(t, err)
	_, err = g.ReadDocument(ctx, "doc")
	require.NoError(t, err)
	_, err = g.ReadCanonicalChunk(ctx, "doc", "chunk")
	require.NoError(t, err)
	p, err := g.ReadDocumentMatches(ctx, "doc", "ordinary", 20, 20)
	require.NoError(t, err)
	require.EqualValues(t, 1, p.Total)
	require.Empty(t, p.Chunks)
	_, err = g.ReadCanonicalChunk(ctx, "doc", "wrong")
	require.Error(t, err)
	_, err = g.ReadDocumentPage(ctx, "doc", 0, 101)
	require.Error(t, err)
	_, err = g.ReadDocumentMatches(ctx, "doc", "", 0, 20)
	require.Error(t, err)
	s.mutate = func(p *types.PortalManifestContentPageResult) { p.Total = 1001 }
	_, err = g.ReadDocument(ctx, "doc")
	require.Error(t, err)
}

// Commit order is explicit: the candidate read completes, the revocation is
// committed, and only then may the final live check run. No timing sleeps.
func TestPortalManifestContentFinalRevocationBarrier(t *testing.T) {
	ctx, r, store := manifestFixture(t)
	s := &manifestContentFake{manifestStoreFake: store}
	r.Store = s
	g, err := r.Authorize(ctx, 99, "kb")
	require.NoError(t, err)
	read := make(chan struct{})
	committed := make(chan struct{})
	s.after = func() { close(read); <-committed }
	done := make(chan error, 1)
	go func() { _, err := g.ReadDocumentPage(ctx, "doc", 0, 20); done <- err }()
	<-read
	store.m.MissingOrInvalidEpochCount = 1
	close(committed)
	require.Error(t, <-done)
}
