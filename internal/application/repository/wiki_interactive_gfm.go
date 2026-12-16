package repository

import (
	"context"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Pinned contract: frontend/package-lock.json marked17.0.5, WikiBrowser.vue
// marked.parse({breaks:true,async:false}). This scanner mirrors its Ke URI
// autolink and N.url/_backpedal rules; it never fetches a URL. Work is bounded
// before scanning and each URL is capped at4096 bytes. Differential fixtures
// cover the renderer's parentheses, punctuation and entity backpedalling.
func wikiInteractiveGFMURLs(ctx context.Context, text, kb string) ([]wikiURLLink, error) {
	links := []wikiURLLink{}
	work := 0
	for i := 0; i < len(text); i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if text[i] == '<' {
			end := strings.IndexByte(text[i+1:min(len(text), i+4098)], '>')
			if end < 0 {
				work += min(len(text)-i-1, 4097)
			} else {
				work += end + 1
			}
			if work > 8<<20 {
				return nil, ErrWikiMCPUnverified
			}
			if end >= 0 {
				end += i + 1
				uri := text[i+1 : end]
				if wikiMarkedAutolinkURI(uri) {
					if slug, internal := wikiInternalURL(ctx, uri, kb); internal {
						links = append(links, wikiURLLink{i, end + 1, slug})
					}
					i = end
					continue
				}
			}
		}
		prefix := 0
		for _, scheme := range []string{"https://", "http://", "ftp://"} {
			if len(text)-i >= len(scheme) && strings.EqualFold(text[i:i+len(scheme)], scheme) {
				prefix = len(scheme)
				break
			}
		}
		www := strings.HasPrefix(text[i:], "www.")
		if www {
			prefix = 4
		}
		if prefix == 0 {
			continue
		}
		host := i + prefix
		// marked's host prefix requires ASCII letters/digits/hyphens. The
		// remainder follows its [^\s<]* rule, including an explicit port.
		if host >= len(text) || !wikiMarkedHostByte(text[host]) {
			continue
		}
		end := host
		for end < len(text) {
			if (end-i)%256 == 0 {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
			}
			r, width := utf8.DecodeRuneInString(text[end:])
			if r == '<' || unicode.IsSpace(r) || r == '\ufeff' {
				break
			}
			end += width
			work += width
			if work > 8<<20 {
				return nil, ErrWikiMCPUnverified
			}
		}
		if end-i > 4096 {
			// A long external URL is unrelated content, not a reason to hold
			// this page. Certify only its bounded configured origin; never fetch.
			if wikiMarkedExternalOrigin(ctx, text[i:end], www) {
				i = end - 1
				continue
			}
			return nil, ErrWikiMCPUnverified
		}
		end = i + wikiMarkedBackpedal(text[i:end])
		if end <= host {
			continue
		}
		raw := text[i:end]
		if www {
			raw = "http://" + raw
		}
		if slug, internal := wikiInternalURL(ctx, raw, kb); internal {
			links = append(links, wikiURLLink{i, end, slug})
			if len(links) > wikiInteractiveEndpointLimit {
				return nil, ErrWikiMCPUnverified
			}
		}
		i = end - 1
	}
	return links, nil
}

func wikiMarkedHostByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-'
}

func wikiMarkedAutolinkURI(raw string) bool {
	colon := strings.IndexByte(raw, ':')
	if colon < 2 || colon > 32 || !((raw[0] >= 'a' && raw[0] <= 'z') || (raw[0] >= 'A' && raw[0] <= 'Z')) {
		return false
	}
	for i, c := range raw {
		if c <= 0x20 || c == '<' || c == '>' || unicode.IsSpace(c) || c == '\ufeff' {
			return false
		}
		if i > 0 && i < colon && !(c < 128 && wikiMarkedHostByte(byte(c)) || c == '+' || c == '.') {
			return false
		}
	}
	return true
}

func wikiMarkedExternalOrigin(ctx context.Context, raw string, www bool) bool {
	if www {
		raw = "http://" + raw
	}
	colon := strings.Index(raw, "://")
	if colon < 0 {
		return false
	}
	end := colon + 3
	for end < len(raw) && !strings.ContainsRune("/?#", rune(raw[end])) {
		end++
		if end > 512 {
			return false
		}
	}
	origin := wikiLinkOrigin(raw[:end])
	if origin == "" {
		return strings.EqualFold(raw[:colon], "ftp")
	}
	known, _ := ctx.Value(wikiInteractiveOriginsKey{}).([]string)
	if len(known) == 0 {
		return false
	}
	for _, value := range known {
		if value == origin {
			return false
		}
	}
	return true
}

// marked repeatedly applies its _backpedal prefix regex until stable. Track
// the last stable non-punctuation/paired-parenthesis segment instead, avoiding
// quadratic rescans on a long punctuation tail. This is the same final prefix.
func wikiMarkedBackpedal(raw string) int {
	stable := 0
	for i := 0; i < len(raw); {
		switch raw[i] {
		case '(':
			close := strings.IndexByte(raw[i+1:], ')')
			if close < 0 {
				return stable
			}
			i += close + 2
			stable = i
		case '&':
			rest := raw[i+1:]
			entity := len(rest) > 1 && rest[len(rest)-1] == ';'
			if entity {
				for _, c := range rest[:len(rest)-1] {
					if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')) {
						entity = false
						break
					}
				}
			}
			if entity {
				return stable
			}
			i++
			stable = i
		default:
			if strings.ContainsRune("?!.,:;*_'\"~)", rune(raw[i])) {
				i++
				continue
			}
			i++
			stable = i
		}
	}
	return stable
}
