package types

import (
	"errors"
	"sort"
	"strconv"
	"time"
)

// CanonicalKnowledgeEvidence removes content and keeps only exact source bindings.
// It rejects contradictory versions instead of silently replacing an old proof.
func CanonicalKnowledgeEvidence(input References) (References, error) {
	result := make(References, 0, len(input))
	seen := make(map[string]*SearchResult)
	for _, ref := range input {
		if ref == nil || ref.KnowledgeID == "" || ref.KnowledgeBaseID == "" {
			return nil, errors.New("invalid knowledge evidence")
		}
		tenant, err := strconv.ParseUint(ref.Metadata["tenant_id"], 10, 64)
		if err != nil || tenant == 0 {
			return nil, errors.New("invalid knowledge evidence owner")
		}
		stamp, err := time.Parse(time.RFC3339Nano, ref.Metadata["web_source_updated_at"])
		if err != nil || stamp.IsZero() {
			return nil, errors.New("invalid knowledge evidence version")
		}
		clean := &SearchResult{
			KnowledgeID: ref.KnowledgeID, KnowledgeBaseID: ref.KnowledgeBaseID,
			Metadata: map[string]string{
				"tenant_id":             strconv.FormatUint(tenant, 10),
				"web_source_updated_at": stamp.UTC().Format(time.RFC3339Nano),
			},
		}
		if previous, ok := seen[clean.KnowledgeID]; ok {
			if !sameKnowledgeEvidenceBinding(previous, clean) {
				return nil, errors.New("conflicting knowledge evidence")
			}
			continue
		}
		seen[clean.KnowledgeID] = clean
		result = append(result, clean)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].KnowledgeID < result[j].KnowledgeID })
	return result, nil
}

func sameKnowledgeEvidenceBinding(a, b *SearchResult) bool {
	return a.KnowledgeID == b.KnowledgeID && a.KnowledgeBaseID == b.KnowledgeBaseID &&
		a.Metadata["tenant_id"] == b.Metadata["tenant_id"] &&
		a.Metadata["web_source_updated_at"] == b.Metadata["web_source_updated_at"]
}

// KnowledgeEvidenceExtends checks monotonic closure growth without version changes.
func KnowledgeEvidenceExtends(previous, next References) bool {
	old, err := CanonicalKnowledgeEvidence(previous)
	if err != nil {
		return false
	}
	fresh, err := CanonicalKnowledgeEvidence(next)
	if err != nil {
		return false
	}
	byID := make(map[string]*SearchResult, len(fresh))
	for _, ref := range fresh {
		byID[ref.KnowledgeID] = ref
	}
	for _, ref := range old {
		candidate := byID[ref.KnowledgeID]
		if candidate == nil || !sameKnowledgeEvidenceBinding(ref, candidate) {
			return false
		}
	}
	return true
}
