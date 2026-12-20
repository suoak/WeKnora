package service

import (
	"context"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
)

// The existing read-only shared adapter must preserve its document selection
// and store proofs for link batches too. Do not unwrap it to an owner's base
// reader or inherit a browser snapshot from another workspace.
func (s *agentSharedWikiReader) WikiLinkEndpoints(
	ctx context.Context, id string, slugs []string,
) (map[string]*types.WikiPage, error) {
	if !repository.WikiInteractiveReadActive(ctx) || len(slugs) > 2048 {
		return nil, repository.ErrWikiMCPUnverified
	}
	kb, err := s.sharedKB(ctx, id)
	if err != nil {
		return nil, err
	}
	if kb == nil {
		return s.service.WikiLinkEndpoints(ctx, id, slugs)
	}
	ctx = repository.WithWikiReadProofSession(ctx)
	documents, err := s.documentIDs(ctx, kb)
	if err != nil {
		return nil, err
	}
	visible := map[string]*types.WikiPage{}
	for start := 0; start < len(slugs); start += 64 {
		batch := slugs[start:min(start+64, len(slugs))]
		pages, _, err := s.store.VerifiedLinkedPages(ctx, kb.TenantID, id, documents, batch)
		if err != nil {
			return nil, err
		}
		wanted := map[string]bool{}
		for _, slug := range batch {
			wanted[slug] = true
		}
		for _, page := range pages {
			if page == nil || page.TenantID != kb.TenantID || page.KnowledgeBaseID != id || !wanted[page.Slug] {
				return nil, access.ErrForbidden
			}
			visible[page.Slug] = page
		}
		if len(pages) > 0 {
			if err := s.store.RevalidatePages(ctx, kb.TenantID, id, documents, pages); err != nil {
				return nil, err
			}
		}
		if scope, strict, err := access.WebKnowledgeReadScopeFromContext(ctx); strict {
			if err != nil {
				return nil, err
			}
			for _, page := range pages {
				if err := scope.CheckSourceDocuments(ctx, id, page.SourceKnowledgeIDs()); err != nil {
					return nil, err
				}
			}
		}
	}
	if err := access.AuthorizeKBAccess(ctx, s.service.kbShareService, []*types.KnowledgeBase{kb}); err != nil {
		return nil, err
	}
	return visible, nil
}
