package repository

import "github.com/Tencent/WeKnora/internal/types"

// WikiCitationChunkTypes is the explicit producer/lineage citation contract.
// OCR is text evidence (including scanned-page orphan IDs). Parent context,
// captions, derived summaries and unknown kinds are not direct citations.
// Returning a fresh slice prevents callers from changing the shared contract.
func WikiCitationChunkTypes() []types.ChunkType {
	return []types.ChunkType{types.ChunkTypeText, types.ChunkTypeImageOCR}
}
