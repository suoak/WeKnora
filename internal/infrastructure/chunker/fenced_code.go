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
	start  int
	end    int
	closed bool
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
			current = fencedCodeSpan{start: pos}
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
// runes into line-aligned source slices. Every returned unit keeps Content as
// a verbatim slice of protText (End-Start == runeLen(Content)), so parent/child
// offsets, source restoration, and position-based merges remain exact. No
// synthetic fence line is prepended or appended. A single line longer than
// maxSize is sliced by runes without altering its line endings.
func splitOversizedFencedCode(protText string, runePos, maxSize int) []splitUnit {
	if maxSize <= 0 {
		return []splitUnit{{text: protText, start: runePos, end: runePos + runeLen(protText)}}
	}
	lines := strings.SplitAfter(protText, "\n")
	if len(lines) > 1 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	lineStarts := make([]int, len(lines)+1)
	for i, line := range lines {
		lineStarts[i+1] = lineStarts[i] + runeLen(line)
	}
	var units []splitUnit
	for start := 0; start < len(lines); {
		end := start + 1
		for end < len(lines) && lineStarts[end+1]-lineStarts[start] <= maxSize {
			end++
		}
		if lineStarts[end]-lineStarts[start] > maxSize {
			runes := []rune(lines[start])
			for offset := 0; offset < len(runes); offset += maxSize {
				limit := min(offset+maxSize, len(runes))
				units = append(units, splitUnit{
					text:  string(runes[offset:limit]),
					start: runePos + lineStarts[start] + offset,
					end:   runePos + lineStarts[start] + limit,
				})
			}
			start++
			continue
		}
		units = append(units, splitUnit{
			text:  strings.Join(lines[start:end], ""),
			start: runePos + lineStarts[start],
			end:   runePos + lineStarts[end],
		})
		start = end
	}
	return units
}
