package chunker

import "strings"

// markdownFence tracks top-level backtick and tilde fences during line scans.
// It deliberately does not parse Markdown container blocks (lists/quotes).
type markdownFence struct {
	marker byte
	length int
}

// consume reports whether line belongs to fenced code, including delimiters.
// The second result identifies opening/closing delimiters, so the profiler can
// count code content without counting fence lines. An unclosed fence remains
// active through the end of the scan.
func (f *markdownFence) consume(line string) (code, delimiter bool) {
	inside := f.length > 0
	// Scanners split on LF; remove the line ending's CR for CRLF documents.
	line = strings.TrimSuffix(line, "\r")
	indent := 0
	for indent < len(line) && line[indent] == ' ' {
		indent++
	}
	if indent > 3 || indent == len(line) {
		return inside, false
	}
	line = line[indent:]
	marker := line[0]
	if marker != '`' && marker != '~' {
		return inside, false
	}
	length := 0
	for length < len(line) && line[length] == marker {
		length++
	}
	if length < 3 {
		return inside, false
	}
	rest := line[length:]
	if inside {
		if marker == f.marker && length >= f.length && strings.Trim(rest, " \t") == "" {
			*f = markdownFence{}
			return true, true
		}
		return true, false
	}
	// Backtick info strings cannot themselves contain backticks.
	if marker == '`' && strings.Contains(rest, "`") {
		return false, false
	}
	f.marker, f.length = marker, length
	return true, true
}

// fencedCodeSpan describes a top-level Markdown fenced code block located by
// markdownFence. Byte offsets [start, end) exclude the trailing line ending of
// the closing fence line when present, matching the legacy regex span boundary.
type fencedCodeSpan struct {
	start     int
	end       int
	openLine  string
	closeLine string
	closed    bool
}

// findFencedCodeSpans scans text once with markdownFence and returns every
// top-level fenced code block in document order. Handles backtick and tilde
// fences of any length (>=3), arbitrary info strings (including hyphens, '+'
// and spaces), CRLF endings, and unclosed fences running through EOF.
func findFencedCodeSpans(text string) []fencedCodeSpan {
	if text == "" || (!strings.Contains(text, "```") && !strings.Contains(text, "~~~")) {
		return nil
	}
	var (
		fence   markdownFence
		spans   []fencedCodeSpan
		current fencedCodeSpan
		open    bool
		pos     int
	)
	for _, line := range strings.SplitAfter(text, "\n") {
		raw := strings.TrimRight(line, "\r\n")
		wasOpen := open
		code, delim := fence.consume(raw)
		if !wasOpen && code && delim {
			open = true
			current = fencedCodeSpan{
				start:     pos,
				openLine:  raw,
				closeLine: strings.Repeat(string(fence.marker), fence.length),
			}
		} else if wasOpen && delim && fence.length == 0 {
			open = false
			current.end = pos + len(raw)
			current.closed = true
			spans = append(spans, current)
		}
		pos += len(line)
	}
	if open {
		current.end = len(text)
		current.closed = false
		spans = append(spans, current)
	}
	return spans
}

// splitOversizedFencedCode splits a fenced code block that exceeds maxSize
// runes on line boundaries while keeping every emitted piece syntactically
// fenced with the original opening line and matching closing fence.
// Start/End track the original source rune range of each piece's body.
func splitOversizedFencedCode(protText string, fence fencedCodeSpan, runePos, maxSize int) []splitUnit {
	lines := strings.SplitAfter(protText, "\n")
	if len(lines) <= 2 || maxSize <= 0 {
		// Cannot split meaningfully by line (e.g. a single giant line).
		return []splitUnit{{
			text:  protText,
			start: runePos,
			end:   runePos + runeLen(protText),
		}}
	}

	openPrefix := fence.openLine + "\n"
	closeSuffix := "\n" + fence.closeLine
	// Only reserve framing if it leaves useful room for code lines.
	openPrefixLen := runeLen(openPrefix)
	closeSuffixLen := runeLen(closeSuffix)

	type piece struct {
		text      string
		startRune int
		endRune   int
		isFirst   bool
		isLast    bool
	}

	var pieces []piece
	bodyStartIdx := 1 // line 0 is fence.openLine
	bodyEndIdx := len(lines)
	if fence.closed && len(lines) > 1 {
		bodyEndIdx = len(lines) - 1 // last line is the original closing fence
	}

	// Track rune offsets across all lines.
	lineStarts := make([]int, len(lines)+1)
	for i, l := range lines {
		lineStarts[i+1] = lineStarts[i] + runeLen(l)
	}

	curIdx := 0
	for curIdx < len(lines) {
		isFirst := curIdx == 0
		chunkStartIdx := curIdx
		curLen := 0
		if !isFirst {
			curLen += openPrefixLen
		}
		budget := maxSize
		// Reserve space for a synthetic closing fence unless we reach the end.
		reserveClose := closeSuffixLen
		if bodyEndIdx-chunkStartIdx <= 0 {
			reserveClose = 0
		}
		if curLen+reserveClose >= budget {
			// Budget too tight for framing; still advance by at least one line.
			reserveClose = 0
		}
		for curIdx < len(lines) {
			lLen := runeLen(lines[curIdx])
			// Keep at least one line per piece so we always make progress.
			// For the very first piece, advance past openLine + at least one body line.
			minLines := 1
			if isFirst && bodyStartIdx < bodyEndIdx {
				minLines = 2
			}
			needClose := reserveClose
			if curIdx == len(lines)-1 {
				needClose = 0
			}
			if curIdx-chunkStartIdx >= minLines && curLen+lLen+needClose > budget {
				break
			}
			curLen += lLen
			curIdx++
		}
		isLast := curIdx >= len(lines)
		// Avoid leaving only the original closing fence line orphaned in its own piece.
		if !isLast && fence.closed && curIdx == len(lines)-1 {
			curIdx = len(lines)
			isLast = true
		}

		body := strings.Join(lines[chunkStartIdx:curIdx], "")
		pieces = append(pieces, piece{
			text:      body,
			startRune: runePos + lineStarts[chunkStartIdx],
			endRune:   runePos + lineStarts[curIdx],
			isFirst:   isFirst,
			isLast:    isLast,
		})
	}

	units := make([]splitUnit, 0, len(pieces))
	for _, p := range pieces {
		framed := p.text
		if !p.isFirst {
			framed = openPrefix + framed
		}
		if !p.isLast {
			if strings.HasSuffix(framed, "\n") {
				framed += fence.closeLine
			} else {
				framed += closeSuffix
			}
		}
		units = append(units, splitUnit{
			text:  framed,
			start: p.startRune,
			end:   p.endRune,
		})
	}
	return units
}
