package tools

import (
	"context"
	"errors"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

// One Execute owns this bounded cache. Seen-summary/session caches never grant
// endpoint authority, and denied endpoints are never registered or rendered.
type wikiToolLinkProjection struct {
	service interfaces.WikiPageService
	scopes  []WikiScope
	tags    knowledgeTagsFetcher
	read    map[string]bool
	visible map[string]*types.WikiPage
}

func (p *wikiToolLinkProjection) project(
	ctx context.Context, page *types.WikiPage, kb string,
) (*types.WikiPage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p.read == nil {
		p.read = map[string]bool{}
		p.visible = map[string]*types.WikiPage{}
	}
	slugs, err := repository.WikiInteractiveEndpointSlugsWithContext(ctx, []*types.WikiPage{page})
	if err != nil {
		return nil, err
	}
	missing := []string{}
	for _, slug := range slugs {
		if !p.read[seenLinkKey(kb, slug)] {
			missing = append(missing, slug)
		}
	}
	if len(p.read)+len(missing) > 2048 {
		return nil, repository.ErrWikiMCPUnverified
	}
	endpoints := map[string]*types.WikiPage{}
	if batch, ok := p.service.(interface {
		WikiLinkEndpoints(context.Context, string, []string) (map[string]*types.WikiPage, error)
	}); ok {
		if len(missing) > 0 {
			endpoints, err = batch.WikiLinkEndpoints(ctx, kb, missing)
		}
		if err != nil {
			return nil, err
		}
	} else {
		// Non-production adapters must still prove every exposed endpoint.
		// Keep this compatibility path bounded, rather than an unbounded N+1.
		if len(missing) > 64 {
			return nil, repository.ErrWikiMCPUnverified
		}
		for _, slug := range missing {
			endpoint, err := p.service.GetPageBySlug(ctx, kb, slug)
			if err != nil {
				if repository.WikiLinkReadDenied(err) {
					continue
				}
				return nil, err
			}
			if endpoint != nil {
				endpoints[slug] = endpoint
			}
		}
	}
	for _, slug := range missing {
		key := seenLinkKey(kb, slug)
		p.read[key] = true
		endpoint := endpoints[slug]
		if endpoint == nil {
			continue
		}
		if endpoint.KnowledgeBaseID != kb || endpoint.Slug != slug {
			return nil, repository.ErrWikiMCPInputsChanged
		}
		allowed := false
		for _, scope := range p.scopes {
			if scope.KnowledgeBaseID != kb {
				continue
			}
			ok, err := pagePassesWikiScope(ctx, endpoint, scope, p.tags)
			if err != nil {
				if wikiToolLinkScopeDenied(err) {
					continue
				}
				return nil, err
			}
			allowed = allowed || ok
		}
		if allowed {
			p.visible[key] = endpoint
		}
	}
	visible := map[string]*types.WikiPage{}
	for _, slug := range slugs {
		if endpoint := p.visible[seenLinkKey(kb, slug)]; endpoint != nil {
			visible[slug] = endpoint
		}
	}
	return repository.ProjectWikiPageEndpointsInContext(ctx, page, visible)
}

func wikiToolLinkScopeDenied(err error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		if len(causes) == 0 {
			return false
		}
		for _, cause := range causes {
			if !wikiToolLinkScopeDenied(cause) {
				return false
			}
		}
		return true
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return wikiToolLinkScopeDenied(wrapped.Unwrap())
	}
	return errors.Is(err, access.ErrForbidden) || repository.WikiLinkReadDenied(err)
}
