//go:build portal_document_index_probe

package service

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
)

const (
	portalDocumentIndexCandidateLimit = 100
	portalDocumentIndexByteBudget     = 8 << 20
	portalDocumentIndexOutputBudget   = 1 << 20
)

var errDocumentIndexProbe = errors.New("document index probe denied or budget exceeded")

type portalDocumentIndexReader interface {
	ReadDocumentIndexProbeRows(context.Context, uint64, string, string, string, bool, int) ([]*types.Chunk, error)
}

// PortalDocumentIndexProbeResult never claims complete literal coverage, even
// when the index returns fewer than TopK or no candidates. Offset is over this
// verified candidate context, not an invented full-document match list.
type PortalDocumentIndexProbeResult struct {
	Status            string         `json:"status"`
	Partial           bool           `json:"partial"`
	CandidateCoverage string         `json:"candidate_coverage"`
	TotalKnown        bool           `json:"total_known"`
	Total             *int           `json:"total"`
	TotalLowerBound   int            `json:"total_lower_bound"`
	OffsetBasis       string         `json:"offset_basis"`
	CandidateLimit    int            `json:"candidate_limit"`
	Candidates        int            `json:"candidates"`
	LiteralMatches    int            `json:"literal_matches"`
	Chunks            []PortalMCPHit `json:"chunks"`
}

func documentIndexProbeSpend(remaining *int, size int) error {
	if size < 0 || size > *remaining {
		return errDocumentIndexProbe
	}
	*remaining -= size
	return nil
}

func documentIndexProbeIdentity(row *types.Chunk, tenant uint64, doc, kb string) bool {
	return row != nil && row.ID != "" && row.TenantID == tenant && row.KnowledgeID == doc &&
		row.KnowledgeBaseID == kb && !row.DeletedAt.Valid && row.IsEnabled && row.ChunkType == types.ChunkTypeText
}

// ReadDocumentIndexedQuery is an explicitly incomplete operator experiment.
// It performs no Embed/LLM, write, parsing or index creation. All consumers and
// general searches stay on their existing code. Callers cannot supply an engine,
// candidate limit, doc allow-set, budget or authority through request arguments.
func (s *PortalMCPKnowledge) ReadDocumentIndexedQuery(
	ctx context.Context, id, query string, offset, limit int,
) (*PortalDocumentIndexProbeResult, error) {
	if query == "" || len(query) > 4096 || offset < 0 || limit < 1 || limit > 100 || s == nil || s.Engine == nil {
		return nil, errDocumentIndexProbe
	}
	if err := access.ValidatePortalQuery(query); err != nil {
		return nil, err
	}
	reader, ok := s.Chunks.(portalDocumentIndexReader)
	if !ok {
		return nil, errDocumentIndexProbe
	}
	ctx = access.WithoutPortalSnapshotReads(ctx)
	targets, err := s.ResolveDocument(ctx, id)
	if err != nil {
		return nil, err
	}
	if len(targets) != 1 || !portalContains(targets[0], id) {
		return nil, errDocumentIndexProbe
	}
	target := targets[0]
	d := target.Descriptor()
	row, err := s.document(ctx, target, id)
	if err != nil {
		return nil, err
	}
	if row == nil || row.ID != id {
		return nil, errDocumentIndexProbe
	}
	execution, err := target.SearchContext(ctx)
	if err != nil {
		return nil, err
	}
	caps, err := s.Capabilities(execution, d)
	if err != nil {
		return nil, err
	}
	keyword := false
	for _, capability := range caps {
		keyword = keyword || capability == "keyword"
	}
	if !keyword {
		return nil, errDocumentIndexProbe
	}
	engine, err := s.portalSearchEngine(execution, d)
	if err != nil {
		return nil, err
	}
	if engine == nil || engine.EngineType() != types.PostgresRetrieverEngineType {
		return nil, errDocumentIndexProbe
	}
	read, err := s.publishedDocumentContext(execution, id)
	if err != nil {
		return nil, err
	}
	params, err := access.GuardPortalRetrieval(read, engine.EngineType(), types.RetrieveParams{
		Query: query, KnowledgeBaseIDs: []string{d.ID}, KnowledgeIDs: []string{id},
		TopK: portalDocumentIndexCandidateLimit, Threshold: -1, RetrieverType: types.KeywordsRetrieverType,
	})
	if err != nil {
		return nil, err
	}
	// Guard currently intersects all branches. Assert the result anyway; never
	// use retrievePublishedPortalDocuments, which can rebuild a wider doc list.
	if len(params.KnowledgeIDs) != 1 || params.KnowledgeIDs[0] != id ||
		len(params.KnowledgeBaseIDs) != 1 || params.KnowledgeBaseIDs[0] != d.ID {
		return nil, errDocumentIndexProbe
	}
	groups, err := engine.Retrieve(read, params)
	if err != nil {
		return nil, err
	}
	if _, err = types.CheckExactPublishedDocumentRead(read); err != nil {
		return nil, err
	}
	if err = target.Revalidate(access.WithoutPortalSnapshotReads(ctx)); err != nil {
		return nil, err
	}
	remaining := portalDocumentIndexByteBudget
	candidates := make([]*types.IndexWithScore, 0, portalDocumentIndexCandidateLimit)
	for _, group := range groups {
		if group == nil || group.Error != nil {
			return nil, errDocumentIndexProbe
		}
		for _, candidate := range group.Results {
			if len(candidates) >= portalDocumentIndexCandidateLimit || candidate == nil ||
				candidate.KnowledgeID != id || candidate.KnowledgeBaseID != d.ID ||
				candidate.SourceType != types.ChunkSourceType || candidate.ChunkID == "" ||
				candidate.SourceID != candidate.ChunkID || len(candidate.Content) > 2<<20 {
				return nil, errDocumentIndexProbe
			}
			if err = documentIndexProbeSpend(&remaining, len(candidate.Content)); err != nil {
				return nil, err
			}
			candidates = append(candidates, candidate)
		}
	}
	selected := map[string]*types.Chunk{}
	seen := map[string]string{}
	matched := map[string]bool{}
	literal := strings.ToLower(query)
	for _, candidate := range candidates {
		if previous, exists := seen[candidate.ChunkID]; exists {
			if previous != candidate.Content {
				return nil, errDocumentIndexProbe
			}
			continue
		}
		seen[candidate.ChunkID] = candidate.Content
		fresh, err := s.publishedDocumentContext(access.WithoutPortalSnapshotReads(ctx), id)
		if err != nil {
			return nil, err
		}
		canonical, err := reader.ReadDocumentIndexProbeRows(
			fresh,
			d.TenantID,
			id,
			d.ID,
			candidate.ChunkID,
			false,
			remaining,
		)
		if err != nil {
			return nil, err
		}
		if len(canonical) != 1 || !documentIndexProbeIdentity(canonical[0], d.TenantID, id, d.ID) ||
			canonical[0].Content != candidate.Content {
			return nil, errDocumentIndexProbe
		}
		anchor := canonical[0]
		if err = documentIndexProbeSpend(&remaining, len(anchor.Content)); err != nil {
			return nil, err
		}
		text, err := access.SanitizePortalText(anchor.Content)
		if err != nil {
			return nil, err
		}
		if err = documentIndexProbeSpend(&remaining, len(text)); err != nil {
			return nil, err
		}
		if !strings.Contains(strings.ToLower(text), literal) {
			continue
		}
		matched[anchor.ID] = true
		fresh, err = s.publishedDocumentContext(access.WithoutPortalSnapshotReads(ctx), id)
		if err != nil {
			return nil, err
		}
		window, err := reader.ReadDocumentIndexProbeRows(fresh, d.TenantID, id, d.ID, anchor.ID, true, remaining)
		if err != nil {
			return nil, err
		}
		if len(window) < 1 || len(window) > 3 {
			return nil, errDocumentIndexProbe
		}
		hasAnchor := false
		for _, chunk := range window {
			if !documentIndexProbeIdentity(chunk, d.TenantID, id, d.ID) {
				return nil, errDocumentIndexProbe
			}
			if chunk.ID == anchor.ID {
				hasAnchor = true
				if chunk.Content != anchor.Content || chunk.ChunkIndex != anchor.ChunkIndex {
					return nil, errDocumentIndexProbe
				}
			}
			if err = documentIndexProbeSpend(&remaining, len(chunk.Content)); err != nil {
				return nil, err
			}
			if previous := selected[chunk.ID]; previous != nil &&
				(previous.Content != chunk.Content || previous.ChunkIndex != chunk.ChunkIndex) {
				return nil, errDocumentIndexProbe
			}
			cloned := *chunk
			selected[chunk.ID] = &cloned
		}
		if !hasAnchor {
			return nil, errDocumentIndexProbe
		}
	}
	ordered := make([]*types.Chunk, 0, len(selected))
	for _, chunk := range selected {
		ordered = append(ordered, chunk)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].ChunkIndex != ordered[j].ChunkIndex {
			return ordered[i].ChunkIndex < ordered[j].ChunkIndex
		}
		return ordered[i].ID < ordered[j].ID
	})
	// Re-read every selected row with fresh source context before output. Preserve
	// canonical equality and sequence identity, then apply the original sanitizer.
	out := make([]PortalMCPHit, 0, len(ordered))
	for _, original := range ordered {
		fresh, err := s.publishedDocumentContext(access.WithoutPortalSnapshotReads(ctx), id)
		if err != nil {
			return nil, err
		}
		current, err := reader.ReadDocumentIndexProbeRows(fresh, d.TenantID, id, d.ID, original.ID, false, remaining)
		if err != nil {
			return nil, err
		}
		if len(current) != 1 || !documentIndexProbeIdentity(current[0], d.TenantID, id, d.ID) ||
			current[0].Content != original.Content || current[0].ChunkIndex != original.ChunkIndex {
			return nil, errDocumentIndexProbe
		}
		if err = documentIndexProbeSpend(&remaining, len(current[0].Content)); err != nil {
			return nil, err
		}
		text, err := access.SanitizePortalText(current[0].Content)
		if err != nil {
			return nil, err
		}
		if err = documentIndexProbeSpend(&remaining, len(text)); err != nil {
			return nil, err
		}
		cloned := *current[0]
		cloned.Content = text
		out = append(out, portalHit(target, row, &cloned))
	}
	if err = validatePortalTargets(ctx, targets); err != nil {
		return nil, err
	}
	fresh, err := s.publishedDocumentContext(access.WithoutPortalSnapshotReads(ctx), id)
	if err != nil {
		return nil, err
	}
	if _, err = types.CheckExactPublishedDocumentRead(fresh); err != nil {
		return nil, err
	}
	if err = s.validatePublishedPortalHits(access.WithoutPortalSnapshotReads(ctx), out); err != nil {
		return nil, err
	}
	if err = validatePortalTargets(ctx, targets); err != nil {
		return nil, err
	}
	start := min(offset, len(out))
	end := start + min(limit, len(out)-start)
	result := &PortalDocumentIndexProbeResult{
		Status:            "partial",
		Partial:           true,
		CandidateCoverage: "unknown",
		TotalKnown:        false,
		Total:             nil,
		TotalLowerBound:   len(out),
		OffsetBasis:       "verified_candidate_context_rows",
		CandidateLimit:    portalDocumentIndexCandidateLimit,
		Candidates:        len(candidates),
		LiteralMatches:    len(matched),
		Chunks:            out[start:end],
	}
	serialized, err := json.Marshal(result)
	if err != nil || len(serialized) > portalDocumentIndexOutputBudget {
		return nil, errDocumentIndexProbe
	}
	return result, nil
}
