package modelcontext

import (
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/stretchr/testify/require"
)

func TestOriginStreamDecoderPreservesProseSource(t *testing.T) {
	d := NewRegistry(true).OriginStreamDecoder()
	first, err := d.Feed("before", 1)
	require.NoError(t, err)
	require.Equal(t, []OriginSpan{{Text: "befo", Origin: 1}}, first)
	require.Contains(t, d.PendingOrigins(), uint64(1))
	next, err := d.Feed("after", 3)
	require.NoError(t, err)
	require.Equal(t, "reafte", originText(next))
	require.Equal(t, uint64(1), next[0].Origin)
	require.Equal(t, "re", next[0].Text)
	tail, err := d.Flush()
	require.NoError(t, err)
	require.Equal(t, []OriginSpan{{Text: "r", Origin: 3}}, tail)
}

func TestOriginStreamDecoderProtocolSourceAndLegacyEquivalence(t *testing.T) {
	registry := NewRegistry(true)
	handle := registry.RegisterChunk(ChunkReference{
		ChunkID: "synthetic-chunk", KnowledgeID: "synthetic-doc", KnowledgeBaseID: "synthetic-kb",
	})
	encoded := registry.EncodeMessages([]chat.Message{{
		Role: "tool", Content: "resource://AbCdEfGhIjKlMnOpQrStUv",
	}})[0].Content
	for _, text := range []string{
		"before after", `prefix <ref id="` + handle + `"/> suffix`,
		encoded + " after", `unknown <ref id="c999"/> res://9999 end`,
		`<think>plain</think> with re and r`, `<ref id="c`, "res://0",
	} {
		for split := 0; split <= len(text); split++ {
			legacy := registry.StreamDecoder()
			decoder := registry.OriginStreamDecoder()
			var actual, expected strings.Builder
			for i, part := range []string{text[:split], text[split:]} {
				expected.WriteString(legacy.Feed(part))
				spans, err := decoder.Feed(part, uint64(i+1))
				require.NoError(t, err, "split=%d text=%q", split, text)
				actual.WriteString(originText(spans))
			}
			expected.WriteString(legacy.Flush())
			tail, err := decoder.Flush()
			require.NoError(t, err)
			actual.WriteString(originText(tail))
			require.Equal(t, expected.String(), actual.String(), "split=%d text=%q", split, text)
		}
	}
	for _, token := range []string{`<ref id="` + handle + `"/>`, encoded} {
		decoder := registry.OriginStreamDecoder()
		before, err := decoder.Feed(token[:2], 1)
		require.NoError(t, err)
		require.Empty(t, before)
		after, err := decoder.Feed(token[2:]+" ", 3)
		require.NoError(t, err)
		require.NotEmpty(t, after)
		for _, span := range after {
			require.Equal(t, uint64(3), span.Origin, "an atomic protocol expansion is not old provisional prose")
		}
		require.NotContains(t, originText(after), "<ref")
		require.NotContains(t, originText(after), "res://")
	}
}

func TestOriginStreamDecoderBoundsUndecidedProtocol(t *testing.T) {
	decoder := NewRegistry(true).OriginStreamDecoder()
	_, err := decoder.Feed(`<ref id="`+strings.Repeat("x", maxOriginPendingBytes), 1)
	require.ErrorIs(t, err, ErrStreamOrigins)
}
