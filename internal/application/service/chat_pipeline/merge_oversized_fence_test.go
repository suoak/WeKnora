package chatpipeline

import (
	"context"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/infrastructure/chunker"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

// TestChunkTrustedOversizedFencedCodeChunks guards the splitter invariant relied
// on by position-based merging: an oversized fenced code block split by the
// chunker must still yield chunks whose Content length matches EndAt-StartAt.
func TestChunkTrustedOversizedFencedCodeChunks(t *testing.T) {
	line := "  +--rw interface-entry [name] {if-feature}?\n"
	body := strings.Repeat(line, 210)
	text := "Intro paragraph.\n\n~~~yang-tree\n" + body + "~~~\n\nOutro paragraph.\n"
	chunks := chunker.SplitText(text, chunker.SplitterConfig{
		ChunkSize:    512,
		ChunkOverlap: 0,
		Separators:   []string{"\n\n", "\n"},
	})
	require.Greater(t, len(chunks), 1)

	results := make([]*types.SearchResult, 0, len(chunks))
	for i, c := range chunks {
		results = append(results, &types.SearchResult{
			ID:             "chunk-" + string(rune('a'+i)),
			KnowledgeID:    "rfc-doc",
			ChunkType:      string(types.ChunkTypeText),
			ChunkIndex:     i,
			StartAt:        c.Start,
			EndAt:          c.End,
			Content:        c.Content,
			Score:          1,
			SourceLocators: nil,
		})
	}
	for i, result := range results {
		require.True(t, chunkTrusted(result), "chunk %d lost trusted source coordinates", i)
	}
	merged := mergeGrouped(results)
	require.Len(t, merged, 1)
	require.Contains(t, merged[0].Content, line)
	require.Contains(t, merged[0].Content, "Outro paragraph")
}
