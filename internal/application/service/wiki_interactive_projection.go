package service

import (
	"context"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
)

func (s *wikiPageService) projectWikiPages(
	ctx context.Context, pages []*types.WikiPage,
) ([]*types.WikiPage, error) {
	return repository.ProjectWikiInteractivePages(ctx, s.repo, pages)
}

// WikiLinkEndpoints is a bounded read-only batch for MCP presentation. It does
// not grant access, cache authority, or call service projection recursively.
func (s *wikiPageService) WikiLinkEndpoints(
	ctx context.Context, kb string, slugs []string,
) (map[string]*types.WikiPage, error) {
	return repository.WikiVisibleLinkEndpoints(ctx, s.repo, kb, slugs)
}

func (s *wikiPageService) projectWikiEntries(
	ctx context.Context, kb string, entries []types.WikiIndexEntry,
) ([]types.WikiIndexEntry, error) {
	if !repository.WikiInteractiveReadActive(ctx) {
		return entries, nil
	}
	pages := make([]*types.WikiPage, len(entries))
	for i, entry := range entries {
		pages[i] = &types.WikiPage{
			KnowledgeBaseID: kb, Slug: entry.Slug, Title: entry.Title,
			Summary: entry.Summary, ParentSlug: entry.ParentSlug,
			CategoryPath: entry.CategoryPath, WikiPath: entry.WikiPath,
		}
	}
	projected, err := s.projectWikiPages(ctx, pages)
	if err != nil {
		return nil, err
	}
	out := append([]types.WikiIndexEntry(nil), entries...)
	for i := range out {
		out[i].Summary, out[i].ParentSlug = projected[i].Summary, projected[i].ParentSlug
		out[i].Title, out[i].WikiPath = projected[i].Title, projected[i].WikiPath
		out[i].CategoryPath = projected[i].CategoryPath
	}
	return out, nil
}
