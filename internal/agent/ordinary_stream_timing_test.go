package agent

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/stretchr/testify/require"
)

func TestOrdinaryWindowTimingReportsOneSummaryWithoutSynthesis(t *testing.T) {
	var output bytes.Buffer
	app := logger.GetLogger(context.Background()).Logger
	previous := app.Out
	logger.SetOutput(&output)
	t.Cleanup(func() { logger.SetOutput(previous) })
	synctest.Test(t, func(t *testing.T) { runOrdinaryAnswerWindow(t, "continuous") })
	var summaries []string
	for _, line := range strings.Split(output.String(), "\n") {
		if strings.Contains(line, "action=ordinary_window_timing ") {
			summaries = append(summaries, line)
		}
		require.NotContains(t, line, "action=synthesis_timing ")
	}
	// Both physical rounds carry an optional Window. The second spans the
	// cutoff and completes on the same stream; neither is forced synthesis.
	require.Len(t, summaries, 2)
	for _, line := range summaries {
		require.Contains(t, line, "durations_overlap=true")
		require.Contains(t, line, "answer_window_context_cause=none")
		require.Contains(t, line, "chat_stream_finished=1")
		for _, forbidden := range []string{
			"Verified", "chunk-a", "doc-a", "kb-a", "session_id=", "request_id=", "user_id=",
		} {
			require.NotContains(t, line, forbidden)
		}
	}
}
