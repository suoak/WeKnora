package openaicompletions

import (
	"context"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/models/api"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

// Real decoder -> synchronous publication -> canceled Process emit -> Aborted
// return, with no End/Done delivery. Consumer-frame fallback cannot satisfy it.
func TestU1ParserPublishesBeforeAbortedEmit(t *testing.T) {
	book := api.NewUsageBook(api.UsageIdentity{SessionID: "s", MessageID: "m", RequestID: "r"}, types.TokenUsage{})
	call, err := book.Begin()
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	ctx = api.WithUsageCall(ctx, call)
	cancel()
	client := New(Config{Endpoint: api.Endpoint{Model: "fixture"}, Settings: api.DefaultOpenAICompletions()})
	ch := make(chan types.StreamResponse)
	client.processStream(ctx,
		strings.NewReader("data: {\"choices\":[{\"delta\":{},"+
			"\"finish_reason\":\"tool_calls\"}],"+
			"\"usage\":{\"prompt_tokens\":48640,\"completion_tokens\":181,"+
			"\"total_tokens\":48821,\"prompt_cache_hit_tokens\":39424,"+
			"\"prompt_cache_miss_tokens\":9216}}\n\n"),
		ch,
		nil)
	snapshot := call.Snapshot()
	require.True(t, snapshot.Known)
	require.True(t, snapshot.Final)
	require.Equal(t, 48821, book.Cut().Usage.TotalTokens)
	require.Equal(t, 39424, book.Cut().Usage.CacheReadTokens)
	select {
	case <-ch:
		t.Fatal("no consumer frame should be required after canceled emit")
	default:
	}
}

// Finish without final usage must not promote an earlier known-only snapshot.
func TestU1FinishDoesNotInventProtocolFinalUsage(t *testing.T) {
	book := api.NewUsageBook(api.UsageIdentity{RequestID: "r"}, types.TokenUsage{})
	call, err := book.Begin()
	require.NoError(t, err)
	ctx := api.WithUsageCall(context.Background(), call)
	client := New(Config{Endpoint: api.Endpoint{Model: "fixture"}, Settings: api.DefaultOpenAICompletions()})
	ch := make(chan types.StreamResponse, 8)
	client.processStream(ctx,
		strings.NewReader("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":100,"+
			"\"completion_tokens\":0,\"total_tokens\":100}}\n\ndata: "+
			"{\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}"+
			"\n\ndata: [DONE]\n\n"),
		ch,
		nil)
	cut := book.Cut()
	require.Equal(t, 100, cut.Usage.TotalTokens)
	require.True(t, cut.Partial, "reader exit/finish alone does not finalize old snapshot")
}
