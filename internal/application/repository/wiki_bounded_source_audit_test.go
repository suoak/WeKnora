package repository

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

const (
	boundedImageA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	boundedImageB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func boundedImageInfo(t *testing.T, sha, url string) string {
	t.Helper()
	raw, err := json.Marshal([]types.ImageInfo{{SHA256: sha, URL: url, OriginalURL: url}})
	require.NoError(t, err)
	return string(raw)
}

func boundedChunk(chunkType, _ string, content string) wikiReadinessChunk {
	return wikiReadinessChunk{
		ChunkType: chunkType, IsEnabled: true, IndexStatus: "ready",
		ContentRevision: 0, Content: content,
	}
}

func boundedImageChunk(t *testing.T, chunkType, parent, content, sha, url string) wikiReadinessChunk {
	t.Helper()
	c := boundedChunk(chunkType, "", content)
	c.ParentChunkID = parent
	c.ImageInfo = boundedImageInfo(t, sha, url)
	return c
}

// The bounded audit accepts a finalizing index co-contributor only through this
// pure readiness contract. It never accepts status alone or a partial image
// document, pairs image evidence by real verifiable image identity under the
// same parent, and never turns read-only inspection into a write.
func TestWikiBoundedSourceProvenanceRequiresCompleteCurrentEvidence(t *testing.T) {
	valid := []wikiReadinessChunk{
		boundedChunk("text", "not_index_status", "Verified current operational body"),
		boundedChunk("summary", "not_index_status", "Verified summary"),
		boundedImageChunk(t, "image_caption", "parent-chunk", "Verified image description", boundedImageA, "image-a"),
		boundedImageChunk(t, "image_ocr", "parent-chunk", "Verified OCR text", boundedImageA, "image-a"),
	}
	require.NoError(t, validateWikiBoundedReadinessChunks(valid))
	require.NoError(t, validateWikiBoundedReadinessChunks([]wikiReadinessChunk{
		boundedChunk("text", "", "Verified current operational body"),
	}))

	base := func() []wikiReadinessChunk {
		return append([]wikiReadinessChunk(nil), valid...)
	}
	for name, mutate := range map[string]func(*testing.T, []wikiReadinessChunk) []wikiReadinessChunk{
		"empty": func(*testing.T, []wikiReadinessChunk) []wikiReadinessChunk { return nil },
		"empty_content": func(_ *testing.T, c []wikiReadinessChunk) []wikiReadinessChunk {
			c[0].Content = "  "
			return c
		},
		"disabled": func(_ *testing.T, c []wikiReadinessChunk) []wikiReadinessChunk {
			c[2].IsEnabled = false
			return c
		},
		"processing_index": func(_ *testing.T, c []wikiReadinessChunk) []wikiReadinessChunk {
			c[3].IndexStatus = "processing"
			return c
		},
		"failed_index": func(_ *testing.T, c []wikiReadinessChunk) []wikiReadinessChunk {
			c[0].IndexStatus = "failed"
			return c
		},
		"edited_revision": func(_ *testing.T, c []wikiReadinessChunk) []wikiReadinessChunk {
			c[0].ContentRevision = 1
			return c
		},
		"deleted_chunk": func(_ *testing.T, c []wikiReadinessChunk) []wikiReadinessChunk {
			now := time.Now()
			c[0].DeletedAt = &now
			return c
		},
		"unknown_type": func(_ *testing.T, c []wikiReadinessChunk) []wikiReadinessChunk {
			c[0].ChunkType = "other"
			c[1].ChunkType = "other"
			c[2].ChunkType = "other"
			c[3].ChunkType = "other"
			return c
		},
		"caption_without_ocr": func(_ *testing.T, c []wikiReadinessChunk) []wikiReadinessChunk {
			return []wikiReadinessChunk{c[0], c[2]}
		},
		"no_text_or_ocr": func(*testing.T, []wikiReadinessChunk) []wikiReadinessChunk {
			return []wikiReadinessChunk{
				boundedChunk("summary", "", "Summary without citable text"),
			}
		},
		"different_images_same_parent": func(t *testing.T, c []wikiReadinessChunk) []wikiReadinessChunk {
			c[2] = boundedImageChunk(t, "image_caption", "parent-chunk", "Caption image B", boundedImageB, "image-b")
			return c
		},
		"empty_parents": func(t *testing.T, c []wikiReadinessChunk) []wikiReadinessChunk {
			c[2] = boundedImageChunk(t, "image_caption", "", "Caption image A", boundedImageA, "image-a")
			c[3] = boundedImageChunk(t, "image_ocr", "", "OCR image A", boundedImageA, "image-a")
			return c
		},
		"missing_image_identity": func(_ *testing.T, c []wikiReadinessChunk) []wikiReadinessChunk {
			c[2].ImageInfo = `[{"url":"image-a"}]`
			return c
		},
		"empty_image_identity": func(_ *testing.T, c []wikiReadinessChunk) []wikiReadinessChunk {
			c[2].ImageInfo = ""
			return c
		},
		"ambiguous_image_identity": func(t *testing.T, c []wikiReadinessChunk) []wikiReadinessChunk {
			raw, err := json.Marshal([]types.ImageInfo{
				{SHA256: boundedImageA, URL: "image-a", OriginalURL: "image-a"},
				{SHA256: boundedImageB, URL: "image-b", OriginalURL: "image-b"},
			})
			require.NoError(t, err)
			c[2].ImageInfo = string(raw)
			return c
		},
		"same_image_different_parent": func(t *testing.T, c []wikiReadinessChunk) []wikiReadinessChunk {
			c[3] = boundedImageChunk(t, "image_ocr", "other-parent", "OCR image A", boundedImageA, "image-a")
			return c
		},
	} {
		t.Run(name, func(t *testing.T) {
			require.Error(t, validateWikiBoundedReadinessChunks(mutate(t, base())))
		})
	}
	// The OCR chunk is independently citable evidence, so a finalizing scanned
	// document with no plain text chunk is accepted only with complete OCR and
	// verified image identity.
	require.NoError(t, validateWikiBoundedReadinessChunks([]wikiReadinessChunk{
		boundedImageChunk(t, "image_ocr", "parent-chunk", "Verified OCR text", boundedImageA, "image-a"),
	}))
	// Paired caption + OCR is accepted only when both are ready, current and
	// prove the exact same verifiable image under the same parent.
	require.NoError(t, validateWikiBoundedReadinessChunks([]wikiReadinessChunk{
		boundedImageChunk(t, "image_caption", "parent-chunk", "Verified image description", boundedImageA, "image-a"),
		boundedImageChunk(t, "image_ocr", "parent-chunk", "Verified OCR text", boundedImageA, "image-a"),
	}))
}

func boundedPipelineSpans(attempt int, now time.Time) []wikiBoundedSpanRow {
	span := func(id, kind, name, status string) wikiBoundedSpanRow {
		return wikiBoundedSpanRow{
			Attempt: attempt, SpanID: id, Name: name, Kind: kind, Status: status,
			StartedAt: &now, FinishedAt: &now, UpdatedAt: now,
		}
	}
	return []wikiBoundedSpanRow{
		span("root", types.SpanKindRoot, "knowledge_processing", types.SpanStatusDone),
		span("docreader", types.SpanKindStage, types.StageDocReader, types.SpanStatusDone),
		span("chunking", types.SpanKindStage, types.StageChunking, types.SpanStatusDone),
		span("embedding", types.SpanKindStage, types.StageEmbedding, types.SpanStatusDone),
		span("multimodal", types.SpanKindStage, types.StageMultimodal, types.SpanStatusDone),
		span("postprocess", types.SpanKindStage, types.StagePostProcess, types.SpanStatusDone),
		{
			Attempt: attempt, SpanID: "image0", ParentID: "multimodal", Name: "multimodal.image[0]",
			Kind: types.SpanKindGeneration, Status: types.SpanStatusDone,
			Output: `{"outcome":"done","ocr_status":"ok"}`, StartedAt: &now, FinishedAt: &now, UpdatedAt: now,
		},
	}
}

// Current-attempt binding: historical failed attempts stay historical while a
// failed attempt bound to the current source proof is rejected.
func TestWikiBoundedAttemptSpansBindsCurrentAttemptOnly(t *testing.T) {
	now := time.Now().UTC()
	current := boundedPipelineSpans(2, now)
	currentWithHistory := append([]wikiBoundedSpanRow{
		{
			Attempt: 1, SpanID: "old-root", Name: "knowledge_processing", Kind: types.SpanKindRoot,
			Status: types.SpanStatusFailed, StartedAt: &now, FinishedAt: &now, UpdatedAt: now,
		},
		{
			Attempt: 1, SpanID: "old-image", ParentID: "old-multimodal", Name: "multimodal.image[0]",
			Kind: types.SpanKindGeneration, Status: types.SpanStatusFailed,
			Output: `{"outcome":"partial_failure"}`, StartedAt: &now, FinishedAt: &now, UpdatedAt: now,
		},
	}, current...)
	// The caller filters spans to the bound attempt before checking it. Old
	// attempt rows stay historical evidence and never enter the bound set.
	mm, err := wikiBoundedAttemptSpans(current, 2)
	require.NoError(t, err)
	require.True(t, mm)
	_, err = wikiBoundedAttemptFingerprint(current, 2)
	require.NoError(t, err)
	// Passing another attempt's rows into the bound check is rejected.
	_, err = wikiBoundedAttemptSpans(currentWithHistory, 2)
	require.ErrorContains(t, err, "attempt_span_isolation")

	// The current attempt itself failed and must be rejected even if an older
	// attempt was successful.
	failedCurrent := boundedPipelineSpans(2, now)
	failedCurrent[0].Status = types.SpanStatusFailed
	_, err = wikiBoundedAttemptSpans(failedCurrent, 2)
	require.ErrorContains(t, err, "attempt_span_failed")

	// A partial multimodal span in the current attempt must be rejected.
	partial := append([]wikiBoundedSpanRow(nil), current...)
	partial[len(partial)-1].Output = `{"outcome":"partial_failure","ocr_status":"failed"}`
	_, err = wikiBoundedAttemptSpans(partial, 2)
	require.ErrorContains(t, err, "multimodal_partial_or_failed")

	// A span-only change alters the bound fence so later admission detects it.
	original := append([]wikiBoundedSpanRow(nil), current...)
	before, err := wikiBoundedAttemptFingerprint(original, 2)
	require.NoError(t, err)
	changed := append([]wikiBoundedSpanRow(nil), current...)
	changed[len(changed)-1].Status = types.SpanStatusFailed
	changed[len(changed)-1].Output = `{"outcome":"partial_failure","ocr_status":"failed"}`
	after, err := wikiBoundedAttemptFingerprint(changed, 2)
	require.NoError(t, err)
	require.NotEqual(t, before, after)

	// Incomplete pipeline evidence or an unsettled attempt is rejected.
	missing := boundedPipelineSpans(2, now)[:4]
	_, err = wikiBoundedAttemptSpans(missing, 2)
	require.ErrorContains(t, err, "attempt_pipeline_incomplete")
	running := boundedPipelineSpans(2, now)
	running[0].Status = types.SpanStatusRunning
	_, err = wikiBoundedAttemptSpans(running, 2)
	require.ErrorContains(t, err, "attempt_span_unsettled")
	noMMStage := boundedPipelineSpans(2, now)
	noMMStage[4].Status = types.SpanStatusSkipped
	_, err = wikiBoundedAttemptSpans(noMMStage, 2)
	require.ErrorContains(t, err, "attempt_multimodal_unsettled")
	// Wiki-owned progress spans never invalidate the processing fence.
	withWiki := append(append([]wikiBoundedSpanRow(nil), current...), wikiBoundedSpanRow{
		Attempt: 2, SpanID: "wiki", ParentID: "postprocess", Name: "postprocess.wiki",
		Kind: types.SpanKindSubSpan, Status: types.SpanStatusRunning, UpdatedAt: now,
	})
	_, err = wikiBoundedAttemptSpans(withWiki, 2)
	require.NoError(t, err)
	withWiki[0].Status = types.SpanStatusDone
	fenceWithWiki, err := wikiBoundedAttemptFingerprint(withWiki, 2)
	require.NoError(t, err)
	require.Equal(t, before, fenceWithWiki)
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
	require.Contains(t, source, `wikiBoundedImageIdentity(c.ImageInfo)`)
	require.Contains(t, source, `wikiBoundedAttemptFence(tx, tenant, kb, id)`)
	// This file must not acquire a write path while widening an audit.
	for _, forbidden := range []string{
		"tx.Create(", "tx.Updates(", "tx.Delete(", "tx.Exec(", ".Update(", "ParseStatusFinalizing",
	} {
		require.False(t, strings.Contains(source, forbidden), "audit must remain read-only: %s", forbidden)
	}
}
