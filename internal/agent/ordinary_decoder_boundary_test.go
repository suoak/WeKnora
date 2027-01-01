package agent

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/modelcontext"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestOrdinaryDecoderUnknownReferenceExactProjection(t *testing.T) {
	registry := modelcontext.NewRegistry(true)
	input := strings.Repeat("合", 500) + `<ref id="c1"/>` + strings.Repeat("。", 10)
	want := strings.Repeat("合", 500) + strings.Repeat("。", 10)
	decoder := registry.StreamDecoder()
	var output strings.Builder
	runes := []rune(input)
	for i := 0; i < 24; i++ {
		output.WriteString(decoder.Feed(string(runes[i*len(runes)/24 : (i+1)*len(runes)/24])))
	}
	output.WriteString(decoder.Flush())
	require.Equal(t, 524, len(runes))
	require.Equal(t, 14, len([]rune(`<ref id="c1"/>`)))
	require.Equal(t, want, output.String(), "only the unknown protocol tag is removed; prose is byte-identical")
	require.Equal(t, 510, len([]rune(output.String())))
	require.NotContains(t, output.String(), "<ref")
}

func TestOrdinaryDecoderProseSuffixSource(t *testing.T) {
	decoder := modelcontext.NewRegistry(true).StreamDecoder()
	require.Equal(t, "befo", decoder.Feed("before"))
	require.Equal(t, "reafte", decoder.Feed("after"))
	require.Equal(t, "r", decoder.Flush(), "the pre-existing decoder, not the coalescer, holds res:// prefixes")
}

// These are two indistinguishable prefixes at a display boundary. Restoring
// literal "re" early makes a subsequent valid resource handle unrecoverable;
// flushing a known citation drops its pending prefix. A safe optional decoder
// contract must retain provenance and report resolution, rather than guess
// from the prefix or discard parser state at the display boundary.
func TestOrdinaryDecoderMidBoundaryFlushIsUnsafe(t *testing.T) {
	for _, kind := range []string{"reference", "resource"} {
		t.Run(kind, func(t *testing.T) {
			registry := modelcontext.NewRegistry(true)
			var token string
			split := 2
			if kind == "reference" {
				handle := registry.RegisterChunk(modelcontext.ChunkReference{
					ChunkID: "synthetic-chunk", KnowledgeID: "synthetic-doc", KnowledgeBaseID: "synthetic-kb",
				})
				token = `<ref id="` + handle + `"/>`
				split = len(`<ref id="`)
			} else {
				encoded := registry.EncodeMessages([]chat.Message{{
					Role: "tool", Content: "![synthetic](resource://AbCdEfGhIjKlMnOpQrStUv)",
				}})
				token = regexp.MustCompile(`res://[0-9]+`).FindString(encoded[0].Content)
			}
			require.NotEmpty(t, token)
			decoder := registry.StreamDecoder()
			before := decoder.Feed(token[:split])
			middle := decoder.Flush() // Deliberately unsafe control, never used by the product.
			after := decoder.Feed(token[split:]) + decoder.Flush()
			want := registry.DecodeOutputText(token)
			require.NotEmpty(t, want)
			require.NotEqual(t, want, before+middle+after,
				"an intermediate Flush cannot replace provenance-aware, non-destructive resolution")
		})
	}
}

func TestOrdinaryProtocolAcrossDisplayBoundaries(t *testing.T) {
	for _, protocol := range []string{"registered_reference", "registered_resource"} {
		for _, boundary := range []types.ResponseType{types.ResponseTypeThinking, types.ResponseTypeToolCall} {
			for _, done := range []bool{false, true} {
				t.Run(protocol+"/"+string(boundary)+"/"+map[bool]string{false: "eof", true: "done"}[done],
					func(t *testing.T) {
						synctest.Test(t, func(t *testing.T) {
							model := &mockChat{}
							e := newTestEngine(t, model)
							var token string
							if protocol == "registered_reference" {
								handle := e.modelContext.RegisterChunk(modelcontext.ChunkReference{
									ChunkID: "synthetic-chunk", KnowledgeID: "synthetic-doc",
									KnowledgeBaseID: "synthetic-kb",
								})
								token = `<ref id="` + handle + `"/>`
							} else {
								encoded := e.modelContext.EncodeMessages([]chat.Message{{
									Role: "tool", Content: "![synthetic](resource://AbCdEfGhIjKlMnOpQrStUv)",
								}})
								token = regexp.MustCompile(`res://[0-9]+`).FindString(encoded[0].Content)
							}
							require.NotEmpty(t, token)
							split := 2
							if protocol == "registered_reference" {
								split = len(`<ref id="`)
							}
							frames := []types.StreamResponse{
								{ResponseType: types.ResponseTypeAnswer, Content: "first "},
								{ResponseType: types.ResponseTypeAnswer, Content: token[:split]},
								{ResponseType: boundary, Content: "", Data: map[string]any{
									"tool_call_id": "tool", "tool_name": "read_document",
								}},
							}
							if boundary == types.ResponseTypeThinking {
								frames[2].Content = "thought"
							}
							if done {
								frames = append(frames, types.StreamResponse{
									ResponseType: types.ResponseTypeAnswer, Content: token[split:] + " tail",
									Done: true, FinishReason: "stop",
								})
							}
							model.responses = []mockResponse{{chunks: frames}}
							ctx, window := ordinaryCoalesceContext(t.Context())
							defer window.Close()
							var body strings.Builder
							e.eventBus.On(event.EventAgentFinalAnswer, func(_ context.Context, evt event.Event) error {
								body.WriteString(evt.Data.(event.AgentFinalAnswerData).Content)
								return nil
							})
							response, err := e.streamThinkingToEventBus(ctx, emptyMessages(), nil, 0, "s")
							if done {
								require.NoError(t, err)
								want := e.modelContext.DecodeOutputText("first " + token + " tail")
								require.Equal(t, want, body.String())
								require.Equal(t, want, response.Content)
								if protocol == "registered_reference" {
									require.Contains(t, want, "synthetic-chunk")
								}
							} else {
								require.Error(t, err)
								require.Nil(t, response)
								require.Equal(t, "first ", body.String())
							}
							require.NotContains(t, body.String(), "<ref")
							require.NotContains(t, body.String(), "res://")
							settled := body.String()
							time.Sleep(time.Second)
							require.Equal(t, settled, body.String())
						})
					})
			}
		}
	}
}
