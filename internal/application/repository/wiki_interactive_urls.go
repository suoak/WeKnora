package repository

import (
	"context"
	"io"
	"net"
	"net/url"
	"path"
	"sort"
	"strings"
	"unicode"

	"github.com/yuin/goldmark/util"
	"golang.org/x/net/html"
)

type wikiURLLink struct {
	start, end int
	slug       string
}

func WikiHasInternalLink(ctx context.Context, kb, text string) (bool, error) {
	if interactiveWikiLink.MatchString(text) {
		return true, nil
	}
	links, err := wikiInteractiveURLLinks(ctx, text, kb)
	return len(links) > 0, err
}

func wikiLinkOrigin(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return ""
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	port := u.Port()
	if port != "" && !(u.Scheme == "http" && port == "80") && !(u.Scheme == "https" && port == "443") {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return strings.ToLower(u.Scheme) + "://" + host
}

// Origins come only from the existing server configuration. They classify
// URLs, never grant page authority. No URL is fetched and request Host/Origin
// headers cannot exempt a link from redaction.
func wikiInternalURL(ctx context.Context, raw, kb string) (string, bool) {
	raw = strings.TrimSpace(html.UnescapeString(raw))
	// Browser special-URL resolution treats path/authority backslashes as
	// separators, not an exemption from endpoint privacy. Query bytes remain
	// unchanged. No stored route is renamed and no request is sent here.
	lower := strings.ToLower(raw)
	if strings.HasPrefix(lower, "http:") || strings.HasPrefix(lower, "https:") || !strings.Contains(raw, ":") {
		end := strings.IndexAny(raw, "?#")
		if end < 0 {
			end = len(raw)
		}
		raw = strings.ReplaceAll(raw[:end], "\\", "/") + raw[end:]
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", strings.Contains(raw, "wiki/") || strings.Contains(raw, "/platform/knowledge-bases/")
	}
	if u.Scheme != "" && u.Scheme != "http" && u.Scheme != "https" {
		return "", false
	}
	if u.Opaque != "" && strings.Contains(strings.ToLower(u.Opaque), "wiki") {
		return "", true
	}
	absolute := u.IsAbs() || u.Host != ""
	origins, _ := ctx.Value(wikiInteractiveOriginsKey{}).([]string)
	if absolute && len(origins) > 0 {
		// URL userinfo is not part of a browser origin and cannot turn an
		// own-app endpoint into an unrelated external URL. It grants no rights.
		originURL := *u
		originURL.User = nil
		origin := wikiLinkOrigin(originURL.String())
		same := false
		for _, known := range origins {
			same = same || known == origin
			if u.Scheme == "" && u.Host != "" {
				base, _ := url.Parse(known)
				candidate := *u
				candidate.User = nil
				candidate.Scheme = base.Scheme
				same = same || wikiLinkOrigin(candidate.String()) == known
			}
		}
		if !same {
			return "", false
		}
	}
	p := path.Clean("/" + strings.TrimPrefix(strings.ReplaceAll(u.Path, "\\", "/"), "/"))
	if strings.HasPrefix(p, "/api/v1/knowledgebase/") || strings.HasPrefix(p, "/knowledgebase/") {
		value := strings.TrimPrefix(strings.TrimPrefix(p, "/api/v1/knowledgebase/"), "/knowledgebase/")
		id, rest, ok := strings.Cut(value, "/")
		if !ok || id != kb {
			return "", true
		}
		if !strings.HasPrefix(rest, "wiki/pages/") {
			return "", strings.HasPrefix(rest, "wiki/")
		}
		return strings.TrimPrefix(rest, "wiki/pages/"), true
	}
	if strings.HasPrefix(p, "/platform/knowledge-bases/") && u.Query().Get("slug") != "" {
		if strings.TrimPrefix(p, "/platform/knowledge-bases/") != kb {
			return "", true
		}
		return u.Query().Get("slug"), true
	}
	if strings.HasPrefix(p, "/wiki/") {
		slug := strings.TrimPrefix(p, "/wiki/")
		slug = strings.TrimPrefix(slug, kb+"/")
		prefix, _, _ := strings.Cut(slug, "/")
		switch prefix {
		case "concept", "entity", "summary", "synthesis", "comparison", "index":
			return slug, true
		}
		if !absolute {
			return "", true
		}
	}
	return "", false
}

// Scan supported Markdown destinations with bounded nesting/work, then use the
// HTML tokenizer for actual <a>/<area>/<img> links. No unbounded regex replaces
// arbitrary HTML and unrelated external links remain byte-identical.
func wikiInteractiveURLLinks(ctx context.Context, text, kb string) ([]wikiURLLink, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(text) > 8<<20 {
		return nil, ErrWikiMCPUnverified
	}
	links := []wikiURLLink{}
	references, err := wikiReferenceURLLinks(ctx, text, kb)
	if err != nil {
		return nil, err
	}
	links = append(links, references...)
	gfm, err := wikiInteractiveGFMURLs(ctx, text, kb)
	if err != nil {
		return nil, err
	}
	links = append(links, gfm...)
	work := 0
	for i := 0; i < len(text); i++ {
		if text[i] != '[' || i > 0 && text[i-1] == '\\' {
			continue
		}
		if i+1 < len(text) && text[i+1] == '[' {
			i++
			continue
		}
		start := i
		if i > 0 && text[i-1] == '!' {
			start--
		}
		endLabel := -1
		depth := 1
		for j := i + 1; j < len(text) && j-i <= 4096; j++ {
			work++
			if work > 8<<20 {
				return nil, ErrWikiMCPUnverified
			}
			if text[j] == '\\' {
				j++
				continue
			}
			if text[j] == '[' {
				depth++
				if depth > 16 {
					break
				}
			}
			if text[j] == ']' {
				depth--
				if depth == 0 {
					endLabel = j
					break
				}
			}
		}
		if endLabel < 0 || endLabel+1 >= len(text) || text[endLabel+1] != '(' {
			continue
		}
		end := -1
		depth = 1
		for j := endLabel + 2; j < len(text) && j-endLabel <= 4096; j++ {
			work++
			if work > 8<<20 {
				return nil, ErrWikiMCPUnverified
			}
			if text[j] == '\\' {
				j++
				continue
			}
			if text[j] == '(' {
				depth++
				if depth > 16 {
					break
				}
			}
			if text[j] == ')' {
				depth--
				if depth == 0 {
					end = j + 1
					break
				}
			}
		}
		if end < 0 {
			continue
		}
		destination := strings.TrimSpace(text[endLabel+2 : end-1])
		if strings.HasPrefix(destination, "<") {
			if at := strings.IndexByte(destination, '>'); at >= 0 {
				destination = destination[1:at]
			}
		} else {
			if space := strings.IndexFunc(destination, unicode.IsSpace); space >= 0 {
				destination = destination[:space]
			}
		}
		destination = string(util.UnescapePunctuations([]byte(destination)))
		if slug, internal := wikiInternalURL(ctx, destination, kb); internal {
			links = append(links, wikiURLLink{start: start, end: end, slug: slug})
		}
		i = end - 1
		if len(links) > wikiInteractiveEndpointLimit {
			return nil, ErrWikiMCPUnverified
		}
	}
	z := html.NewTokenizer(strings.NewReader(text))
	position, active, tokens := 0, -1, 0
	activeSlug := ""
	for {
		kind := z.Next()
		raw := z.Raw()
		start := position
		position += len(raw)
		tokens++
		if tokens > 1<<16 {
			return nil, ErrWikiMCPUnverified
		}
		if kind == html.ErrorToken {
			if z.Err() != io.EOF {
				return nil, z.Err()
			}
			if active >= 0 {
				links = append(links, wikiURLLink{active, len(text), activeSlug})
			}
			break
		}
		if kind != html.StartTagToken && kind != html.SelfClosingTagToken && kind != html.EndTagToken {
			continue
		}
		token := z.Token()
		if token.Data == "a" {
			if active >= 0 {
				links = append(links, wikiURLLink{active, start, activeSlug})
				active = -1
			}
			if kind == html.EndTagToken {
				if len(links) > 0 && links[len(links)-1].end == start {
					links[len(links)-1].end = position
				}
				continue
			}
		}
		if kind == html.EndTagToken {
			continue
		}
		if token.Data != "a" && token.Data != "area" && token.Data != "img" {
			continue
		}
		for _, attr := range token.Attr {
			if attr.Key != "href" && !(token.Data == "img" && attr.Key == "src") {
				continue
			}
			if slug, internal := wikiInternalURL(ctx, attr.Val, kb); internal {
				if token.Data == "a" {
					active, activeSlug = start, slug
				} else {
					links = append(links, wikiURLLink{start, position, slug})
				}
			}
		}
		if len(links) > wikiInteractiveEndpointLimit {
			return nil, ErrWikiMCPUnverified
		}
	}
	if len(links) > wikiInteractiveEndpointLimit {
		return nil, ErrWikiMCPUnverified
	}
	sort.Slice(links, func(i, j int) bool {
		if links[i].start != links[j].start {
			return links[i].start < links[j].start
		}
		return links[i].end > links[j].end
	})
	return links, nil
}

// Reference definitions and their uses carry the same endpoint authority as
// inline Markdown. Bound both syntax spans and the number of references; the
// definition itself is removed too, so its URL cannot survive as plain text.
func wikiReferenceURLLinks(ctx context.Context, text, kb string) ([]wikiURLLink, error) {
	type reference struct{ slug string }
	definitions := map[string]reference{}
	normalize := func(s string) string { return strings.ToLower(strings.Join(strings.Fields(s), " ")) }
	links := []wikiURLLink{}
	work := 0
	closeBracket := func(start int) (int, error) {
		if err := ctx.Err(); err != nil {
			return -1, err
		}
		window := text[start:min(len(text), start+4097)]
		at := strings.IndexByte(window, ']')
		if at < 0 {
			work += len(window)
		} else {
			work += at + 1
		}
		if work > 16<<20 {
			return -1, ErrWikiMCPUnverified
		}
		return at, nil
	}
	for start, lines := 0, 0; start < len(text); lines++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if lines > 1<<16 {
			return nil, ErrWikiMCPUnverified
		}
		end := strings.IndexByte(text[start:], '\n')
		if end < 0 {
			end = len(text)
		} else {
			end += start + 1
		}
		line := text[start:end]
		work += len(line)
		if work > 16<<20 {
			return nil, ErrWikiMCPUnverified
		}
		trimmed := strings.TrimLeft(line, " ")
		if len(line)-len(trimmed) <= 3 && strings.HasPrefix(trimmed, "[") {
			if at := strings.Index(trimmed, "]:"); at > 1 && at <= 4096 {
				label := normalize(trimmed[1:at])
				destination := strings.TrimSpace(trimmed[at+2:])
				if strings.HasPrefix(destination, "<") {
					if close := strings.IndexByte(destination, '>'); close >= 0 {
						destination = destination[1:close]
					}
				} else if space := strings.IndexFunc(destination, unicode.IsSpace); space >= 0 {
					destination = destination[:space]
				}
				destination = string(util.UnescapePunctuations([]byte(destination)))
				if slug, internal := wikiInternalURL(ctx, destination, kb); internal {
					if previous, exists := definitions[label]; exists && previous.slug != slug {
						slug = ""
					}
					definitions[label] = reference{slug}
					links = append(links, wikiURLLink{start, end, slug})
					if len(links) > wikiInteractiveEndpointLimit {
						return nil, ErrWikiMCPUnverified
					}
				}
			}
		}
		start = end
	}
	for i := 0; i < len(text); i++ {
		if text[i] != '[' || i > 0 && text[i-1] == '\\' {
			continue
		}
		at, err := closeBracket(i + 1)
		if err != nil {
			return nil, err
		}
		if at < 0 || at > 4096 {
			continue
		}
		end := i + at + 2
		label := text[i+1 : end-1]
		if strings.ContainsAny(label, "[\r\n") {
			continue
		}
		if end < len(text) && (text[end] == '(' || text[end] == ':') {
			continue
		}
		if end < len(text) && text[end] == '[' {
			close, err := closeBracket(end + 1)
			if err != nil {
				return nil, err
			}
			if close < 0 || close > 4096 {
				continue
			}
			if close > 0 {
				label = text[end+1 : end+1+close]
			}
			end += close + 2
		}
		if ref, ok := definitions[normalize(label)]; ok {
			start := i
			if i > 0 && text[i-1] == '!' {
				start--
			}
			links = append(links, wikiURLLink{start, end, ref.slug})
			if len(links) > wikiInteractiveEndpointLimit {
				return nil, ErrWikiMCPUnverified
			}
		}
		i = end - 1
	}
	return links, nil
}

func wikiRenderURLLinks(text string, links []wikiURLLink, allowed func(string) bool) string {
	var out strings.Builder
	last := 0
	for _, link := range links {
		if link.start < last || allowed(link.slug) {
			continue
		}
		out.WriteString(text[last:link.start])
		last = link.end
	}
	if last == 0 {
		return text
	}
	out.WriteString(text[last:])
	return out.String()
}
