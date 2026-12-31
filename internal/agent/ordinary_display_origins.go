package agent

import (
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/modelcontext"
	"github.com/Tencent/WeKnora/internal/types"
)

var errOrdinaryDisplayBoundary = errors.New("ordinary display boundary buffer unavailable")

const (
	ordinaryDisplayMaxEvents = 16
	ordinaryDisplayMaxBytes  = 64 * 1024
)

type ordinaryDisplayEvent struct {
	chunk  types.StreamResponse
	origin uint64
	at     time.Time
	bytes  int
}

// Only display callbacks wait. The driver still processes every original raw
// frame, queue check, tool transition, terminal and usage record immediately.
// Source parsing proceeds on this same goroutine; no callback runs in a worker.
type ordinaryDisplayOrigins struct {
	decoder  *modelcontext.OriginStreamDecoder
	emit     func(*types.StreamResponse, time.Time) error
	times    map[uint64]time.Time
	pending  []ordinaryDisplayEvent
	bytes    int
	degraded bool
}

func (r *ordinaryDisplayOrigins) blockedBefore(origin uint64) bool {
	for _, pending := range r.decoder.PendingOrigins() {
		if pending < origin {
			return true
		}
	}
	return false
}

func (r *ordinaryDisplayOrigins) drain(origin uint64) error {
	for len(r.pending) > 0 && r.pending[0].origin <= origin {
		if r.blockedBefore(r.pending[0].origin) {
			return nil
		}
		item := r.pending[0]
		r.pending[0] = ordinaryDisplayEvent{}
		r.pending = r.pending[1:]
		r.bytes -= item.bytes
		if err := r.emit(&item.chunk, item.at); err != nil {
			return err
		}
	}
	return nil
}

func (r *ordinaryDisplayOrigins) queue(chunk *types.StreamResponse, origin uint64, at time.Time) error {
	raw, err := json.Marshal(chunk)
	if err != nil {
		return errOrdinaryDisplayBoundary
	}
	if r.degraded || len(r.pending) >= ordinaryDisplayMaxEvents || len(raw)+r.bytes > ordinaryDisplayMaxBytes {
		// Only display order degrades: confirmed body flushes through the normal
		// authorized callback, while undecided private parser bytes stay held.
		// No raw-frame check, tool execution or terminal disposition is queued here.
		r.degraded = true
		for _, item := range r.pending {
			if err := r.emit(&item.chunk, item.at); err != nil {
				return err
			}
		}
		r.pending = nil
		r.bytes = 0
		return r.emit(chunk, at)
	}
	copy := *chunk
	copy.Data = cloneOrdinaryDisplayData(chunk.Data)
	copy.ToolCalls = append([]types.LLMToolCall(nil), chunk.ToolCalls...)
	r.pending = append(r.pending, ordinaryDisplayEvent{chunk: copy, origin: origin, at: at, bytes: len(raw)})
	r.bytes += len(raw)
	return nil
}

// Preserve concrete argument types instead of round-tripping provider data
// through JSON. The serialized record above is used only for the byte bound.
func cloneOrdinaryDisplayData(data map[string]any) map[string]any {
	if data == nil {
		return nil
	}
	copy := make(map[string]any, len(data))
	for key, value := range data {
		copy[key] = cloneOrdinaryDisplayValue(value)
	}
	return copy
}

func cloneOrdinaryDisplayValue(value any) any {
	switch value := value.(type) {
	case map[string]any:
		return cloneOrdinaryDisplayData(value)
	case []any:
		copy := make([]any, len(value))
		for i, item := range value {
			copy[i] = cloneOrdinaryDisplayValue(item)
		}
		return copy
	case []string:
		return append([]string(nil), value...)
	case json.RawMessage:
		return append(json.RawMessage(nil), value...)
	default:
		return value
	}
}

func (r *ordinaryDisplayOrigins) push(chunk *types.StreamResponse, spans []modelcontext.OriginSpan,
	origin uint64, at time.Time,
) error {
	if r.times == nil {
		r.times = make(map[uint64]time.Time)
	}
	r.times[origin] = at
	boundary := (chunk.ResponseType != types.ResponseTypeAnswer && chunk.ResponseType != "") || len(chunk.ToolCalls) > 0
	if boundary {
		copy := *chunk
		if copy.ResponseType != types.ResponseTypeThinking {
			copy.Content = "" // Decoded body is emitted once, from its attributed spans below.
			copy.Done = false // End the inline splitter only after this frame's decoded body.
		}
		if err := r.queue(&copy, origin, at); err != nil {
			return err
		}
	}
	// Parser stages can split one source frame into several adjacent spans.
	// Reunite them before the first-visible-body decision so leading spaces
	// of a visible original frame are not mistaken for a whitespace-only frame.
	var grouped []modelcontext.OriginSpan
	for _, span := range spans {
		if len(grouped) > 0 && grouped[len(grouped)-1].Origin == span.Origin {
			grouped[len(grouped)-1].Text += span.Text
		} else {
			grouped = append(grouped, span)
		}
	}
	for _, span := range grouped {
		if err := r.drain(span.Origin); err != nil {
			return err
		}
		sourceAt, ok := r.times[span.Origin]
		if !ok {
			return errOrdinaryDisplayBoundary
		}
		body := types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Content: span.Text}
		if err := r.emit(&body, sourceAt); err != nil {
			return err
		}
	}
	if err := r.drain(origin); err != nil {
		return err
	}
	if chunk.ResponseType != types.ResponseTypeThinking && chunk.Done {
		copy := types.StreamResponse{ResponseType: types.ResponseTypeAnswer, Done: true}
		if err := r.emit(&copy, at); err != nil {
			return err
		}
	}
	if len(r.decoder.PendingOrigins()) == 0 {
		r.degraded = false
	}
	keep := make(map[uint64]bool)
	for _, source := range r.decoder.PendingOrigins() {
		keep[source] = true
	}
	for source := range r.times {
		if !keep[source] {
			delete(r.times, source)
		}
	}
	return nil
}

func decodedOriginText(spans []modelcontext.OriginSpan) string {
	var text strings.Builder
	for _, span := range spans {
		text.WriteString(span.Text)
	}
	return text.String()
}

func (r *ordinaryDisplayOrigins) discard() {
	r.times = nil
	r.pending = nil
	r.bytes = 0
	r.degraded = false
}
