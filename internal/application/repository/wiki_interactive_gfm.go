package repository

import (
	"context"
	"sort"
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
	htmlScan := &wikiMarkedHTMLScanState{}
	for i := 0; i < len(text); i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if text[i] == '<' {
			// Pinned marked tokenizes a raw HTML tag before autolink/url.
			// Attributes are not rendered text, so a URL inside href/title or
			// another tag must never be rescanned as a bare link or capture
			// the attribute's quote/markup tail as part of a slug.
			end, used, err := wikiMarkedHTMLTagEnd(ctx, text, i, htmlScan)
			if err != nil {
				return nil, err
			}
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
			external, oerr := wikiMarkedExternalOrigin(ctx, text[i:end], www)
			if oerr != nil {
				return nil, oerr
			}
			if external {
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
// of bytes charged so the caller can bound total work. A tag-like prefix that
// is not a complete marked inline tag returns end<0 so bare URLs after literal
// unclosed prose prefixes are still scanned without rejecting >64 KiB prose.
//
// Delimiter indexes are built once per input, so a malformed prefix cannot
// cause a quadratic rescan. The index build is bounded and checks context
// cancellation; every individual lookup is logarithmic and checks ctx too.
// Closed HTML tags or tag-like spans with a closing delimiter that exceed
// wikiMarkedMaxHTMLTagBytes (64 KiB) fail closed with ErrWikiMCPUnverified.
func wikiMarkedHTMLTagEnd(ctx context.Context, text string, start int, state *wikiMarkedHTMLScanState) (end, used int, err error) {
	if start+1 >= len(text) || text[start] != '<' {
		return -1, 0, nil
	}
	if err := ctx.Err(); err != nil {
		return -1, 0, err
	}
	rest := text[start:]
	if state == nil {
		state = &wikiMarkedHTMLScanState{}
	}
	initUsed, err := state.ensure(ctx, text)
	if err != nil {
		return -1, initUsed, err
	}
	used += initUsed
	switch c := rest[1]; {
	case c == '!':
		if strings.HasPrefix(rest, "<!--") {
			if strings.HasPrefix(rest, "<!-->") {
				if err := state.checkTagLimit(5); err != nil {
					return -1, used + 5, err
				}
				return start + 5, used + 5, nil
			}
			if strings.HasPrefix(rest, "<!--->") {
				if err := state.checkTagLimit(6); err != nil {
					return -1, used + 6, err
				}
				return start + 6, used + 6, nil
			}
			at, lookup, err := state.find(ctx, text, "-->", start+4)
			used += lookup
			if err != nil {
				return -1, used, err
			}
			if at >= 0 {
				tagEnd := at + 3
				if err := state.checkTagLimit(tagEnd - start); err != nil {
					return -1, used, err
				}
				return tagEnd, used, nil
			}
			// Inline marked 17.0.5 requires a closing -->. An unclosed inline
			// comment falls through to autolink/bare URL handling. Only a block
			// comment at the start of a line uses marked's raw HTML EOF branch.
			if wikiMarkedBlockCommentStart(text, start) {
				// Actual marked places this raw-HTML EOF form only at block
				// start. Bound it as one tag-sized skip rather than charging
				// the whole remaining text at once.
				remainder := len(text) - start
				if remainder > wikiMarkedMaxHTMLTagBytes {
					return len(text), used + wikiMarkedMaxHTMLTagBytes, nil
				}
				return len(text), used + remainder, nil
			}
			return -1, used + 1, nil
		}
		if strings.HasPrefix(rest, "<![CDATA[") {
			at, lookup, qerr := state.find(ctx, text, "]]>", start+9)
			used += lookup
			if qerr != nil {
				return -1, used, qerr
			}
			if at >= 0 {
				tagEnd := at + 3
				if err := state.checkTagLimit(tagEnd - start); err != nil {
					return -1, used, err
				}
				return tagEnd, used, nil
			}
			// No closing ]]> exists in the rest of the document, so marked
			// treats the prefix as literal text; do not charge remaining prose.
			return -1, used + 1, nil
		}
		gtAt, lookup, qerr := state.findByte(ctx, text, start+2, '>')
		used += lookup
		if qerr != nil {
			return -1, used, qerr
		}
		if gtAt < 0 {
			return -1, used, nil
		}
		pos := 2
		steps := 0
		for pos < len(rest) && wikiMarkedASCIILetter(rest[pos]) {
			steps++
			if steps&255 == 0 {
				if qerr := ctx.Err(); qerr != nil {
					return -1, used + pos, qerr
				}
			}
			if pos > wikiMarkedMaxHTMLTagBytes {
				return -1, used + pos, ErrWikiMCPUnverified
			}
			pos++
		}
		if pos == 2 || pos >= len(rest) {
			return -1, used + pos, nil
		}
		width := wikiMarkedJSSpaceAt(rest, pos)
		if width == 0 {
			return -1, used + pos, nil
		}
		pos += width
		at, lookup, qerr := state.findByte(ctx, text, start+pos, '>')
		used += pos + lookup
		if qerr != nil {
			return -1, used, qerr
		}
		if at >= 0 {
			tagEnd := at + 1
			if err := state.checkTagLimit(tagEnd - start); err != nil {
				return -1, used, err
			}
			return tagEnd, used, nil
		}
		return -1, used, nil
	case c == '?':
		at, lookup, qerr := state.find(ctx, text, "?>", start+2)
		used += lookup
		if qerr != nil {
			return -1, used, qerr
		}
		if at >= 0 {
			tagEnd := at + 2
			if err := state.checkTagLimit(tagEnd - start); err != nil {
				return -1, used, err
			}
			return tagEnd, used, nil
		}
		// No closing ?> exists in the rest of the document; fall through to
		// literal text without rejecting unrelated >64 KiB prose.
		return -1, used + 1, nil
	case c == '/':
		pos := 2
		if pos >= len(rest) || !wikiMarkedASCIILetter(rest[pos]) {
			return -1, used + pos, nil
		}
		gtAt, lookup, qerr := state.findByte(ctx, text, start+3, '>')
		used += lookup
		if qerr != nil {
			return -1, used, qerr
		}
		if gtAt < 0 {
			return -1, used, nil
		}
		pos++
		steps := 0
		for pos < len(rest) && wikiMarkedCloseTagNameByte(rest[pos]) {
			steps++
			if steps&255 == 0 {
				if qerr := ctx.Err(); qerr != nil {
					return -1, used + pos, qerr
				}
			}
			if pos > wikiMarkedMaxHTMLTagBytes {
				return -1, used + pos, ErrWikiMCPUnverified
			}
			pos++
		}
		for pos < len(rest) {
			steps++
			if steps&255 == 0 {
				if qerr := ctx.Err(); qerr != nil {
					return -1, used + pos, qerr
				}
			}
			width := wikiMarkedJSSpaceAt(rest, pos)
			if width == 0 {
				break
			}
			pos += width
			if pos > wikiMarkedMaxHTMLTagBytes {
				return -1, used + pos, ErrWikiMCPUnverified
			}
		}
		if pos < len(rest) && rest[pos] == '>' {
			tagEnd := start + pos + 1
			if err := state.checkTagLimit(tagEnd - start); err != nil {
				return -1, used + pos, err
			}
			return tagEnd, used + pos + 1, nil
		}
		return -1, used + pos, nil
	case wikiMarkedASCIILetter(c):
		return wikiMarkedOpenTagEnd(ctx, text, start, state, used)
	default:
		return -1, used + 1, nil
	}
}

const wikiMarkedMaxHTMLTagBytes = 64 << 10

func wikiMarkedBlockCommentStart(text string, start int) bool {
	// Only 0..3 leading ASCII spaces after start-of-input or '\n' start a
	// block comment; checking at most 4 preceding bytes keeps this O(1).
	limit := start - 4
	if limit < 0 {
		limit = 0
	}
	for i := start - 1; i >= limit; i-- {
		if text[i] == '\n' {
			return true
		}
		if text[i] != ' ' {
			return false
		}
	}
	return start <= 3
}

func wikiMarkedOpenTagEnd(ctx context.Context, text string, start int, state *wikiMarkedHTMLScanState, used int) (end, newUsed int, err error) {
	gtAt, lookup, qerr := state.findByte(ctx, text, start+2, '>')
	used += lookup
	if qerr != nil {
		return -1, used, qerr
	}
	if gtAt < 0 {
		return -1, used, nil
	}
	rest := text[start:]
	pos := 2
	steps := 0
	for pos < len(rest) && wikiMarkedOpenTagNameByte(rest[pos]) {
		steps++
		if steps&255 == 0 {
			if qerr := ctx.Err(); qerr != nil {
				return -1, used + pos, qerr
			}
		}
		if pos > wikiMarkedMaxHTMLTagBytes {
			return -1, used + pos, ErrWikiMCPUnverified
		}
		pos++
	}
	for pos < len(rest) {
		steps++
		if steps&255 == 0 {
			if qerr := ctx.Err(); qerr != nil {
				return -1, used + pos, qerr
			}
		}
		spaceStart := pos
		for pos < len(rest) {
			steps++
			if steps&255 == 0 {
				if qerr := ctx.Err(); qerr != nil {
					return -1, used + pos, qerr
				}
			}
			width := wikiMarkedJSSpaceAt(rest, pos)
			if width == 0 {
				break
			}
			pos += width
			if pos > wikiMarkedMaxHTMLTagBytes {
				return -1, used + pos, ErrWikiMCPUnverified
			}
		}
		if pos < len(rest) && rest[pos] == '>' {
			tagEnd := start + pos + 1
			if err := state.checkTagLimit(tagEnd - start); err != nil {
				return -1, used + pos, err
			}
			return tagEnd, used + pos + 1, nil
		}
		if strings.HasPrefix(rest[pos:], "/>") {
			tagEnd := start + pos + 2
			if err := state.checkTagLimit(tagEnd - start); err != nil {
				return -1, used + pos, err
			}
			return tagEnd, used + pos + 2, nil
		}
		if pos == spaceStart || pos >= len(rest) || !wikiMarkedAttrNameStart(rest[pos]) {
			return -1, used + pos, nil
		}
		pos++
		for pos < len(rest) && wikiMarkedAttrNameByte(rest[pos]) {
			steps++
			if steps&255 == 0 {
				if qerr := ctx.Err(); qerr != nil {
					return -1, used + pos, qerr
				}
			}
			if pos > wikiMarkedMaxHTMLTagBytes {
				return -1, used + pos, ErrWikiMCPUnverified
			}
			pos++
		}
		afterName := pos
		eq := pos
		for eq < len(rest) {
			steps++
			if steps&255 == 0 {
				if qerr := ctx.Err(); qerr != nil {
					return -1, used + eq, qerr
				}
			}
			width := wikiMarkedJSSpaceAt(rest, eq)
			if width == 0 {
				break
			}
			eq += width
			if eq > wikiMarkedMaxHTMLTagBytes {
				return -1, used + eq, ErrWikiMCPUnverified
			}
		}
		if eq >= len(rest) || rest[eq] != '=' {
			continue
		}
		pos = eq + 1
		if pos > wikiMarkedMaxHTMLTagBytes {
			return -1, used + pos, ErrWikiMCPUnverified
		}
		for pos < len(rest) {
			steps++
			if steps&255 == 0 {
				if qerr := ctx.Err(); qerr != nil {
					return -1, used + pos, qerr
				}
			}
			width := wikiMarkedJSSpaceAt(rest, pos)
			if width == 0 {
				break
			}
			pos += width
			if pos > wikiMarkedMaxHTMLTagBytes {
				return -1, used + pos, ErrWikiMCPUnverified
			}
		}
		if pos < len(rest) && (rest[pos] == '"' || rest[pos] == '\'') {
			quote := rest[pos]
			closing := string(quote)
			at, lookup, qerr := state.find(ctx, text, closing, start+pos+1)
			used += lookup
			if qerr != nil {
				return -1, used + pos, qerr
			}
			if at < 0 {
				// No closing quote exists in the remainder of the document;
				// fall through as literal text instead of rejecting long prose.
				return -1, used + pos, nil
			}
			if at-start > wikiMarkedMaxHTMLTagBytes {
				gtAfter, lookup2, qerr := state.findByte(ctx, text, at+1, '>')
				used += lookup2
				if qerr != nil {
					return -1, used + pos, qerr
				}
				if gtAfter < 0 {
					return -1, used + pos, nil
				}
				return -1, used + pos, ErrWikiMCPUnverified
			}
			pos = at + 1 - start
			continue
		}
		valueStart := pos
		for pos < len(rest) {
			steps++
			if steps&255 == 0 {
				if qerr := ctx.Err(); qerr != nil {
					return -1, used + pos, qerr
				}
			}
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
			if pos > wikiMarkedMaxHTMLTagBytes {
				return -1, used + pos, ErrWikiMCPUnverified
			}
		}
		if pos == valueStart {
			return -1, used + afterName, nil
		}
	}
	return -1, used + pos, nil
}

// wikiMarkedHTMLScanState holds lazily built delimiter indexes for one text.
// Building all indexes is O(n) once; finding delimiters is binary search.
// Lookup charges a small constant and cancellation is checked on every call.
type wikiMarkedHTMLScanState struct {
	indexed  bool
	comments []int
	cdatas   []int
	pis      []int
	quotes   map[byte][]int
	gt       []int
}

func (s *wikiMarkedHTMLScanState) ensure(ctx context.Context, text string) (int, error) {
	if s.indexed {
		return 0, nil
	}
	s.quotes = map[byte][]int{'"': {}, '\'': {}}
	for i := 0; i < len(text); i++ {
		if i&255 == 0 {
			if err := ctx.Err(); err != nil {
				return i, err
			}
		}
		switch text[i] {
		case '>':
			s.gt = append(s.gt, i)
			if i >= 2 {
				if text[i-2] == '-' && text[i-1] == '-' {
					s.comments = append(s.comments, i-2)
				}
				if text[i-2] == ']' && text[i-1] == ']' {
					s.cdatas = append(s.cdatas, i-2)
				}
			}
			if i >= 1 && text[i-1] == '?' {
				s.pis = append(s.pis, i-1)
			}
		case '"':
			s.quotes['"'] = append(s.quotes['"'], i)
		case '\'':
			s.quotes['\''] = append(s.quotes['\''], i)
		}
	}
	s.indexed = true
	return min(len(text), 1), nil
}

func (s *wikiMarkedHTMLScanState) find(ctx context.Context, _ string, delim string, from int) (int, int, error) {
	if err := ctx.Err(); err != nil {
		return -1, 0, err
	}
	var positions []int
	switch delim {
	case "-->":
		positions = s.comments
	case "]]>":
		positions = s.cdatas
	case "?>":
		positions = s.pis
	case `"`:
		positions = s.quotes['"']
	case `'`:
		positions = s.quotes['\'']
	default:
		return -1, 0, ErrWikiMCPUnverified
	}
	idx := sort.SearchInts(positions, from)
	if idx >= len(positions) {
		return -1, 1, nil
	}
	return positions[idx], 1, nil
}

func (s *wikiMarkedHTMLScanState) findByte(ctx context.Context, _ string, from int, delim byte) (int, int, error) {
	if err := ctx.Err(); err != nil {
		return -1, 0, err
	}
	if delim != '>' {
		return -1, 0, ErrWikiMCPUnverified
	}
	idx := sort.SearchInts(s.gt, from)
	if idx >= len(s.gt) {
		return -1, 1, nil
	}
	return s.gt[idx], 1, nil
}

func (s *wikiMarkedHTMLScanState) checkTagLimit(length int) error {
	if length > wikiMarkedMaxHTMLTagBytes {
		return ErrWikiMCPUnverified
	}
	return nil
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

func wikiMarkedExternalOrigin(ctx context.Context, raw string, www bool) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if www {
		raw = "http://" + raw
	}
	colon := strings.Index(raw, "://")
	if colon < 0 {
		return false, nil
	}
	end := colon + 3
	for end < len(raw) && !strings.ContainsRune("/?#\\", rune(raw[end])) {
		end++
		if end > 512 {
			return false, nil
		}
	}
	if strings.EqualFold(raw[:colon], "ftp") {
		return true, nil
	}
	origin, err := wikiCanonicalOrigin(raw[:end])
	if err != nil {
		return false, err
	}
	known, _ := ctx.Value(wikiInteractiveOriginsKey{}).([]string)
	if len(known) == 0 {
		return false, nil
	}
	for _, value := range known {
		if value == origin {
			return false, nil
		}
	}
	return true, nil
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
