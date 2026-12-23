package repository

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func boundedChunk(chunkType, _ string, content string) wikiReadinessChunk {
	return wikiReadinessChunk{
		ChunkType: chunkType, IsEnabled: true, IndexStatus: "ready",
		ContentRevision: 0, Content: content,
	}
}

// The bounded audit accepts a finalizing index co-contributor only through this
// pure readiness contract. It never accepts status alone or a partial image
// document, and never turns read-only inspection into a write.
func TestWikiBoundedSourceProvenanceRequiresCompleteCurrentEvidence(t *testing.T) {
	valid := []wikiReadinessChunk{
		boundedChunk("text", "not_index_status", "Verified current operational body"),
		boundedChunk("summary", "not_index_status", "Verified summary"),
		boundedChunk("image_caption", "not_index_status", "Verified image description"),
		boundedChunk("image_ocr", "not_index_status", "Verified OCR text"),
	}
	require.NoError(t, validateWikiBoundedReadinessChunks(valid))
	require.NoError(t, validateWikiBoundedReadinessChunks([]wikiReadinessChunk{
		boundedChunk("text", "", "Verified current operational body"),
	}))

	base := func() []wikiReadinessChunk {
		return append([]wikiReadinessChunk(nil), valid...)
	}
	for name, mutate := range map[string]func([]wikiReadinessChunk) []wikiReadinessChunk{
		"empty":            func([]wikiReadinessChunk) []wikiReadinessChunk { return nil },
		"empty_content":    func(c []wikiReadinessChunk) []wikiReadinessChunk { c[0].Content = "  "; return c },
		"disabled":         func(c []wikiReadinessChunk) []wikiReadinessChunk { c[2].IsEnabled = false; return c },
		"processing_index": func(c []wikiReadinessChunk) []wikiReadinessChunk { c[3].IndexStatus = "processing"; return c },
		"failed_index":     func(c []wikiReadinessChunk) []wikiReadinessChunk { c[0].IndexStatus = "failed"; return c },
		"edited_revision":  func(c []wikiReadinessChunk) []wikiReadinessChunk { c[0].ContentRevision = 1; return c },
		"deleted_chunk": func(c []wikiReadinessChunk) []wikiReadinessChunk {
			now := time.Now()
			c[0].DeletedAt = &now
			return c
		},
		"unknown_type": func(c []wikiReadinessChunk) []wikiReadinessChunk {
			c[0].ChunkType = "other"
			c[1].ChunkType = "other"
			c[2].ChunkType = "other"
			c[3].ChunkType = "other"
			return c
		},
		"caption_without_ocr": func(c []wikiReadinessChunk) []wikiReadinessChunk {
			return []wikiReadinessChunk{c[0], c[2]}
		},
		"no_text_or_ocr": func([]wikiReadinessChunk) []wikiReadinessChunk {
			return []wikiReadinessChunk{
				boundedChunk("summary", "", "Summary without citable text"),
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			require.Error(t, validateWikiBoundedReadinessChunks(mutate(base())))
		})
	}
	// The OCR chunk is independently citable evidence, so a finalizing scanned
	// document with no plain text chunk is accepted only with complete OCR.
	require.NoError(t, validateWikiBoundedReadinessChunks([]wikiReadinessChunk{
		boundedChunk("image_ocr", "", "Verified OCR text"),
	}))
	// Paired caption + OCR is accepted only when both are ready and current.
	require.NoError(t, validateWikiBoundedReadinessChunks([]wikiReadinessChunk{
		boundedChunk("image_caption", "", "Verified image description"),
		boundedChunk("image_ocr", "", "Verified OCR text"),
	}))
}

func TestWikiBoundedSourceAuditFinalizingRuleIsNarrowAndReadOnly(t *testing.T) {
	// Guard the exact scope of the production change: the old completed-only
	// predicate stays in force for non-index pages, and index co-contributors
	// pass through the explicit readiness proof rather than an unconditional
	// finalizing allowance.
	raw, err := os.ReadFile("wiki_bounded_source_audit.go")
	require.NoError(t, err)
	source := string(raw)
	require.Contains(t, source, `if id != source && page.Slug != "index" {`)
	require.Contains(t, source, `if id != source && page.Slug == "index" {`)
	require.Contains(t, source, `wikiBoundedSourceProvenance(tx, tenant, kb, id)`)
	require.Contains(t, source, `doc.ParseStatus != "finalizing"`)
	require.Contains(t, source, `wikiBoundedSourceReadinessError("document_withdrawn")`)
	require.Contains(t, source, `wikiBoundedSourceReadinessError("multimodal_partial_or_failed")`)
	require.Contains(t, source, `strings.TrimSpace(c.Content) == ""`)
	// This file must not acquire a write path while widening an audit.
	for _, forbidden := range []string{
		"tx.Create(", "tx.Updates(", "tx.Delete(", "tx.Exec(", ".Update(", "ParseStatusFinalizing",
	} {
		require.False(t, strings.Contains(source, forbidden), "audit must remain read-only: %s", forbidden)
	}
}
