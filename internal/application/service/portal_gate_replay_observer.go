//go:build portal_gate_replay

package service

import (
	"context"
	"sync/atomic"

	"github.com/Tencent/WeKnora/internal/types"
)

type portalGateCode uint8

const (
	portalGateUnknown portalGateCode = iota
	portalGateDocumentAdmission
	portalGateDocumentPublishedContext
	portalGateDocumentMetadataRead
	portalGateDocumentMetadataIdentity
	portalGateDocumentTitleProjection
	portalGateDocumentExactSourceProof
	portalGateReadScope
	portalGateReadDocumentMetadata
	portalGateReadChunkDependency
	portalGateReadPublishedContext
	portalGateReadChunksQuery
	portalGateReadFullChunkCap
	portalGateReadChunkIdentity
	portalGateReadChunkType
	portalGateReadTextProjection
	portalGateReadFinalTarget
	portalGateReadFinalPublication
	portalGateReadNoTarget
	portalGateTargetSearchContext
	portalGateTargetBeforeModeRevalidate
	portalGateTargetRetrievalGuard
	portalGateTargetRetrievalAuthorization
	portalGateTargetAfterRetrievalRevalidate
	portalGateTargetCandidateIdentity
	portalGateTargetDuplicateCandidateContent
	portalGateTargetDocumentMetadata
	portalGateTargetPublishedContext
	portalGateTargetChunkRead
	portalGateTargetChunkCanonical
	portalGateTargetTextProjection
	portalGateTargetCrossModeContent
	portalGateSearchArguments
	portalGateSearchMode
	portalGateSearchQueryPolicy
	portalGateSearchPatternCompile
	portalGateSearchScope
	portalGateSearchTargetPropagatedError
	portalGateSearchGroupError
	portalGateSearchContextError
	portalGateSearchRankMerge
	portalGateSearchFinalTargetMissing
	portalGateSearchFinalDocumentMetadata
	portalGateSearchFinalPublishedContext
	portalGateSearchFinalChunkRead
	portalGateSearchFinalCanonical
	portalGateSearchFinalTextProjection
	portalGateSearchConsumerPublication
	portalGateSearchConsumerTarget
	portalGateSearchConsumerDependency
	portalGateSearchConsumerError
	portalGateSearchFinalAuthorization
	portalGateSearchFinalPublication
	portalGateCount
)

var portalGateNames = [portalGateCount]string{
	"unknown",
	"document_admission",
	"document_published_context",
	"document_metadata_read",
	"document_metadata_identity",
	"document_title_projection",
	"document_exact_source_proof",
	"read_scope",
	"read_document_metadata",
	"read_chunk_dependency",
	"read_published_context",
	"read_chunks_query",
	"read_full_chunk_cap",
	"read_chunk_identity",
	"read_chunk_type",
	"read_text_projection",
	"read_final_target",
	"read_final_publication",
	"read_no_target",
	"target_search_context",
	"target_before_mode_revalidate",
	"target_retrieval_guard",
	"target_retrieval_authorization",
	"target_after_retrieval_revalidate",
	"target_candidate_identity",
	"target_duplicate_candidate_content",
	"target_document_metadata",
	"target_published_context",
	"target_chunk_read",
	"target_chunk_canonical",
	"target_text_projection",
	"target_cross_mode_content",
	"search_arguments",
	"search_mode",
	"search_query_policy",
	"search_pattern_compile",
	"search_scope",
	"search_target_propagated_error",
	"search_group_error",
	"search_context_error",
	"search_rank_merge",
	"search_final_target_missing",
	"search_final_document_metadata",
	"search_final_published_context",
	"search_final_chunk_read",
	"search_final_canonical",
	"search_final_text_projection",
	"search_consumer_publication",
	"search_consumer_target",
	"search_consumer_dependency",
	"search_consumer_error",
	"search_final_authorization",
	"search_final_publication",
}

type portalGateObserverKey struct{}

// PortalGateReplayObserver contains only fixed-size numeric counters, never
// authority, IDs, text, SQL, errors, or captured candidate/chunk pointers.
type PortalGateReplayObserver struct {
	first    atomic.Uint64
	counters [portalGateCount]portalGateCounter
}
type portalGateCounter struct {
	calls, mask, readSamples, maxRead, sourceContexts, exactPublished, exactIdentity atomic.Uint64
}
type PortalGateReplayRecord struct {
	Calls             uint64  `json:"calls"`
	ConditionMask     uint64  `json:"condition_mask"`
	ReadSamples       uint64  `json:"read_samples"`
	MaxReadLen        *uint64 `json:"max_read_len,omitempty"`
	SourceContexts    uint64  `json:"source_context_observations"`
	HasExactPublished bool    `json:"has_exact_published"`
	HasExactIdentity  bool    `json:"has_exact_identity"`
}
type PortalGateReplaySummary struct {
	CompiledBaseSHA   string                            `json:"compiled_base_sha"`
	FirstObservedGate string                            `json:"first_observed_gate,omitempty"`
	Gates             map[string]PortalGateReplayRecord `json:"observed_failing_gates"`
}

// PortalGateReplayCompiledBase intentionally requires the generated overlay.
// Building the tag without the exact overlay fails to link this source helper.
func PortalGateReplayCompiledBase() string { return portalGateReplayOverlayBase() }

func NewPortalGateReplayObserver() *PortalGateReplayObserver { return &PortalGateReplayObserver{} }
func WithPortalGateReplayObserver(ctx context.Context, observer *PortalGateReplayObserver) context.Context {
	return context.WithValue(ctx, portalGateObserverKey{}, observer)
}

func (o *PortalGateReplayObserver) Snapshot() PortalGateReplaySummary {
	out := PortalGateReplaySummary{
		CompiledBaseSHA: PortalGateReplayCompiledBase(),
		Gates:           map[string]PortalGateReplayRecord{},
	}
	if first := o.first.Load(); first > 0 && first < uint64(portalGateCount) {
		out.FirstObservedGate = portalGateNames[first]
	}
	for i := portalGateCode(1); i < portalGateCount; i++ {
		c := &o.counters[i]
		calls := c.calls.Load()
		if calls == 0 {
			continue
		}
		row := PortalGateReplayRecord{
			Calls: calls, ConditionMask: c.mask.Load(), ReadSamples: c.readSamples.Load(),
			SourceContexts: c.sourceContexts.Load(), HasExactPublished: c.exactPublished.Load() != 0, HasExactIdentity: c.exactIdentity.Load() != 0,
		}
		if row.ReadSamples != 0 {
			n := c.maxRead.Load()
			row.MaxReadLen = &n
		}
		out.Gates[portalGateNames[i]] = row
	}
	return out
}

func portalGateObserve(ctx context.Context, gate portalGateCode, mask uint64, length int, source context.Context) {
	if ctx == nil || gate == portalGateUnknown || gate >= portalGateCount {
		return
	}
	observer, _ := ctx.Value(portalGateObserverKey{}).(*PortalGateReplayObserver)
	if observer == nil {
		return
	}
	observer.first.CompareAndSwap(0, uint64(gate))
	c := &observer.counters[gate]
	c.calls.Add(1)
	for {
		previous := c.mask.Load()
		if c.mask.CompareAndSwap(previous, previous|mask) {
			break
		}
	}
	if length >= 0 {
		c.readSamples.Add(1)
		n := uint64(length)
		for {
			old := c.maxRead.Load()
			if old >= n || c.maxRead.CompareAndSwap(old, n) {
				break
			}
		}
	}
	if source != nil {
		c.sourceContexts.Add(1)
		if _, _, _, _, ok := types.ExactPublishedDocumentIdentity(source); ok {
			c.exactPublished.Store(1)
		}
		if _, _, _, ok := types.ExactDocumentIdentity(source); ok {
			c.exactIdentity.Store(1)
		}
	}
}

const (
	portalGateBitNil uint64 = 1 << iota
	portalGateBitDependency
	portalGateBitMembership
	portalGateBitTenant
	portalGateBitKB
	portalGateBitDocument
	portalGateBitDeleted
	portalGateBitDisabled
	portalGateBitNonText
	portalGateBitContent
	portalGateBitSourceType
)

// All masks run ONLY inside the unchanged failed predicate. They compare owned
// scalar fields and do not call Revalidate, SearchContext, portalContains, DB,
// file APIs or hash content again. A missing membership/content bit is unknown
// if another OR predicate already fails, never proof of equality.
func portalGateAdmissionMask(dependencyMissing bool) uint64 {
	if dependencyMissing {
		return portalGateBitDependency
	}
	return portalGateBitMembership
}

func portalGateKnowledgeMask(row *types.Knowledge, tenant uint64, kb string) uint64 {
	if row == nil {
		return portalGateBitNil
	}
	var bits uint64
	if row.TenantID != tenant {
		bits |= portalGateBitTenant
	}
	if row.KnowledgeBaseID != kb {
		bits |= portalGateBitKB
	}
	return bits
}

func portalGateCandidateMask(row *types.IndexWithScore, kb string) uint64 {
	if row == nil {
		return portalGateBitNil
	}
	var bits uint64
	if row.KnowledgeBaseID != kb {
		bits |= portalGateBitKB
	}
	if row.SourceType != types.ChunkSourceType {
		bits |= portalGateBitSourceType
	}
	// In the original failed OR, only membership remains when both fields agree.
	if bits == 0 {
		bits |= portalGateBitMembership
	}
	return bits
}

func portalGateReadChunkMask(row *types.Chunk, tenant uint64, doc, kb string) uint64 {
	if row == nil {
		return portalGateBitNil
	}
	var bits uint64
	if row.TenantID != tenant {
		bits |= portalGateBitTenant
	}
	if row.KnowledgeID != doc {
		bits |= portalGateBitDocument
	}
	if row.KnowledgeBaseID != kb {
		bits |= portalGateBitKB
	}
	if row.DeletedAt.Valid {
		bits |= portalGateBitDeleted
	}
	return bits
}

func portalGateChunkIdentityMask(row *types.Chunk, tenant uint64, doc, kb string) uint64 {
	bits := portalGateReadChunkMask(row, tenant, doc, kb)
	if row == nil {
		return bits
	}
	if !row.IsEnabled {
		bits |= portalGateBitDisabled
	}
	if row.ChunkType != types.ChunkTypeText {
		bits |= portalGateBitNonText
	}
	return bits
}

func portalGateCanonicalChunkMask(row *types.Chunk, tenant uint64, doc, kb, text string) uint64 {
	bits := portalGateChunkIdentityMask(row, tenant, doc, kb)
	if row != nil && row.Content != text {
		bits |= portalGateBitContent
	}
	return bits
}

func portalGateFinalChunkMask(row *types.Chunk, tenant uint64, doc, kb string) uint64 {
	bits := portalGateChunkIdentityMask(row, tenant, doc, kb)
	// Only digest inequality remains in the failed OR; do not recompute a hash.
	if bits == 0 {
		bits |= portalGateBitContent
	}
	return bits
}
