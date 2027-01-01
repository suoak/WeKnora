package agent

import (
	"strings"

	agenttools "github.com/Tencent/WeKnora/internal/agent/tools"
)

const residualThinkStart = "<think>"

// streamAnswerGuard applies the residual opening-tag check from StripThinkBlocks
// to the already split answer, before it is published. Removing a thinking
// block can join two answer fragments into a new opening tag. Retain only a
// possible prefix between feeds, with its original candidate times.
type streamAnswerGuard struct {
	pending []agenttools.ThinkAnswerSource
	blocked bool
}

func (g *streamAnswerGuard) feed(parts []agenttools.ThinkAnswerSource) []agenttools.ThinkAnswerSource {
	if g.blocked || len(parts) == 0 {
		return nil
	}
	if len(g.pending) == 0 && len(parts) == 1 && !strings.Contains(parts[0].Content, "<") {
		return parts
	}

	input := append(g.pending, parts...)
	var text strings.Builder
	for _, part := range input {
		text.WriteString(part.Content)
	}
	body := text.String()
	end := strings.Index(body, residualThinkStart)
	g.blocked = end >= 0
	if !g.blocked {
		end = len(body)
		for n := min(len(body), len(residualThinkStart)-1); n > 0; n-- {
			if strings.HasSuffix(body, residualThinkStart[:n]) {
				end -= n
				break
			}
		}
	}

	g.pending = nil
	var safe []agenttools.ThinkAnswerSource
	for _, part := range input {
		n := min(end, len(part.Content))
		if n > 0 {
			clearPart := part
			clearPart.Content = part.Content[:n]
			safe = append(safe, clearPart)
			end -= n
		}
		if !g.blocked && n < len(part.Content) {
			part.Content = strings.Clone(part.Content[n:])
			g.pending = append(g.pending, part)
		}
	}
	return safe
}

// finish releases a literal partial marker only after the driver accepts the whole stream.
func (g *streamAnswerGuard) finish() []agenttools.ThinkAnswerSource {
	tail := g.pending
	g.pending = nil
	return tail
}

// Retain formatting on source-filtered output. Keep the old whole-response
// safety filter for other inputs and as a final check for a residual marker.
func terminalAnswerText(body string, streamed bool) string {
	if streamed && !strings.Contains(body, residualThinkStart) {
		return body
	}
	return agenttools.StripThinkBlocks(body)
}
