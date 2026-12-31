// Package synthesistiming observes one synthesis or qualified ordinary stream without owning any
// deadline, authorization, error, publication state, or goroutine.
package synthesistiming

import (
	"context"
	"sync"
	"time"
)

type contextKey struct{}

// Stage names are fixed here, never supplied by a request or an error.
type Stage uint8

// ChatStream and the following stages identify fixed measured boundaries.
const (
	ChatStream Stage = iota
	GuardStream
	GuardReceive
	GuardScope
	GuardValidateEntry
	GuardValidateFrame
	GuardSend
	Publication
	LiveProof
	Append
	stageCount
)

var stageNames = [...]string{
	"chat_stream", "guard_stream", "guard_receive", "guard_scope", "guard_validate_entry",
	"guard_validate_frame", "guard_send", "publication", "live_proof", "append",
}

type stats struct {
	started, finished, failed int64
	total, max                time.Duration
}

// Collector is request-local. Its clock is diagnostic only, never used by work.
// Closing it takes an immediate snapshot; late completions cannot change a log
// already emitted, and are explicitly represented as unfinished spans.
type Collector struct {
	mu      sync.Mutex
	now     func() time.Time
	started time.Time
	closed  bool
	stages  [stageCount]stats
	marks   [markCount]time.Duration
	marked  [markCount]bool
}

// Begin always creates an isolated observation, including when the caller
// happens to carry an observation from an earlier stream.
func Begin(ctx context.Context) (context.Context, *Collector) {
	return begin(ctx, time.Now)
}

func begin(ctx context.Context, now func() time.Time) (context.Context, *Collector) {
	c := &Collector{now: now, started: now()}
	return c.Attach(ctx), c
}

// Attach carries only this observation onto an already admitted phase. It
// cannot replace that phase's deadline, authority, values or cancellation.
func (c *Collector) Attach(ctx context.Context) context.Context {
	return context.WithValue(ctx, contextKey{}, c)
}

// Span is used on the same stack that performs the measured operation.
// End must be called once. A zero Span is a no-op for unobserved rounds.
type Span struct {
	collector *Collector
	stage     Stage
	started   time.Time
}

// Start begins an observation, or returns an inert span when no collector is
// present, including a nil context. It never changes the measured operation.
func Start(ctx context.Context, stage Stage) Span {
	if ctx == nil {
		return Span{}
	}
	c, _ := ctx.Value(contextKey{}).(*Collector)
	if c == nil || stage >= stageCount {
		return Span{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return Span{}
	}
	c.stages[stage].started++
	return Span{collector: c, stage: stage, started: c.now()}
}

// End records the elapsed time and failure flag without retaining the error.
func (s Span) End(err error) {
	c := s.collector
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	elapsed := max(c.now().Sub(s.started), 0)
	v := &c.stages[s.stage]
	v.finished++
	if err != nil {
		v.failed++
	}
	v.total += elapsed
	v.max = max(v.max, elapsed)
}

// Mark identifies a fixed first-observation boundary within one observation.
type Mark uint8

// FirstGuardFrame and the following marks name the observed first boundaries.
const (
	FirstGuardFrame Mark = iota
	FirstGuardContent
	FirstPublicationReturned
	GuardInputClosed
	GuardRejected
	StreamInputClosed
	StreamStalled
	markCount
)

var markNames = [...]string{
	"first_guard_frame_ns", "first_guard_content_ns", "first_publication_return_ns",
	"guard_input_closed_ns", "guard_rejected_ns", "stream_input_closed_ns", "stream_stalled_ns",
}

// Observe records only an elapsed time, never the content that caused a mark.
func Observe(ctx context.Context, mark Mark) {
	if ctx == nil {
		return
	}
	c, _ := ctx.Value(contextKey{}).(*Collector)
	if c == nil || mark >= markCount {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed && !c.marked[mark] {
		c.marks[mark], c.marked[mark] = max(c.now().Sub(c.started), 0), true
	}
}

// Close returns fixed scalar fields. Durations on different stacks overlap;
// receive wait includes transport, upstream decorators and their backpressure,
// and must not be presented as exclusive model time. No error is retained.
// Totals/maxima cover ended spans only; active spans are counted as unfinished.
// The caller logs once using context.Background(), without inherited fields.
func (c *Collector) Close(failed, answerComplete bool) map[string]interface{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	fields := map[string]interface{}{
		"timing_version": 1, "failed": failed, "answer_complete": answerComplete,
		"elapsed_ns":        max(c.now().Sub(c.started), 0).Nanoseconds(),
		"durations_overlap": true,
	}
	complete := true
	for stage, name := range stageNames {
		v := c.stages[stage]
		unfinished := v.started - v.finished
		complete = complete && unfinished == 0
		fields[name+"_started"] = v.started
		fields[name+"_finished"] = v.finished
		fields[name+"_failed"] = v.failed
		fields[name+"_unfinished"] = unfinished
		fields[name+"_total_ns"] = v.total.Nanoseconds()
		fields[name+"_max_ns"] = v.max.Nanoseconds()
	}
	for mark, name := range markNames {
		fields[name] = int64(-1)
		if c.marked[mark] {
			fields[name] = c.marks[mark].Nanoseconds()
		}
	}
	fields["timing_complete"] = complete
	return fields
}
