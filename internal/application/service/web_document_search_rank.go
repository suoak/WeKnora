package service

import (
	"context"
	"errors"
	"reflect"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/service/retriever"
	"github.com/Tencent/WeKnora/internal/types"
)

const (
	webRankPageSize       = 64
	webRankPageBudget     = 4
	webRankDocumentBudget = 64
)

type webRankAssignment struct {
	IDs    [][]string
	Scores map[string]float64
}

// Rank hints select bounded work, never authority. The native query aggregates
// all current document candidates before LIMIT; every chosen document still
// needs one complete live concrete proof before row/chunk/body selection.
func (a *webDocumentAdapters) rankedDocuments(ctx context.Context, union *access.WebTextTargetUnion,
	query string,
) (*webRankAssignment, []string, bool, error) {
	ctx, finishRank := beginWebSearchStage(ctx, "rank")
	defer finishRank()
	alternatives := union.Alternatives()
	assigned := &webRankAssignment{IDs: make([][]string, len(alternatives)), Scores: map[string]float64{}}
	var notes []string
	nativeInvalidated := false
	observed := map[string]bool{}
	trace := func(stage string, err error) {
		if !observed[stage] {
			observed[stage] = true
			observeWebSearchFailure(ctx, stage, err)
		}
	}
alternativeLoop:
	for _, target := range alternatives {
		config, err := a.store.LoadWebRetrievalConfig(ctx, target)
		if err != nil {
			continue
		}
		adapter, err := a.engine(ctx, target, config)
		if err != nil {
			continue
		}
		engine, err := adapter.Engine(ctx, target.Descriptor())
		if err != nil {
			continue
		}
		ranker := retriever.NativeWebCanonicalEngine(engine)
		if ranker == nil {
			continue
		}
		params := access.WebDocumentRankParams{
			Query: query, Limit: webRankPageSize,
			Keyword:   config.IndexingStrategy.KeywordEnabled,
			Threshold: webVectorThreshold(ctx),
		}
		var modelProof func(context.Context) error
		if config.IndexingStrategy.VectorEnabled {
			embedCtx, finishEmbedding := beginWebSearchStage(ctx, "embedding_prepare")
			modelProof, err = a.modelReadProof(embedCtx, target.Descriptor())
			if err == nil {
				params.Embedding, err = adapter.Embed(embedCtx, target.Descriptor(), query)
			}
			finishEmbedding()
			if err != nil {
				notes = append(notes, "embedding_unavailable")
			}
		}
		selected := 0
		for page := 0; page < webRankPageBudget; page++ {
			queryCtx, finishQuery := beginWebSearchStage(ctx, "rank_query")
			candidates, more, err := ranker.RankWebDocuments(queryCtx, union, params)
			finishQuery()
			if errors.Is(err, access.ErrWebDocumentIndexNotReady) {
				notes = append(notes, "index_not_ready")
			} else if errors.Is(err, access.ErrWebDocumentIndexIncomplete) {
				trace("rank_index", err)
				notes = append(notes, "body_unavailable")
			} else if err != nil {
				trace("rank_query", err)
				return nil, notes, true, err
			}
			fresh, err := a.store.LoadWebRetrievalConfig(access.WithoutPortalSnapshotReads(ctx), target)
			if err != nil || !reflect.DeepEqual(config, fresh) {
				nativeInvalidated = true
				trace("rank_config", err)
				notes = append(notes, "candidate_revalidation_failed")
				assigned = &webRankAssignment{
					IDs: make([][]string, len(alternatives)), Scores: map[string]float64{},
				}
				continue alternativeLoop
			}
			if modelProof != nil {
				if err := modelProof(ctx); err != nil {
					nativeInvalidated = true
					trace("rank_model", err)
					notes = append(notes, "candidate_revalidation_failed")
					assigned = &webRankAssignment{
						IDs: make([][]string, len(alternatives)), Scores: map[string]float64{},
					}
					continue alternativeLoop
				}
			}
			candidateIDs := make([]string, 0, len(candidates))
			for _, candidate := range candidates {
				if err := union.CheckWebDocumentRankCandidate(candidate); err != nil {
					return nil, notes, true, err
				}
				candidateIDs = append(candidateIDs, candidate.DocumentID)
			}
			filters := make([]map[string]bool, len(alternatives))
			if len(candidateIDs) > 0 {
				for index, proof := range alternatives {
					factsCtx, finishFacts := beginWebSearchStage(ctx, "rank_facts")
					facts, err := a.store.LoadWebDocumentReadFactsBatch(factsCtx, proof, candidateIDs)
					if err != nil {
						finishFacts()
						trace("rank_facts", err)
						continue
					}
					filters[index], err = proof.FilterDocumentRankHints(factsCtx, candidateIDs, facts)
					finishFacts()
					if err != nil {
						trace("rank_filter", err)
					} else if len(filters[index]) == 0 {
						trace("rank_filter_empty", access.ErrForbidden)
					}
				}
			}
			for _, candidate := range candidates {
				if selected >= webRankDocumentBudget {
					return assigned, append(notes, "candidate_cap"), true, nil
				}
				if err := union.CheckWebDocumentRankCandidate(candidate); err != nil {
					return nil, notes, true, err
				}
				params.Excluded = append(params.Excluded, candidate.DocumentID)
				admitted := false
				for index, proof := range alternatives {
					if !filters[index][candidate.DocumentID] {
						continue
					}
					documentCtx, finishDocument := beginWebSearchStage(ctx, "rank_document")
					_, _, err := a.document(documentCtx, proof, candidate.DocumentID)
					finishDocument()
					if err != nil {
						trace("rank_document", err)
						continue
					}
					assigned.IDs[index] = append(assigned.IDs[index], candidate.DocumentID)
					assigned.Scores[candidate.DocumentID] = candidate.Score
					selected++
					admitted = true
					break
				}
				if !admitted {
					notes = append(notes, "candidate_revalidation_failed")
				}
			}
			if !more {
				return assigned, notes, true, nil
			}
			if selected >= webRankDocumentBudget || page+1 == webRankPageBudget {
				notes = append(notes, "candidate_cap")
				return assigned, notes, true, nil
			}
			if ctx.Err() != nil {
				return assigned, append(notes, "timeout"), true, ctx.Err()
			}
		}
	}
	if nativeInvalidated {
		// Exhausted live alternatives must not re-enter compatibility body
		// sampling after a native rank's config/model proof was invalidated.
		return nil, notes, true, access.ErrForbidden
	}
	// A missing index/engine must preserve filename fallback. This is not a
	// native ranking fallback to an arbitrary store or a broader source scope.
	return nil, notes, false, nil
}

func (a *webDocumentAdapters) matchingFileNames(ctx context.Context, target *access.WebTextTarget,
	query string,
) ([]string, bool, error) {
	catalog, ok := a.rows.(interface {
		ListKnowledgePageIdentities(context.Context, uint64, string, *types.Pagination,
			types.KnowledgeListFilter) ([]string, int64, error)
	})
	if !ok {
		return nil, false, access.ErrForbidden
	}
	read, err := target.Context(ctx)
	if err != nil {
		return nil, false, err
	}
	d := target.Descriptor()
	ids, total, err := catalog.ListKnowledgePageIdentities(read, d.TenantID, d.ID,
		&types.Pagination{Page: 1, PageSize: 256}, types.KnowledgeListFilter{Keyword: query})
	return ids, total > int64(len(ids)), err
}
