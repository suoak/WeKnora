package repository

import (
	"context"
	"errors"
	"regexp"
	"sort"
	"strings"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/yuin/goldmark/util"
	"gorm.io/gorm"
)

type (
	wikiInteractiveReadKey      struct{}
	wikiInteractiveOriginsKey   struct{}
	wikiInteractiveOriginErrKey struct{}
)

// WithWikiInteractiveRead marks a server read boundary, never a request grant.
// It preserves all original context authority/deadlines and cannot disable any
// guards. Generation proofs always take precedence over presentation intent.
func WithWikiInteractiveRead(ctx context.Context, origins ...string) context.Context {
	ctx = context.WithValue(ctx, wikiInteractiveReadKey{}, true)
	known, _ := ctx.Value(wikiInteractiveOriginsKey{}).([]string)
	known = append([]string(nil), known...)
	var originErr error
	if existing, ok := ctx.Value(wikiInteractiveOriginErrKey{}).(error); ok {
		originErr = existing
	}
	for _, raw := range origins {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		origin, err := wikiCanonicalOrigin(trimmed)
		if err != nil {
			if originErr == nil {
				originErr = err
			}
			continue
		}
		known = append(known, origin)
	}
	ctx = context.WithValue(ctx, wikiInteractiveOriginsKey{}, known)
	if originErr != nil {
		ctx = context.WithValue(ctx, wikiInteractiveOriginErrKey{}, originErr)
	}
	return ctx
}

func wikiInteractiveOriginContextError(ctx context.Context) error {
	if err, _ := ctx.Value(wikiInteractiveOriginErrKey{}).(error); err != nil {
		return err
	}
	return nil
}

func WikiInteractiveReadActive(ctx context.Context) bool {
	marked, _ := ctx.Value(wikiInteractiveReadKey{}).(bool)
	_, generating := WikiMCPGenerationTenant(ctx)
	return marked && !generating
}

const wikiInteractiveEndpointLimit = 2048

var interactiveWikiLink = regexp.MustCompile(`\[\[((?:\\.|[^\]\\\r\n])+)\]\]`)

func wikiInteractiveLinkSlug(match string) string {
	name := strings.TrimSuffix(strings.TrimPrefix(match, "[["), "]]")
	name, _, _ = strings.Cut(name, "|")
	name = strings.TrimSuffix(name, "\\") // Canonical table syntax uses an escaped alias separator.
	name = string(util.UnescapePunctuations([]byte(name)))
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(name)), " ", "-")
}

// WikiInteractiveEndpointSlugs is bounded and shared by the service and MCP
// renderer. Local Markdown routes are withheld entirely: they are not the
// canonical [[same-KB-slug]] protocol and cannot infer cross-KB authority.
func WikiInteractiveEndpointSlugs(pages []*types.WikiPage) ([]string, error) {
	return WikiInteractiveEndpointSlugsWithContext(context.Background(), pages)
}

func WikiInteractiveEndpointSlugsWithContext(ctx context.Context, pages []*types.WikiPage) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := wikiInteractiveOriginContextError(ctx); err != nil {
		return nil, err
	}
	set := map[string]bool{}
	add := func(slug string) {
		if slug != "" && len(slug) <= 255 {
			set[slug] = true
		}
	}
	for _, page := range pages {
		if page == nil {
			continue
		}
		add(page.ParentSlug)
		for _, slug := range append(append([]string{}, page.InLinks...), page.OutLinks...) {
			add(slug)
		}
		texts := append([]string{page.Title, page.Content, page.Summary, page.WikiPath}, page.Aliases...)
		texts = append(texts, page.CategoryPath...)
		for _, text := range texts {
			matches := interactiveWikiLink.FindAllString(text, wikiInteractiveEndpointLimit+1)
			if len(matches) > wikiInteractiveEndpointLimit {
				return nil, ErrWikiMCPUnverified
			}
			for _, match := range matches {
				add(wikiInteractiveLinkSlug(match))
			}
			links, err := wikiInteractiveURLLinks(ctx, text, page.KnowledgeBaseID)
			if err != nil {
				return nil, err
			}
			for _, link := range links {
				add(link.slug)
			}
		}
		if len(set) > wikiInteractiveEndpointLimit {
			return nil, ErrWikiMCPUnverified
		}
	}
	ids := make([]string, 0, len(set))
	for id := range set {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids, nil
}

// WikiVisibleLinkEndpoints performs only same-KB guarded batch reads. There is
// no recursive service/AfterFind projection, no raw SQL authority bypass and no
// endpoint body in the projected page. Normal AfterFind verifies original rows.
func WikiVisibleLinkEndpoints(
	ctx context.Context, repo interfaces.WikiPageRepository, kb string, slugs []string,
) (map[string]*types.WikiPage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !WikiInteractiveReadActive(ctx) || len(slugs) > wikiInteractiveEndpointLimit {
		return nil, ErrWikiMCPUnverified
	}
	r, ok := repo.(*wikiPageRepository)
	if !ok {
		return nil, ErrWikiMCPUnverified
	}
	visible := map[string]*types.WikiPage{}
	for _, slug := range slugs {
		if slug == "" || len(slug) > 255 {
			return nil, ErrWikiMCPUnverified
		}
	}
	for start := 0; start < len(slugs); start += 64 {
		var pages []*types.WikiPage
		err := wikiBrowserPageDB(ctx, r.db).Model(&types.WikiPage{}).Where(
			"knowledge_base_id=? AND slug IN ? AND status<>?", kb, slugs[start:min(start+64, len(slugs))],
			types.WikiPageStatusArchived,
		).Scan(&pages).Error
		if err != nil {
			return nil, err
		} // Dependency/DB/cancellation are never hidden.
		for _, page := range pages {
			if page.KnowledgeBaseID != kb {
				return nil, ErrWikiMCPInputsChanged
			}
			// Scan preserves query filtering and lets us run the COMPLETE
			// original-row guard for each endpoint. A pure denied endpoint may
			// be omitted without dropping healthy neighbours; mixed/operational
			// errors discard the entire result. No unvalidated row is returned.
			check := types.WithWikiMetadataOutputRead(ctx)
			if err := page.AfterFind(r.db.WithContext(check).Session(&gorm.Session{NewDB: true})); err != nil {
				if WikiLinkReadDenied(err) {
					continue
				}
				return nil, err
			}
			visible[page.Slug] = page
		}
	}
	return visible, nil
}

// ProjectWikiPageEndpoints deep-copies every nested field before presenting
// links. Original rows, cached objects, ETags and storage seals are not changed.
func ProjectWikiPageEndpoints(page *types.WikiPage, visible map[string]*types.WikiPage) *types.WikiPage {
	projected, _ := ProjectWikiPageEndpointsInContext(context.Background(), page, visible)
	return projected
}

func ProjectWikiPageEndpointsInContext(
	ctx context.Context, page *types.WikiPage, visible map[string]*types.WikiPage,
) (*types.WikiPage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := wikiInteractiveOriginContextError(ctx); err != nil {
		return nil, err
	}
	if page == nil {
		return nil, nil
	}
	copy := *page
	copy.Aliases = append(types.StringArray(nil), page.Aliases...)
	copy.SourceRefs = append(types.StringArray(nil), page.SourceRefs...)
	copy.ChunkRefs = append(types.StringArray(nil), page.ChunkRefs...)
	copy.CategoryPath = append(types.StringArray(nil), page.CategoryPath...)
	copy.PageMetadata = append(types.JSON(nil), page.PageMetadata...)
	copy.PlannedFolderPath = append([]string(nil), page.PlannedFolderPath...)
	allowed := func(slug string) bool {
		endpoint := visible[slug]
		return endpoint != nil && endpoint.Slug == slug && endpoint.KnowledgeBaseID == page.KnowledgeBaseID
	}
	filter := func(slugs []string, incoming bool) types.StringArray {
		out := types.StringArray{}
		for _, slug := range slugs {
			if allowed(slug) {
				if incoming {
					linked := false
					for _, target := range visible[slug].OutLinks {
						linked = linked || target == page.Slug
					}
					if !linked {
						continue
					} // A historical backlink cache is not a current edge.
				}
				out = append(out, slug)
			}
		}
		return out
	}
	copy.InLinks, copy.OutLinks = filter(page.InLinks, true), filter(page.OutLinks, false)
	if copy.ParentSlug != "" && !allowed(copy.ParentSlug) {
		copy.ParentSlug = ""
	}
	clean := func(text string) (string, error) {
		links, err := wikiInteractiveURLLinks(ctx, text, page.KnowledgeBaseID)
		if err != nil {
			return "", err
		}
		text = wikiRenderURLLinks(text, links, allowed)
		text = interactiveWikiLink.ReplaceAllStringFunc(text, func(match string) string {
			if !allowed(wikiInteractiveLinkSlug(match)) {
				return ""
			}
			return match
		})
		return text, nil
	}
	for _, field := range []*string{&copy.Title, &copy.Content, &copy.Summary, &copy.WikiPath} {
		value, err := clean(*field)
		if err != nil {
			return nil, err
		}
		*field = value
	}
	for i := range copy.Aliases {
		value, err := clean(copy.Aliases[i])
		if err != nil {
			return nil, err
		}
		copy.Aliases[i] = value
	}
	for i := range copy.CategoryPath {
		value, err := clean(copy.CategoryPath[i])
		if err != nil {
			return nil, err
		}
		copy.CategoryPath[i] = value
	}
	return &copy, nil
}

// ProjectWikiInteractivePages preserves page count/order/cursors, projecting
// endpoint fields only after callers have completed original-row validation.
func ProjectWikiInteractivePages(
	ctx context.Context, repo interfaces.WikiPageRepository, pages []*types.WikiPage,
) ([]*types.WikiPage, error) {
	if !WikiInteractiveReadActive(ctx) {
		return pages, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := wikiInteractiveOriginContextError(ctx); err != nil {
		return nil, err
	}
	groups := map[string][]*types.WikiPage{}
	for _, page := range pages {
		if page != nil {
			groups[page.KnowledgeBaseID] = append(groups[page.KnowledgeBaseID], page)
		}
	}
	byKB := map[string]map[string]*types.WikiPage{}
	for kb, group := range groups {
		slugs, err := WikiInteractiveEndpointSlugsWithContext(ctx, group)
		if err != nil {
			return nil, err
		}
		visible := map[string]*types.WikiPage{}
		if len(slugs) > 0 {
			visible, err = WikiVisibleLinkEndpoints(ctx, repo, kb, slugs)
			if err != nil {
				return nil, err
			}
		}
		byKB[kb] = visible
	}
	out := make([]*types.WikiPage, len(pages))
	for i, page := range pages {
		if page != nil {
			if r, ok := repo.(*wikiPageRepository); ok && page.ID != "" {
				// Recheck the caller's original row after endpoint selection too.
				// Use a copy: guards may attach read stamps, never mutate a signed
				// cached object. Synthetic index entries keep their SQL read proof.
				checked := *page
				if err := checked.AfterFind(r.db.WithContext(ctx).Session(&gorm.Session{NewDB: true})); err != nil {
					return nil, err
				}
			}
			projected, err := ProjectWikiPageEndpointsInContext(ctx, page, byKB[page.KnowledgeBaseID])
			if err != nil {
				return nil, err
			}
			out[i] = projected
		}
	}
	if r, ok := repo.(*wikiPageRepository); ok {
		if err := types.CheckLegacyReadScope(r.db.WithContext(ctx)); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Only pure denial chains may be omitted. Joined operational errors propagate.
func WikiLinkReadDenied(err error) bool {
	if err == nil {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		if len(causes) == 0 {
			return false
		}
		for _, cause := range causes {
			if !WikiLinkReadDenied(cause) {
				return false
			}
		}
		return true
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return WikiLinkReadDenied(wrapped.Unwrap())
	}
	return errors.Is(err, ErrWikiPageNotFound) || errors.Is(err, gorm.ErrRecordNotFound) ||
		errors.Is(err, ErrWikiMCPUnverified) || errors.Is(err, types.ErrAssetNotVisible) ||
		errors.Is(err, types.ErrLegacySourceRestricted) || errors.Is(err, types.ErrPrivateKnowledgeBase)
}
