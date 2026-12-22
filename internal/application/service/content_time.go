package service

import (
	"context"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
)

// KnowledgeSearchContentTimeProjector is a narrow optional presentation
// extension implemented by the concrete knowledge service. Existing service
// interfaces and test stubs do not need to implement it.
type KnowledgeSearchContentTimeProjector interface {
	ProjectKnowledgeSearchContentTimes(
		ctx context.Context, rows []*types.Knowledge,
	) ([]*types.KnowledgeSearchResult, error)
}

// ProjectKnowledgeSearchContentTimes projects document content clocks only for
// the already-authorized final filename rows supplied by the caller.
func (s *knowledgeService) ProjectKnowledgeSearchContentTimes(
	ctx context.Context,
	rows []*types.Knowledge,
) ([]*types.KnowledgeSearchResult, error) {
	if len(rows) == 0 || s == nil || types.IsContentTimeMetadataOnlyContext(ctx) {
		return nil, nil
	}
	reader, ok := s.repo.(repository.ContentTimeRepository)
	if !ok || reader == nil {
		return nil, nil
	}
	keys := make([]types.DocumentContentClockKey, 0, len(rows))
	seen := make(map[types.DocumentContentClockKey]bool, len(rows))
	for _, row := range rows {
		if row == nil || row.ID == "" || row.KnowledgeBaseID == "" || row.TenantID == 0 {
			continue
		}
		key := types.DocumentContentClockKey{
			KnowledgeID: row.ID, KnowledgeBaseID: row.KnowledgeBaseID, TenantID: row.TenantID,
		}
		if !seen[key] {
			seen[key] = true
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return nil, nil
	}
	clocks, err := reader.ContentTimesForDocuments(ctx, keys)
	if err != nil {
		// Content time is optional presentation metadata. A failed optional
		// lookup must not turn an authorized filename result into an error.
		logger.Warnf(ctx, "filename search content clock projection unavailable: %v", err)
		return nil, nil
	}
	out := make([]*types.KnowledgeSearchResult, len(rows))
	for i, row := range rows {
		if row == nil {
			continue
		}
		dto := &types.KnowledgeSearchResult{Knowledge: row}
		key := types.DocumentContentClockKey{
			KnowledgeID: row.ID, KnowledgeBaseID: row.KnowledgeBaseID, TenantID: row.TenantID,
		}
		if clock, exists := clocks[key]; exists && clock.ContentUpdatedAt != nil {
			dto.ContentUpdatedAt = clock.ContentUpdatedAt
			dto.ContentUpdatedAtSource = clock.ContentUpdatedAtSource
		}
		out[i] = dto
	}
	return out, nil
}

// attachSemanticContentTimes attaches optional document clocks to final
// already-authorized semantic result rows. It reads only the selected
// document bindings, never candidate enumeration or caller-supplied IDs.
func (s *knowledgeBaseService) attachSemanticContentTimes(
	ctx context.Context,
	results []*types.SearchResult,
	selected map[string]*types.Knowledge,
) {
	if len(results) == 0 || len(selected) == 0 || s == nil || s.kgRepo == nil ||
		types.IsContentTimeMetadataOnlyContext(ctx) {
		return
	}
	reader, ok := s.kgRepo.(repository.ContentTimeRepository)
	if !ok || reader == nil {
		return
	}
	keys := make([]types.DocumentContentClockKey, 0, len(selected))
	seen := make(map[types.DocumentContentClockKey]bool, len(selected))
	for _, row := range results {
		if row == nil || row.KnowledgeID == "" || row.KnowledgeBaseID == "" {
			continue
		}
		knowledge := selected[row.KnowledgeID]
		if knowledge == nil || knowledge.KnowledgeBaseID != row.KnowledgeBaseID || knowledge.TenantID == 0 {
			continue
		}
		key := types.DocumentContentClockKey{
			KnowledgeID: row.KnowledgeID, KnowledgeBaseID: row.KnowledgeBaseID, TenantID: knowledge.TenantID,
		}
		if !seen[key] {
			seen[key] = true
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return
	}
	clocks, err := reader.ContentTimesForDocuments(ctx, keys)
	if err != nil {
		logger.Warnf(ctx, "semantic search content clock projection unavailable: %v", err)
		return
	}
	for _, row := range results {
		if row == nil || row.KnowledgeID == "" || row.KnowledgeBaseID == "" {
			continue
		}
		knowledge := selected[row.KnowledgeID]
		if knowledge == nil || knowledge.KnowledgeBaseID != row.KnowledgeBaseID || knowledge.TenantID == 0 {
			continue
		}
		key := types.DocumentContentClockKey{
			KnowledgeID: row.KnowledgeID, KnowledgeBaseID: row.KnowledgeBaseID, TenantID: knowledge.TenantID,
		}
		clock, exists := clocks[key]
		if exists && clock.ContentUpdatedAt != nil {
			row.ContentUpdatedAt = clock.ContentUpdatedAt
			row.ContentUpdatedAtSource = clock.ContentUpdatedAtSource
		}
	}
}

var _ KnowledgeSearchContentTimeProjector = (*knowledgeService)(nil)
