package modelcontext

import (
	"errors"
	"regexp"
	"sort"
	"strings"
)

// OriginSpan is decoded text attributed to a server-owned input frame. A
// completed protocol token belongs to its completing frame, while unchanged
// prose keeps its original frame. These annotations are not model metadata.
type OriginSpan struct {
	Text   string
	Origin uint64
}

// ErrStreamOrigins rejects inconsistent or excessively buffered annotations.
// Existing StreamDecoder callers are unaffected by this optional interface.
var ErrStreamOrigins = errors.New("stream decoder origin boundary unavailable")

const maxOriginPendingBytes = 64 * 1024

type originStage struct {
	hold      *streamHold
	source    *citationStreamExpander
	pending   []OriginSpan
	transform func([]OriginSpan) []OriginSpan
}

// OriginStreamDecoder uses the same parsers and transformations as StreamDecoder
// and verifies the annotated output against their exact output on every stage.
// It never Flushes at a display boundary and holds no display events or timers.
type OriginStreamDecoder struct {
	stages []*originStage
}

// OriginStreamDecoder creates the optional, bounded provenance-aware decoder.
func (r *Registry) OriginStreamDecoder() *OriginStreamDecoder {
	d := r.StreamDecoder()
	result := &OriginStreamDecoder{}
	if d.resources != nil {
		result.stages = append(result.stages, &originStage{
			hold: &d.resources.hold,
			transform: func(in []OriginSpan) []OriginSpan {
				pairs := r.resources.table.pairs()
				sort.SliceStable(pairs, func(i, j int) bool { return len(pairs[i].handle) > len(pairs[j].handle) })
				for _, pair := range pairs {
					in = replaceOriginMatches(in, regexp.MustCompile(regexp.QuoteMeta(pair.handle)), pair.value)
				}
				return in
			},
		})
	}
	if d.sources != nil {
		result.stages = append(result.stages, &originStage{source: d.sources})
	}
	for _, decoder := range []*HandleStreamDecoder{d.issues, d.mcpServers, d.mcpTools} {
		if decoder == nil || decoder.table == nil {
			continue
		}
		table := decoder.table
		result.stages = append(result.stages, &originStage{
			hold: &decoder.hold,
			transform: func(in []OriginSpan) []OriginSpan {
				pairs := table.table.pairs()
				sort.SliceStable(pairs, func(i, j int) bool { return len(pairs[i].handle) > len(pairs[j].handle) })
				for _, pair := range pairs {
					if pair.wordBounded != nil {
						in = replaceOriginMatches(in, pair.wordBounded, pair.value)
					}
				}
				return in
			},
		})
	}
	if d.orphans != nil {
		result.stages = append(result.stages, &originStage{
			hold: &d.orphans.hold,
			transform: func(in []OriginSpan) []OriginSpan {
				return replaceOriginMatches(in, resourceHandleShapeRE, "")
			},
		})
	}
	return result
}

func originText(in []OriginSpan) string {
	var text strings.Builder
	for _, span := range in {
		text.WriteString(span.Text)
	}
	return text.String()
}

func originCut(in []OriginSpan, n int) (head, tail []OriginSpan) {
	for _, span := range in {
		if n >= len(span.Text) {
			head = append(head, span)
			n -= len(span.Text)
		} else if n > 0 {
			head = append(head, OriginSpan{Text: span.Text[:n], Origin: span.Origin})
			tail = append(tail, OriginSpan{Text: span.Text[n:], Origin: span.Origin})
			n = 0
		} else {
			tail = append(tail, span)
		}
	}
	return head, tail
}

func replaceOriginMatches(in []OriginSpan, pattern *regexp.Regexp, replacement string) []OriginSpan {
	text := originText(in)
	matches := pattern.FindAllStringIndex(text, -1)
	var out []OriginSpan
	position := 0
	for _, match := range matches {
		literal, rest := originCut(in, match[0]-position)
		out = append(out, literal...)
		token, rest := originCut(rest, match[1]-match[0])
		if replacement != "" && len(token) > 0 {
			out = append(out, OriginSpan{Text: replacement, Origin: token[len(token)-1].Origin})
		}
		in, position = rest, match[1]
	}
	return append(out, in...)
}

func (s *originStage) feed(in []OriginSpan) ([]OriginSpan, error) {
	if s.source != nil {
		return s.feedSource(in)
	}
	all := append(append([]OriginSpan(nil), s.pending...), in...)
	actual := s.hold.Feed(originText(in))
	n := len(originText(all)) - len(s.hold.pending)
	if n < 0 {
		return nil, ErrStreamOrigins
	}
	released, pending := originCut(all, n)
	s.pending = pending
	out := s.transform(released)
	if originText(out) != actual || originText(pending) != s.hold.pending {
		return nil, ErrStreamOrigins
	}
	return out, nil
}

// The original citation parser decides which text is literal, pending, or a
// complete private tag. Annotation follows those same branches and compares
// the result with the original parser; no suffix guessing establishes origin.
func (s *originStage) feedSource(in []OriginSpan) ([]OriginSpan, error) {
	data := append(append([]OriginSpan(nil), s.pending...), in...)
	actual := s.source.Feed(originText(in))
	s.pending = nil
	var out []OriginSpan
	for len(data) > 0 {
		text := originText(data)
		idx := strings.Index(text, "<")
		if idx < 0 {
			out = append(out, data...)
			break
		}
		literal, rest := originCut(data, idx)
		out = append(out, literal...)
		data = rest
		text = text[idx:]
		lower := strings.ToLower(text)
		if isSourceTagPending(lower) && !strings.Contains(text, ">") {
			s.pending = data
			break
		}
		if isRefTagStart(lower) || isNamedTagStart(lower, "kb") || isNamedTagStart(lower, "web") {
			end := strings.IndexByte(text, '>')
			if end < 0 {
				s.pending = data
				break
			}
			token, rest := originCut(data, end+1)
			if isRefTagStart(lower) && refTagRE.MatchString(text[:end+1]) {
				decoded := s.source.registry.ExpandText(text[:end+1])
				if decoded != "" {
					out = append(out, OriginSpan{Text: decoded, Origin: token[len(token)-1].Origin})
				}
			}
			data = rest
			continue
		}
		literal, data = originCut(data, 1)
		out = append(out, literal...)
	}
	if originText(out) != actual || originText(s.pending) != s.source.pending {
		return nil, ErrStreamOrigins
	}
	return out, nil
}

func (s *originStage) flush() ([]OriginSpan, error) {
	pending := s.pending
	s.pending = nil
	if s.source != nil {
		actual := s.source.Flush()
		if actual == "" {
			return nil, nil
		}
		if len(pending) == 0 {
			return nil, ErrStreamOrigins
		}
		return []OriginSpan{{Text: actual, Origin: pending[len(pending)-1].Origin}}, nil
	}
	actual := s.hold.Flush()
	if actual == "" {
		return nil, nil
	}
	out := s.transform(pending)
	if originText(out) != actual {
		return nil, ErrStreamOrigins
	}
	return out, nil
}

func (d *OriginStreamDecoder) bounded() error {
	n := 0
	for _, stage := range d.stages {
		for _, span := range stage.pending {
			n += len(span.Text)
		}
	}
	if n > maxOriginPendingBytes {
		return ErrStreamOrigins
	}
	return nil
}

// Feed returns ordered decoded spans from one original frame.
func (d *OriginStreamDecoder) Feed(text string, origin uint64) ([]OriginSpan, error) {
	var out []OriginSpan
	if text != "" {
		out = []OriginSpan{{Text: text, Origin: origin}}
	}
	for _, stage := range d.stages {
		var err error
		out, err = stage.feed(out)
		if err != nil {
			return nil, err
		}
	}
	return out, d.bounded()
}

// Flush applies only the original end-of-stream disposition, never a display
// boundary disposition. Callers still decide whether terminal state permits publication.
func (d *OriginStreamDecoder) Flush() ([]OriginSpan, error) {
	var out []OriginSpan
	for _, stage := range d.stages {
		prefix, err := stage.feed(out)
		if err != nil {
			return nil, err
		}
		tail, err := stage.flush()
		if err != nil {
			return nil, err
		}
		out = append(prefix, tail...)
	}
	return out, nil
}

// PendingOrigins returns only frame IDs whose text remains undecided in a parser.
func (d *OriginStreamDecoder) PendingOrigins() []uint64 {
	var result []uint64
	for _, stage := range d.stages {
		for _, span := range stage.pending {
			result = append(result, span.Origin)
		}
	}
	return result
}
