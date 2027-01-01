package api

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
)

// UsageIdentity binds this in-memory book to one execution, never to a model
// instance. TurnID distinguishes repeated executions even with identical IDs.
// U1 does not persist/recover this book or account snapshots arriving after Cut.
type UsageIdentity struct {
	SessionID, MessageID, RequestID string
	TurnID                          uint64
}

// UsageSnapshot records the latest counters and finality reported for one attempt.
type UsageSnapshot struct {
	Version      uint64
	Usage        types.TokenUsage
	Known, Final bool
}

// UsageView aggregates the seed and one snapshot per attempt.
type UsageView struct {
	Identity UsageIdentity
	Usage    types.TokenUsage
	Partial  bool
	Attempts int
}

// UsageBook tracks model calls and freezes the turn total at the first cut.
type UsageBook struct {
	mu sync.Mutex
	id UsageIdentity
	// seed is an explicitly carried aggregate from the caller, not from a
	// failure terminal. Execute's production seed contains calibration only.
	seed   types.TokenUsage
	calls  []*UsageCall
	cut    bool
	result UsageView
	late   uint64
}

// UsageCall tracks the latest snapshot of a single model attempt.
type UsageCall struct {
	book      *UsageBook
	attempt   uint64
	snapshot  UsageSnapshot
	parser    bool
	lateNoted bool
}

var usageTurnSequence atomic.Uint64

// NewUsageBook assigns a new turn ID and starts accounting from seed.
func NewUsageBook(id UsageIdentity, seed types.TokenUsage) *UsageBook {
	id.TurnID = usageTurnSequence.Add(1)
	return &UsageBook{id: id, seed: seed}
}

// Begin registers an attempt unless the turn has already been settled.
func (b *UsageBook) Begin() (*UsageCall, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cut {
		return nil, errors.New("usage turn already settled")
	}
	c := &UsageCall{book: b, attempt: uint64(len(b.calls) + 1)}
	b.calls = append(b.calls, c)
	return c, nil
}

// Identity returns the owning turn and the one-based attempt number.
func (c *UsageCall) Identity() (UsageIdentity, uint64) {
	if c == nil || c.book == nil {
		return UsageIdentity{}, 0
	}
	return c.book.id, c.attempt
}

// View is provisional. Cut uses this same lock as Publish: every publication
// linearized before Cut is included; a later publication cannot change result.
// There is no grace timer or dependency on producer exit/Done delivery.
func (b *UsageBook) viewLocked() UsageView {
	v := UsageView{Identity: b.id, Usage: b.seed, Attempts: len(b.calls)}
	for _, c := range b.calls {
		s := c.snapshot
		if s.Known {
			v.Usage.Accumulate(s.Usage)
		}
		if !s.Known || !s.Final {
			v.Partial = true
		}
	}
	return v
}

// View returns the current aggregate or the frozen result after Cut.
func (b *UsageBook) View() UsageView {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cut {
		return b.result
	}
	return b.viewLocked()
}

// Cut freezes the aggregate and returns the same result on subsequent calls.
func (b *UsageBook) Cut() UsageView {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.cut {
		b.result = b.viewLocked()
		b.cut = true
	}
	return b.result
}

// LateSnapshots reports how many valid snapshots arrived after Cut.
func (b *UsageBook) LateSnapshots() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.late
}

type usageCallKey struct{}

// WithUsageCall associates a model attempt with the request context.
func WithUsageCall(ctx context.Context, c *UsageCall) context.Context {
	return context.WithValue(ctx, usageCallKey{}, c)
}

func usageCall(ctx context.Context) *UsageCall {
	c, _ := ctx.Value(usageCallKey{}).(*UsageCall)
	return c
}

// UsageCallFromContext returns the model attempt or nil if none is attached.
func UsageCallFromContext(ctx context.Context) *UsageCall { return usageCall(ctx) }

// ArmParsedUsage selects the parser-owned path. U1 wires OpenAI completions
// only; other adapters retain a consumer-frame compatibility path, explicitly
// outside U1's parse-before-Done guarantee.
func ArmParsedUsage(ctx context.Context) {
	if c := usageCall(ctx); c != nil && c.book != nil {
		c.book.mu.Lock()
		c.parser = true
		c.book.mu.Unlock()
	}
}

func validTurnUsage(u types.TokenUsage) bool {
	return u.TotalTokens > 0 || u.PromptTokens+u.CompletionTokens > 0
}

func (c *UsageCall) publish(ctx context.Context, u types.TokenUsage, final, legacy bool) {
	if c == nil || c.book == nil || !validTurnUsage(u) {
		return
	}
	b := c.book
	b.mu.Lock()
	if legacy && c.parser {
		b.mu.Unlock()
		return
	}
	if b.cut {
		b.late++
		note := !c.lateNoted
		c.lateNoted = true
		b.mu.Unlock()
		if note {
			// Diagnostic only: never log identities, counters, prompts or body.
			logger.Warn(ctx, "[Agent][U1Usage] snapshot_after_cut_unaccounted")
		}
		return
	}
	// Replace the entire snapshot and its finality together, even when a
	// correction decreases total or changes only cache fields. No max(total).
	c.snapshot = UsageSnapshot{Version: c.snapshot.Version + 1, Usage: u, Known: true, Final: final}
	b.mu.Unlock()
}

// PublishParsedUsage records provider counters and finality for the current attempt.
func PublishParsedUsage(ctx context.Context, u types.TokenUsage, final bool) {
	if c := usageCall(ctx); c != nil {
		c.publish(ctx, u, final, false)
	}
}

// ObserveLegacy records a consumer snapshot unless a parser owns this attempt.
func (c *UsageCall) ObserveLegacy(ctx context.Context, u types.TokenUsage, final bool) {
	c.publish(ctx, u, final, true)
}

// Snapshot is an observation barrier for parser contract tests; it never
// changes accounting or calls provider code.
func (c *UsageCall) Snapshot() UsageSnapshot {
	if c == nil || c.book == nil {
		return UsageSnapshot{}
	}
	c.book.mu.Lock()
	defer c.book.mu.Unlock()
	return c.snapshot
}
