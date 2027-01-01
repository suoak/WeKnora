package tools

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestThinkStreamAnswerSourceExcludesHiddenReasoning(t *testing.T) {
	for _, visible := range []bool{false, true} {
		splitter := NewThinkStreamSplitter()
		old, current := time.Unix(160, 0), time.Unix(170, 0)
		thought, parts := splitter.FeedWithSource("<thi", old)
		require.Empty(t, thought)
		require.Empty(t, parts)
		suffix := " <think>hidden</think>"
		if visible {
			suffix += "new"
		}
		thought, parts = splitter.FeedWithSource(suffix, current)
		require.Equal(t, "hidden", thought)
		var actual strings.Builder
		latest := time.Time{}
		for _, part := range parts {
			actual.WriteString(part.Content)
			if strings.TrimSpace(part.Content) != "" && part.At.After(latest) {
				latest = part.At
			}
		}
		if visible {
			require.Equal(t, "<thi new", actual.String())
			require.Equal(t, current, latest)
		} else {
			require.Equal(t, "<thi ", actual.String())
			require.Equal(t, old, latest)
		}
	}
}

func TestThinkStreamAnswerSourceMatchesLegacySplits(t *testing.T) {
	for _, text := range []string{
		"  <b>ok</b>!", "before<think>hidden</think>after", "<thi", "<think>open", "<think>x</thi",
	} {
		for split := 0; split <= len(text); split++ {
			legacy, source := NewThinkStreamSplitter(), NewThinkStreamSplitter()
			var thoughts, answers, wantThoughts, wantAnswers strings.Builder
			for i, part := range []string{text[:split], text[split:]} {
				th, ans := legacy.Feed(part)
				wantThoughts.WriteString(th)
				wantAnswers.WriteString(ans)
				th, spans := source.FeedWithSource(part, time.Unix(int64(i), 0))
				thoughts.WriteString(th)
				for _, span := range spans {
					answers.WriteString(span.Content)
				}
			}
			th, ans := legacy.Flush()
			wantThoughts.WriteString(th)
			wantAnswers.WriteString(ans)
			th, spans := source.FlushWithSource()
			thoughts.WriteString(th)
			for _, span := range spans {
				answers.WriteString(span.Content)
			}
			require.Equal(t, wantThoughts.String(), thoughts.String())
			require.Equal(t, wantAnswers.String(), answers.String())
		}
	}
}
