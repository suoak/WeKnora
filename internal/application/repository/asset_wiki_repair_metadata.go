package repository

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var errAssetWikiNavigationUnsupported = errors.New("wiki_asset_navigation_unproved")

// Only ASCII slug separators and case are interchangeable. Do not strip hash
// tails, translate, stem, or treat a model's claim as evidence for an old name.
func assetWikiPhrase(s string) string {
	return strings.ToLower(strings.Join(strings.FieldsFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || r == '-' || r == '_'
	}), " "))
}

func assetWikiHasPhrase(texts []string, phrase string) bool {
	phrase = assetWikiPhrase(phrase)
	if phrase == "" {
		return false
	}
	for _, text := range texts {
		text = assetWikiPhrase(text)
		for start := 0; start < len(text); {
			i := strings.Index(text[start:], phrase)
			if i < 0 {
				break
			}
			i += start
			end := i + len(phrase)
			// A suffix embedded in another name is not independent evidence.
			first, _ := utf8.DecodeRuneInString(phrase)
			last, _ := utf8.DecodeLastRuneInString(phrase)
			before, _ := utf8.DecodeLastRuneInString(text[:i])
			after, _ := utf8.DecodeRuneInString(text[end:])
			left := i == 0 || assetWikiPhraseBoundary(before, first)
			right := end == len(text) || assetWikiPhraseBoundary(after, last)
			if left && right {
				return true
			}
			start = i + 1
		}
	}
	return false
}

func assetWikiPhraseBoundary(neighbour, edge rune) bool {
	if unicode.IsMark(neighbour) {
		return false
	}
	if !unicode.IsLetter(neighbour) && !unicode.IsDigit(neighbour) {
		return true
	}
	// Han prose does not delimit subjects with spaces. Require the exact
	// source substring, but allow its boundary within a continuous Han span
	// or at a Han/Latin script transition; Latin word substrings stay denied.
	return unicode.Is(unicode.Han, neighbour) || unicode.Is(unicode.Han, edge)
}

func assetWikiRouteSupported(texts, sources []string, pageType, route string) bool {
	if pageType == types.WikiPageTypeIndex && route == "index" {
		return true // The fixed server index route contains no source label.
	}
	prefix, name, ok := strings.Cut(route, "/")
	if !ok || prefix != pageType || !types.IsValidWikiPageType(prefix) || strings.Contains(name, "/") {
		return false
	}
	if pageType == types.WikiPageTypeSummary {
		for _, id := range sources {
			if name == id {
				return true // Current contributor identity, never a withdrawn document ID.
			}
		}
	}
	return assetWikiHasPhrase(texts, name)
}

// Recomputed before admission and under the existing publication locks. Only
// complete bounded CURRENT source inputs participate; never a retained body.
// The digest also pins folder/parent rows absent from the page content seal.
func assetWikiRepairNavigation(tx *gorm.DB, page *types.WikiPage, sources []string) (string, error) {
	return assetWikiRepairNavigationSelected(tx, page, sources, nil)
}

func assetWikiRepairNavigationSelected(tx *gorm.DB, page *types.WikiPage, sources []string,
	capture *wikiSelectedCapture,
) (string, error) {
	if err := tx.Statement.Context.Err(); err != nil {
		return "", err
	}
	if capture != nil && (capture.proof.Tenant != page.TenantID || capture.proof.KB != page.KnowledgeBaseID ||
		!wikiSamePool(capture.db.Statement.ConnPool, tx.Statement.ConnPool)) {
		return "", ErrWikiMCPInputsChanged
	}
	if len(sources) == 0 || len(sources) > wikiSourceInputRows {
		return "", errAssetWikiNavigationUnsupported
	}
	for _, id := range sources {
		if err := types.CheckAssetDocumentRead(tx, id, page.KnowledgeBaseID); err != nil {
			return "", err
		}
	}
	reader := newWikiSourceInputs(tx, sources)
	docs, err := reader.boundedRows("knowledges", "id,title", "id IN ? AND deleted_at IS NULL", sources)
	if err != nil {
		return "", err
	}
	chunks, err := reader.boundedRows("chunks", "id,content", "knowledge_id IN ? AND deleted_at IS NULL "+
		"AND is_enabled=true AND chunk_type IN ('','text','image_ocr')", sources)
	if err != nil {
		return "", err
	}
	if len(docs) != len(sources) || len(chunks) == 0 {
		return "", errAssetWikiNavigationUnsupported
	}
	texts := make([]string, 0, len(docs)+len(chunks))
	for _, doc := range docs {
		texts = append(texts, assetWikiSourceText(doc["title"]))
	}
	for _, chunk := range chunks {
		texts = append(texts, assetWikiSourceText(chunk["content"]))
	}
	if !assetWikiRouteSupported(texts, sources, page.PageType, page.Slug) {
		return "", errAssetWikiNavigationUnsupported
	}
	for _, label := range page.CategoryPath {
		if !assetWikiHasPhrase(texts, label) {
			return "", errAssetWikiNavigationUnsupported
		}
	}
	var folder types.WikiFolder
	if page.FolderID != "" {
		err := tx.Clauses(clause.Locking{Strength: "SHARE"}).Where(
			"id=? AND tenant_id=? AND knowledge_base_id=?", page.FolderID, page.TenantID, page.KnowledgeBaseID,
		).Take(&folder).Error
		if WikiLinkReadDenied(err) {
			return "", errAssetWikiNavigationUnsupported
		}
		if err != nil {
			return "", err
		}
		if wikiDigest(types.WikiFolderPathSegments(folder.Path)) != wikiDigest([]string(page.CategoryPath)) {
			return "", errAssetWikiNavigationUnsupported
		}
	}
	var parent types.WikiPage
	if page.ParentSlug != "" {
		if page.ParentSlug == page.Slug {
			return "", errAssetWikiNavigationUnsupported
		}
		// Parent text is never generator input. Current contributor proof must
		// independently authorize the endpoint, and its complete row is pinned.
		err := tx.Clauses(clause.Locking{Strength: "SHARE"}).Where(
			"slug=? AND tenant_id=? AND knowledge_base_id=?", page.ParentSlug, page.TenantID, page.KnowledgeBaseID,
		).Take(&parent).Error
		if WikiLinkReadDenied(err) && capture != nil {
			// Inspection only, after the ordinary read has denied. No row is
			// returned to a caller or generator before complete selected proof.
			// Preserve the existing physical-row SHARE lock and exact scope.
			var rows []*types.WikiPage
			sql := "SELECT * FROM wiki_pages WHERE slug=? AND tenant_id=? AND knowledge_base_id=? AND deleted_at IS NULL LIMIT 2"
			if tx.Name() == "postgres" {
				sql += " FOR SHARE"
			}
			err = tx.Raw(sql, page.ParentSlug, page.TenantID, page.KnowledgeBaseID).Scan(&rows).Error
			if err == nil {
				if len(rows) != 1 || rows[0].ID == page.ID {
					return "", errAssetWikiNavigationUnsupported
				}
				parent = *rows[0]
			}
		}
		if WikiLinkReadDenied(err) {
			return "", errAssetWikiNavigationUnsupported
		}
		if err != nil {
			return "", err
		}
		if !assetWikiRouteSupported(texts, sources, parent.PageType, parent.Slug) {
			return "", errAssetWikiNavigationUnsupported
		}
		proof, err := wikiDependenciesSelected(tx, page.KnowledgeBaseID, nil, sourceIDSet(sources))
		if err != nil {
			return "", err
		}
		verify := func() error { return verifyWikiProof(tx, &parent, proof, false, nil) }
		if capture != nil {
			verify = func() error { return capture.verify(&parent, sourceIDSet(sources)) }
		}
		if err := verify(); err != nil {
			if WikiLinkReadDenied(err) {
				return "", errAssetWikiNavigationUnsupported
			}
			return "", err
		}
	}
	return wikiDigest([]any{
		page.Slug, page.FolderID, page.CategoryPath, page.ParentSlug, folder, parent, docs, chunks,
	}), nil
}

func assetWikiSourceText(value any) string {
	switch text := value.(type) {
	case string:
		return text
	case []byte:
		return string(text)
	default:
		return "" // SQL NULL/type surprises never fabricate textual evidence.
	}
}

func sourceIDSet(ids []string) map[string]bool {
	set := make(map[string]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return set
}
