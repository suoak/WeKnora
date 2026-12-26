package service

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
)

type phaseModelProbe struct {
	calls    int
	ctx      context.Context
	opts     *chat.ChatOptions
	messages []chat.Message
	response *types.ChatResponse
	stream   chan types.StreamResponse
}

func (p *phaseModelProbe) Chat(
	ctx context.Context,
	m []chat.Message,
	o *chat.ChatOptions,
) (*types.ChatResponse, error) {
	p.calls++
	if ctx != p.ctx || o != p.opts || len(m) != len(p.messages) || &m[0] != &p.messages[0] {
		panic("model decorator altered inputs")
	}
	return p.response, context.Canceled
}

func (p *phaseModelProbe) ChatStream(
	_ context.Context,
	m []chat.Message,
	o *chat.ChatOptions,
) (<-chan types.StreamResponse, error) {
	p.calls++
	return p.stream, nil
}
func (p *phaseModelProbe) GetModelName() string { return "probe" }
func (p *phaseModelProbe) GetModelID() string   { return "fixed-id" }
func TestWikiPhaseDiagnosticModelPassThrough(t *testing.T) {
	ctx, observation, recorder := phaseTestContext(t)
	p := &phaseModelProbe{
		ctx:      ctx,
		opts:     &chat.ChatOptions{},
		messages: []chat.Message{{}},
		response: &types.ChatResponse{},
		stream:   make(chan types.StreamResponse),
	}
	if wikiPhaseModel(context.Background(), p) != p {
		t.Fatal("off changed model identity")
	}
	model := wikiPhaseModel(ctx, p)
	got, err := model.Chat(ctx, p.messages, p.opts)
	if got != p.response || err != context.Canceled || p.calls != 1 ||
		recorder.take(t, 2)[1].Reason != "canceled" {
		t.Fatal("model request changed or replayed")
	}
	ch, err := model.ChatStream(ctx, p.messages, p.opts)
	if ch != p.stream || err != nil || p.calls != 2 {
		t.Fatal("stream consumed or wrapped")
	}
	if !observation.sink.tryEmit(wikiPhaseEvent{Event: "test_barrier"}) ||
		recorder.take(t, 1)[0].Event != "test_barrier" {
		t.Fatal("stream path emitted diagnostics or buffered stream data")
	}
	if model.GetModelName() != p.GetModelName() || model.GetModelID() != p.GetModelID() {
		t.Fatal("model identity changed")
	}
}
