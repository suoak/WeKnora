package tools

import (
	"strings"
	"time"
)

// thinkOpenTag / thinkCloseTag are the inline reasoning markers some models
// (DeepSeek, Qwen, …) embed directly in their `content` field instead of the
// separate `reasoning_content` channel.
const (
	thinkOpenTag  = "<think>"
	thinkCloseTag = "</think>"
)

// ThinkStreamSplitter incrementally separates inline <think>…</think> reasoning
// from user-facing answer text as content arrives chunk-by-chunk. It is the
// streaming counterpart to StripThinkBlocks: where StripThinkBlocks operates on
// a fully-accumulated string, this splitter routes each chunk live so the
// thinking portion can stream into the "thought" UI area and the answer portion
// into the "final answer" area without waiting for the whole response.
//
// Tag boundaries that straddle two chunks (e.g. "<thi" at the end of one chunk
// and "nk>" at the start of the next) are handled by buffering the trailing
// bytes that could still become a tag prefix until the next Feed call. Call
// Flush at end-of-stream to drain any buffered remainder.
//
// The splitter is NOT safe for concurrent use; create one per stream.
type ThinkStreamSplitter struct {
	inThink bool
	// pending holds trailing bytes from a previous Feed that may be the start
	// of a (possibly split) <think>/</think> tag and therefore cannot yet be
	// classified as think or answer text.
	pending       string
	sourceEnabled bool
	sourceAt      time.Time
	sources       []ThinkAnswerSource
	answers       []ThinkAnswerSource
}

// NewThinkStreamSplitter returns a splitter ready to receive content chunks.
func NewThinkStreamSplitter() *ThinkStreamSplitter {
	return &ThinkStreamSplitter{}
}

// Feed consumes one content chunk and returns the portions that are now
// unambiguously thinking text and answer text respectively. Either return value
// may be empty. Bytes that could still be part of a tag spanning into the next
// chunk are buffered internally and surface on a later Feed or on Flush.
func (sp *ThinkStreamSplitter) Feed(s string) (thinkOut, answerOut string) {
	if s == "" {
		return "", ""
	}
	sp.answers = nil
	sp.pending += s
	if sp.sourceEnabled {
		sp.sources = append(sp.sources, ThinkAnswerSource{Content: s, At: sp.sourceAt})
	}

	var think, answer strings.Builder
	for {
		if sp.inThink {
			if idx := strings.Index(sp.pending, thinkCloseTag); idx >= 0 {
				think.WriteString(sp.pending[:idx])
				sp.consumeSource(idx, false)
				sp.consumeSource(len(thinkCloseTag), false)
				sp.inThink = false
				continue
			}
			safe, _ := holdBackPartialTag(sp.pending, thinkCloseTag)
			think.WriteString(safe)
			sp.consumeSource(len(safe), false)
			return think.String(), answer.String()
		}

		if idx := strings.Index(sp.pending, thinkOpenTag); idx >= 0 {
			answer.WriteString(sp.pending[:idx])
			sp.consumeSource(idx, true)
			sp.consumeSource(len(thinkOpenTag), false)
			sp.inThink = true
			continue
		}
		safe, _ := holdBackPartialTag(sp.pending, thinkOpenTag)
		answer.WriteString(safe)
		sp.consumeSource(len(safe), true)
		return think.String(), answer.String()
	}
}

// Flush drains any buffered remainder at end-of-stream. An unterminated <think>
// block is treated as thinking text; anything else is answer text.
func (sp *ThinkStreamSplitter) Flush() (thinkOut, answerOut string) {
	rest := sp.pending
	sp.answers = nil
	sp.consumeSource(len(rest), !sp.inThink)
	if rest == "" {
		return "", ""
	}
	if sp.inThink {
		return rest, ""
	}
	return "", rest
}

// holdBackPartialTag splits s into the part that is safe to emit now and a
// trailing suffix that is a proper prefix of tag (and so might complete into a
// real tag on the next chunk). When s ends with no such prefix, the whole
// string is safe and hold is empty.
func holdBackPartialTag(s, tag string) (safe, hold string) {
	maxK := len(tag) - 1
	if maxK > len(s) {
		maxK = len(s)
	}
	for k := maxK; k >= 1; k-- {
		if strings.HasSuffix(s, tag[:k]) {
			return s[:len(s)-k], s[len(s)-k:]
		}
	}
	return s, ""
}

// ThinkAnswerSource attributes only actual answer bytes emitted by the splitter.
// Inline reasoning markers and reasoning text never become answer candidates.
type ThinkAnswerSource struct {
	Content string
	At      time.Time
}

// FeedWithSource is an optional per-stream interface for server-owned candidate
// times. Callers must use it consistently from the first frame of the stream.
// It uses the exact Feed parser; existing Feed callers retain their behavior.
func (sp *ThinkStreamSplitter) FeedWithSource(s string, at time.Time) (string, []ThinkAnswerSource) {
	sp.sourceEnabled = true
	sp.sourceAt = at
	sp.answers = nil
	thought, _ := sp.Feed(s)
	return thought, sp.answers
}

// FlushWithSource retains the original terminal-only disposition and sources.
func (sp *ThinkStreamSplitter) FlushWithSource() (string, []ThinkAnswerSource) {
	thought, _ := sp.Flush()
	return thought, sp.answers
}

func (sp *ThinkStreamSplitter) consumeSource(n int, answer bool) {
	sp.pending = sp.pending[n:]
	if !sp.sourceEnabled {
		return
	}
	for n > 0 && len(sp.sources) > 0 {
		head := sp.sources[0]
		count := min(n, len(head.Content))
		if answer && count > 0 {
			head.Content = head.Content[:count]
			sp.answers = append(sp.answers, head)
		}
		sp.sources[0].Content = sp.sources[0].Content[count:]
		n -= count
		if sp.sources[0].Content == "" {
			sp.sources[0] = ThinkAnswerSource{}
			sp.sources = sp.sources[1:]
		}
	}
}
