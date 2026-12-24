package session

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func keepAliveFixture(t *testing.T) (*gin.Context, *httptest.ResponseRecorder, *sseKeepAlive, time.Time) {
	t.Helper()
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest("GET", "/owned-stream", nil)
	setSSEHeaders(c)
	start := time.Unix(100, 0)
	return c, recorder, &sseKeepAlive{lastWrite: start, lastSize: c.Writer.Size()}, start
}

func TestSSEKeepAliveCommentsDoNotInventAnswerOrCompletion(t *testing.T) {
	c, recorder, keepAlive, start := keepAliveFixture(t)
	require.True(t, keepAlive.pulse(c, start.Add(14*time.Second)))
	require.Empty(t, recorder.Body.String())
	require.True(t, keepAlive.pulse(c, start.Add(15*time.Second)))
	require.Equal(t, ": keep-alive\n\n", recorder.Body.String())
	require.True(t, recorder.Flushed)
	require.Contains(t, recorder.Header().Get("Content-Type"), "text/event-stream")
	require.NotContains(t, recorder.Body.String(), "data:")
	require.NotContains(t, recorder.Body.String(), "done")
	require.NotContains(t, recorder.Body.String(), "complete")
	require.True(t, keepAlive.pulse(c, start.Add(29*time.Second)))
	require.Equal(t, 1, strings.Count(recorder.Body.String(), ": keep-alive"))
	require.True(t, keepAlive.pulse(c, start.Add(30*time.Second)))
	require.Equal(t, 2, strings.Count(recorder.Body.String(), ": keep-alive"))
}

func TestSSEKeepAliveResetsOnlyWhenResponseBytesAreWritten(t *testing.T) {
	c, recorder, keepAlive, start := keepAliveFixture(t)
	c.SSEvent("message", gin.H{"response_type": "answer", "content": "verified technical fact", "done": false})
	c.Writer.Flush()
	written := recorder.Body.String()
	require.True(t, keepAlive.pulse(c, start.Add(14*time.Second)))
	require.True(t, keepAlive.pulse(c, start.Add(28*time.Second)))
	require.Equal(t, written, recorder.Body.String(), "active response data resets the idle interval")
	require.True(t, keepAlive.pulse(c, start.Add(29*time.Second)))
	require.Equal(t, written+": keep-alive\n\n", recorder.Body.String())
	require.Equal(t, 1, strings.Count(recorder.Body.String(), "data:"))
}

type failedKeepAliveWriter struct{ gin.ResponseWriter }

func (w failedKeepAliveWriter) WriteString(string) (int, error) { return 0, io.ErrClosedPipe }

func TestSSEKeepAliveStopsOnDisconnectAndWriteFailure(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		c, recorder, keepAlive, start := keepAliveFixture(t)
		if cancelled {
			ctx, cancel := context.WithCancel(c.Request.Context())
			cancel()
			c.Request = c.Request.WithContext(ctx)
		} else {
			c.Writer = failedKeepAliveWriter{c.Writer}
		}
		require.False(t, keepAlive.pulse(c, start.Add(15*time.Second)))
		require.Empty(t, recorder.Body.String())
	}
}

// The keepalive comment bytes and a normal event frame are shared with the
// frontend real-parser regression via a checked-in fixture. This test binds
// that fixture to the actual handler writer so the JS test cannot drift onto
// a hand-written producer string.
func TestSSEKeepAliveWireFixtureMatchesProductionBytes(t *testing.T) {
	c, recorder, keepAlive, start := keepAliveFixture(t)
	require.True(t, keepAlive.pulse(c, start.Add(15*time.Second)))

	frameRecorder := httptest.NewRecorder()
	frameCtx, _ := gin.CreateTestContext(frameRecorder)
	frameCtx.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	setSSEHeaders(frameCtx)
	require.True(t, writeStreamResponse(frameCtx, &types.StreamResponse{
		ID: "request", ResponseType: types.ResponseTypeThinking, Content: "x", Done: false,
	}))

	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "w1-sse-keepalive.json"))
	require.NoError(t, err)
	var fixture struct {
		KeepAlive     string `json:"keepalive"`
		ThinkingFrame string `json:"thinking_frame"`
	}
	require.NoError(t, json.Unmarshal(raw, &fixture))
	require.Equal(t, fixture.KeepAlive, recorder.Body.String(),
		"fixture keepalive bytes must equal the handler keepalive writer output")
	require.Equal(t, fixture.ThinkingFrame, frameRecorder.Body.String(),
		"fixture event frame must equal the production SSE writer output")
	require.Equal(t, ": keep-alive\n\n", fixture.KeepAlive)
	require.True(t, strings.HasPrefix(fixture.ThinkingFrame, "event:message\ndata:"))
}
