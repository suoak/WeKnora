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
			// Pinned marked tokenizes a raw HTML tag before autolink/url.
			// Attributes are not rendered text, so a URL inside href/title or
			// another tag must never be rescanned as a bare link or capture
			// the attribute's quote/markup tail as part of a slug.
			end, used := wikiMarkedHTMLTagEnd(text, i)
			work += used
			if work > 8<<20 {
				return nil, ErrWikiMCPUnverified
			}
			if end > i {
				i = end - 1
				continue
			}
			autolinkEnd := strings.IndexByte(text[i+1:min(len(text), i+4098)], '>')
			if autolinkEnd < 0 {
				work += min(len(text)-i-1, 4097)
			} else {
				work += autolinkEnd + 1
			}
			if work > 8<<20 {
				return nil, ErrWikiMCPUnverified
			}
			if autolinkEnd >= 0 {
				autolinkEnd += i + 1
				uri := text[i+1 : autolinkEnd]
				if wikiMarkedAutolinkURI(uri) {
					if slug, internal := wikiInternalURL(ctx, uri, kb); internal {
						links = append(links, wikiURLLink{i, autolinkEnd + 1, slug})
					}
					i = autolinkEnd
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

// wikiMarkedHTMLTagEnd mirrors the inline tag alternative of marked17.0.5's
// tokenizer (comments, closing tags, open tags with attributes, declarations,
// processing instructions and CDATA). It returns the end offset and the number
// of bytes inspected so the caller can bound total scanning work. A tag-like
// prefix that is not a complete marked inline tag returns end<0.
func wikiMarkedHTMLTagEnd(text string, start int) (end, used int) {
	if start+1 >= len(text) || text[start] != '<' {
		return -1, 0
	}
	rest := text[start:]
	switch c := rest[1]; {
	case c == '!':
		if strings.HasPrefix(rest, "<!--") {
			if strings.HasPrefix(rest, "<!-->") {
				return start + 5, 5
			}
			if strings.HasPrefix(rest, "<!--->") {
				return start + 6, 6
			}
			if at := strings.Index(rest[4:], "-->"); at >= 0 {
				return start + 4 + at + 3, 4 + at + 3
			}
			// marked's comment alternative has an EOF branch: an unclosed
			// inline comment consumes the remainder of the inline input.
			return start + len(rest), len(rest)
		}
		if strings.HasPrefix(rest, "<![CDATA[") {
			if at := strings.Index(rest[9:], "]]>"); at >= 0 {
				return start + 9 + at + 3, 9 + at + 3
			}
			return -1, len(rest)
		}
		pos := 2
		for pos < len(rest) && wikiMarkedASCIILetter(rest[pos]) {
			pos++
		}
		if pos == 2 || pos >= len(rest) {
			return -1, pos
		}
		width := wikiMarkedJSSpaceAt(rest, pos)
		if width == 0 {
			return -1, pos
		}
		pos += width
		if at := strings.IndexByte(rest[pos:], '>'); at >= 0 {
			return start + pos + at + 1, pos + at + 1
		}
		return -1, len(rest)
	case c == '?':
		if at := strings.Index(rest[2:], "?>"); at >= 0 {
			return start + 2 + at + 2, 2 + at + 2
		}
		return -1, len(rest)
	case c == '/':
		pos := 2
		if pos >= len(rest) || !wikiMarkedASCIILetter(rest[pos]) {
			return -1, pos
		}
		pos++
		for pos < len(rest) && wikiMarkedCloseTagNameByte(rest[pos]) {
			pos++
		}
		for pos < len(rest) {
			width := wikiMarkedJSSpaceAt(rest, pos)
			if width == 0 {
				break
			}
			pos += width
		}
		if pos < len(rest) && rest[pos] == '>' {
			return start + pos + 1, pos + 1
		}
		return -1, pos
	case wikiMarkedASCIILetter(c):
		return wikiMarkedOpenTagEnd(rest, start)
	default:
		return -1, 1
	}
}

func wikiMarkedOpenTagEnd(rest string, start int) (end, used int) {
	pos := 2
	for pos < len(rest) && wikiMarkedOpenTagNameByte(rest[pos]) {
		pos++
	}
	for pos < len(rest) {
		spaceStart := pos
		for pos < len(rest) {
			width := wikiMarkedJSSpaceAt(rest, pos)
			if width == 0 {
				break
			}
			pos += width
		}
		if pos < len(rest) && rest[pos] == '>' {
			return start + pos + 1, pos + 1
		}
		if strings.HasPrefix(rest[pos:], "/>") {
			return start + pos + 2, pos + 2
		}
		if pos == spaceStart || pos >= len(rest) || !wikiMarkedAttrNameStart(rest[pos]) {
			return -1, pos
		}
		pos++
		for pos < len(rest) && wikiMarkedAttrNameByte(rest[pos]) {
			pos++
		}
		afterName := pos
		eq := pos
		for eq < len(rest) {
			width := wikiMarkedJSSpaceAt(rest, eq)
			if width == 0 {
				break
			}
			eq += width
		}
		if eq >= len(rest) || rest[eq] != '=' {
			continue
		}
		pos = eq + 1
		for pos < len(rest) {
			width := wikiMarkedJSSpaceAt(rest, pos)
			if width == 0 {
				break
			}
			pos += width
		}
		if pos < len(rest) && (rest[pos] == '"' || rest[pos] == '\'') {
			quote := rest[pos]
			at := strings.IndexByte(rest[pos+1:], quote)
			if at < 0 {
				return -1, len(rest)
			}
			pos += at + 2
			continue
		}
		valueStart := pos
		for pos < len(rest) {
			if wikiMarkedJSSpaceAt(rest, pos) > 0 {
				break
			}
			c := rest[pos]
			if strings.IndexByte("\"'=<>`", c) >= 0 {
				break
			}
			width := 1
			if c >= utf8.RuneSelf {
				_, width = utf8.DecodeRuneInString(rest[pos:])
				if width == 0 {
					width = 1
				}
			}
			pos += width
		}
		if pos == valueStart {
			return -1, afterName
		}
	}
	return -1, len(rest)
}

// wikiMarkedJSSpaceAt returns the UTF-8 width of ECMAScript regexp whitespace
// at pos, or zero if pos is not whitespace. marked's inline tag regular
// expressions use this class, including line terminators, inside tags.
func wikiMarkedJSSpaceAt(s string, pos int) int {
	if pos >= len(s) {
		return 0
	}
	if c := s[pos]; c < utf8.RuneSelf {
		switch c {
		case '\t', '\n', '\v', '\f', '\r', ' ':
			return 1
		}
		return 0
	}
	r, width := utf8.DecodeRuneInString(s[pos:])
	if r == utf8.RuneError && width == 1 {
		return 0
	}
	if r == '\ufeff' || r == '\u2028' || r == '\u2029' || unicode.Is(unicode.Zs, r) {
		return width
	}
	return 0
}

func wikiMarkedASCIILetter(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func wikiMarkedOpenTagNameByte(c byte) bool {
	return wikiMarkedASCIILetter(c) || c >= '0' && c <= '9' || c == '_' || c == '-'
}

func wikiMarkedCloseTagNameByte(c byte) bool {
	return wikiMarkedOpenTagNameByte(c) || c == ':'
}

func wikiMarkedAttrNameStart(c byte) bool {
	return wikiMarkedASCIILetter(c) || c == ':' || c == '_'
}

func wikiMarkedAttrNameByte(c byte) bool {
	return wikiMarkedASCIILetter(c) || c >= '0' && c <= '9' || c == '_' || c == '.' || c == ':' || c == '-'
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
