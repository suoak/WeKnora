package chat

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/models/api"
	"github.com/Tencent/WeKnora/internal/models/api/openaicompletions"
	"github.com/Tencent/WeKnora/internal/tracing/langfuse"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type u1r1Wire struct{ *openaicompletions.Client }

func (*u1r1Wire) GetModelID() string   { return "u1-test" }
func (*u1r1Wire) GetModelName() string { return "u1-test" }

func TestU1R1WrappedParserPublicationVersusCut(t *testing.T) {
	t.Setenv("SSRF_WHITELIST", "127.0.0.1")
	// Loopback telemetry, no configured production endpoint or credentials.
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer sink.Close()
	mgr, err := langfuse.Init(langfuse.Config{
		Enabled:        true,
		Host:           sink.URL,
		PublicKey:      "fixture",
		SecretKey:      "fixture",
		SampleRate:     1,
		FlushAt:        1,
		QueueSize:      16,
		FlushInterval:  time.Hour,
		RequestTimeout: time.Second,
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		require.NoError(t, mgr.Shutdown(ctx))
		_, err := langfuse.Init(langfuse.Config{})
		require.NoError(t, err)
	})
	for _, order := range []string{"parsed-before-cut", "cut-before-parsed", "concurrent"} {
		t.Run(order, func(t *testing.T) {
			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				if _, err := fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n"); err != nil {
					return
				}
				w.(http.Flusher).Flush()
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				if _, err := fmt.Fprint(w,
					"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]"+
						",\"usage\":{\"prompt_tokens\":48640,\"completion_tokens\":181,"+
						"\"total_tokens\":48821,\"prompt_cache_hit_tokens\":39424}}\n\n"); err != nil {
					return
				}
				w.(http.Flusher).Flush()
				<-r.Context().Done() // deliberately no [DONE]
			}))
			defer server.Close()
			client := &u1r1Wire{
				openaicompletions.New(openaicompletions.Config{
					Endpoint: api.Endpoint{
						BaseURL: server.URL,
						Model:   "u1-test",
						Auth:    api.NoAuth(),
						Client:  server.Client(),
					},
					Settings: api.DefaultOpenAICompletions(),
				}),
			}
			wrapped := &concurrencyChat{inner: &langfuseChat{inner: client}}
			book := api.NewUsageBook(api.UsageIdentity{
				SessionID: "s",
				MessageID: "m",
				RequestID: "r",
			},
				types.TokenUsage{})
			call, err := book.Begin()
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(api.WithUsageCall(context.Background(), call))
			defer cancel()
			out, err := wrapped.ChatStream(ctx, []Message{{Role: "user", Content: "q"}}, nil)
			require.NoError(t, err)
			select {
			case _, ok := <-out:
				require.True(t, ok, "wrapped stream closed before its first frame")
			case <-time.After(3 * time.Second):
				t.Fatal("initial real frame did not traverse wrappers")
			}
			drained := make(chan int, 1)
			go func() {
				frames := 0
				for range out {
					frames++
				}
				drained <- frames
			}()
			var cut api.UsageView
			switch order {
			case "cut-before-parsed":
				cut = book.Cut()
				close(release)
			case "concurrent":
				ready := make(chan api.UsageView, 1)
				go func() { <-release; ready <- book.Cut() }()
				close(release)
				cut = <-ready
			default:
				close(release)
			}
			require.Eventually(t,
				func() bool {
					return call.Snapshot().Known ||
						book.LateSnapshots() > 0
				},
				3*time.Second,
				time.Millisecond)
			if order == "parsed-before-cut" {
				cut = book.Cut()
			}
			cancel()
			select {
			case frames := <-drained:
				t.Logf("drained %d additional frames before stream closed", frames)
			case <-time.After(3 * time.Second):
				t.Fatal("wrapped cancellation did not terminate")
			}
			if cut.Usage.TotalTokens > 0 {
				require.Equal(t, 48821, cut.Usage.TotalTokens)
				require.Equal(t, 39424, cut.Usage.CacheReadTokens)
				require.False(t, cut.Partial)
			} else {
				require.True(t, cut.Partial)
				require.Positive(t,
					book.LateSnapshots(),
					"late receipt must be diagnosed, never silently represented as "+
						"complete")
			}
			require.Equal(t, cut, book.Cut())
			require.Equal(t, 1, cut.Attempts)
		})
	}
}
