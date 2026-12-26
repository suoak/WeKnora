package service

import (
	"context"

	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
)

// wikiPhaseChat decorates only the existing synchronous call. It never copies
// messages/options, changes timeouts, replays a call or consumes a stream.
type wikiPhaseChat struct{ delegate chat.Chat }

func wikiPhaseModel(ctx context.Context, model chat.Chat) chat.Chat {
	if model == nil || ctx.Value(wikiPhaseKey{}) == nil {
		return model
	}
	return &wikiPhaseChat{delegate: model}
}

func (c *wikiPhaseChat) Chat(
	ctx context.Context, messages []chat.Message, opts *chat.ChatOptions,
) (response *types.ChatResponse, err error) {
	done := wikiBeginPhase(ctx, "model_request", "")
	defer func() { done(err) }()
	return c.delegate.Chat(ctx, messages, opts)
}

func (c *wikiPhaseChat) ChatStream(
	ctx context.Context, messages []chat.Message, opts *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	return c.delegate.ChatStream(ctx, messages, opts)
}
func (c *wikiPhaseChat) GetModelName() string { return c.delegate.GetModelName() }
func (c *wikiPhaseChat) GetModelID() string   { return c.delegate.GetModelID() }
