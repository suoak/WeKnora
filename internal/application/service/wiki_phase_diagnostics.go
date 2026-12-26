package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

// Diagnostic events are not durable state or publication/settlement evidence.
// Default off; an explicit exact KB allowlist is also mandatory. No context
// fields, error strings or payloads are formatted, even on private contexts.
const (
	wikiPhaseEventCap      = 1024
	wikiPhaseSchemaVersion = 2
)

var (
	errWikiDiagnosticBusy         = errors.New("diagnostic_busy")
	errWikiDiagnosticNotCoalesced = errors.New("diagnostic_not_coalesced")
	errWikiDiagnosticNotFound     = errors.New("diagnostic_not_found")
)

type (
	wikiPhaseKey     struct{}
	wikiPhasePageKey struct{}
)

func withWikiDiagnosticPage(ctx context.Context, page string) context.Context {
	if ctx.Value(wikiPhaseKey{}) == nil {
		return ctx
	}
	return context.WithValue(ctx, wikiPhasePageKey{}, page)
}

// One process-wide bounded sink; no business goroutine serializes JSON or
// invokes the writer. A stuck writer can retain one worker, never a lease owner.
const wikiPhaseQueueCap = 1024

type wikiPhaseSink struct {
	queue       chan wikiPhaseEvent
	dropped     atomic.Uint64
	writeErrors atomic.Uint64
	stop        chan struct{}
	stopped     chan struct{}
}

func newWikiPhaseSink(capacity int, write func(wikiPhaseEvent) error) *wikiPhaseSink {
	s := &wikiPhaseSink{
		queue:   make(chan wikiPhaseEvent, capacity),
		stop:    make(chan struct{}),
		stopped: make(chan struct{}),
	}
	go func() {
		defer close(s.stopped)
		for {
			select {
			case <-s.stop:
				return
			case e := <-s.queue:
				e.SinkDroppedTotal = s.dropped.Load()
				e.SinkWriteErrorsTotal = s.writeErrors.Load()
				if e.executionDrops != nil {
					e.ExecutionDroppedTotal = e.executionDrops.Load()
				}
				if err := write(e); err != nil {
					s.writeErrors.Add(1)
					if e.executionDrops != nil {
						e.executionDrops.Add(1)
					}
				}
			}
		}
	}()
	return s
}

// tryEmit is strictly nonblocking, including when the consumer is stuck in I/O.
// Counters remain visible in subsequent delivered events. A saturated/unavailable
// output cannot guarantee a per-execution terminal event: coverage is unknown.
func (s *wikiPhaseSink) tryEmit(e wikiPhaseEvent) bool {
	select {
	case s.queue <- e:
		return true
	default:
		s.dropped.Add(1)
		return false
	}
}

var wikiPhaseOutput struct {
	once sync.Once
	sink *wikiPhaseSink
}

func defaultWikiPhaseSink() *wikiPhaseSink {
	wikiPhaseOutput.once.Do(func() {
		wikiPhaseOutput.sink = newWikiPhaseSink(wikiPhaseQueueCap, func(e wikiPhaseEvent) error {
			b, err := json.Marshal(e)
			if err != nil {
				return err
			}
			_, err = os.Stderr.Write(append(append([]byte("wiki_phase "), b...), '\n'))
			return err
		})
	})
	return wikiPhaseOutput.sink
}

type wikiPhaseObservation struct {
	reserved                       atomic.Uint64
	limitSent                      atomic.Bool
	dropped                        atomic.Uint64
	execution                      string
	sourceSHA                      string
	sourceModified                 *bool
	tenant                         uint64
	kb, source, taskHash, taskType string
	sink                           *wikiPhaseSink
	now                            func() time.Time
}

type wikiPhaseEvent struct {
	Schema         int       `json:"schema_version"`
	SourceSHA      string    `json:"app_source_sha"`
	SourceModified *bool     `json:"app_source_modified,omitempty"`
	Execution      string    `json:"execution_id"`
	Tenant         uint64    `json:"tenant_id"`
	KB             string    `json:"knowledge_base_id"`
	Source         string    `json:"source_id,omitempty"`
	TaskHash       string    `json:"task_id_hash"`
	TaskType       string    `json:"task_type"`
	Phase          string    `json:"phase"`
	PageHash       string    `json:"page_hash,omitempty"`
	Span           uint64    `json:"phase_id"`
	Event          string    `json:"event"`
	Entered        time.Time `json:"phase_entered_at"`
	// Start publication precedes the measured call. Only the end event can
	// state the post-publication measurement baseline without a data race.
	Started               *time.Time `json:"measurement_started_at,omitempty"`
	At                    time.Time  `json:"observed_at"`
	ElapsedMS             int64      `json:"elapsed_ms"`
	Reason                string     `json:"reason"`
	TimingScope           string     `json:"timing_scope"`
	SinkDroppedTotal      uint64     `json:"sink_dropped_total"`
	ExecutionDroppedTotal uint64     `json:"execution_dropped_total"`
	SinkWriteErrorsTotal  uint64     `json:"sink_write_errors_total"`
	executionDrops        *atomic.Uint64
}

func wikiDiagnosticHash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func withWikiPhaseDiagnostics(
	ctx context.Context,
	tenant uint64,
	kb, source, taskType, taskID string,
) context.Context {
	if os.Getenv("KNOWHUB_WIKI_PROGRESS_DIAGNOSTICS") != "1" || tenant == 0 {
		return ctx
	}
	id, err := uuid.Parse(kb)
	if err != nil || id.String() != kb {
		return ctx
	}
	allowed := false
	for _, v := range strings.Split(os.Getenv("KNOWHUB_WIKI_DIAGNOSTIC_KBS"), ",") {
		if strings.TrimSpace(v) == kb {
			allowed = true
		}
	}
	if !allowed {
		return ctx
	}
	if source != "" {
		id, err = uuid.Parse(source)
		if err != nil || id.String() != source {
			source = ""
		}
	}
	switch taskType {
	case "wiki:ingest", "wiki:finalize", "wiki:page_refresh":
	default:
		taskType = "unknown"
	}
	p := &wikiPhaseObservation{
		execution: uuid.NewString(),
		tenant:    tenant,
		kb:        kb,
		source:    source,
		taskHash:  wikiDiagnosticHash(taskID),
		taskType:  taskType,
		sourceSHA: "unknown",
		sink:      defaultWikiPhaseSink(),
		now:       time.Now,
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, v := range info.Settings {
			if v.Key == "vcs.revision" && len(v.Value) == 40 {
				p.sourceSHA = v.Value
			}
			if v.Key == "vcs.modified" {
				modified := v.Value == "true"
				p.sourceModified = &modified
			}
		}
	}
	return context.WithValue(ctx, wikiPhaseKey{}, p)
}

func wikiPhaseAllowed(phase string) bool {
	switch phase {
	case "execution",
		"generation_admission",
		"generation_source_fence",
		"generation_lease_wait",
		"generation_lease_held",
		"generation_wait_successor",
		"claim_recovery",
		"prepare",
		"map",
		"taxonomy",
		"reduce",
		"postprocess",
		"settle",
		"followup",
		"source_proof",
		"generation_read",
		"slug_lock_wait",
		"page_reduce",
		"page_generation",
		"derived_refresh",
		"publish_drafts",
		"model_request",
		"commit_proof_cas",
		"finalize_prepare",
		"finalize_rows",
		"finalize_block",
		"finalize_source_proof",
		"finalize_index",
		"finalize_backlink_preflight",
		"finalize_clean_links",
		"finalize_cross_links",
		"finalize_backlink_commit",
		"finalize_prune",
		"finalize_settle":
		return true
	}
	return false
}

func wikiPhaseTimingScope(phase string) string {
	switch phase {
	case "commit_proof_cas", "publish_drafts":
		return "inclusive_service_call_not_commit_attestation"
	case "execution",
		"generation_lease_held",
		"page_reduce",
		"derived_refresh",
		"prepare",
		"map",
		"taxonomy",
		"reduce",
		"postprocess",
		"settle",
		"followup",
		"finalize_prepare",
		"finalize_rows",
		"finalize_block",
		"finalize_source_proof",
		"finalize_index",
		"finalize_backlink_preflight",
		"finalize_clean_links",
		"finalize_cross_links",
		"finalize_backlink_commit",
		"finalize_prune",
		"finalize_settle":
		return "inclusive_boundary_may_include_deferred_cleanup"
	default:
		return "call_boundary"
	}
}

func (p *wikiPhaseObservation) emit(e wikiPhaseEvent) {
	e.executionDrops = &p.dropped
	if !p.sink.tryEmit(e) {
		p.dropped.Add(1)
	}
}

// No mutex, sink callback, serialization or waiting occurs on the producer.
func wikiBeginPhase(ctx context.Context, phase, page string) func(error) {
	p, _ := ctx.Value(wikiPhaseKey{}).(*wikiPhaseObservation)
	if p == nil || !wikiPhaseAllowed(phase) {
		return wikiNoPhase
	}
	if page == "" {
		page, _ = ctx.Value(wikiPhasePageKey{}).(string)
	}
	return wikiBeginObservedPhase(p, phase, page)
}
func wikiNoPhase(error) {}

func wikiBeginObservedPhase(p *wikiPhaseObservation, phase, page string) func(error) {
	ticket := p.reserved.Add(2)
	if ticket > wikiPhaseEventCap {
		if p.limitSent.CompareAndSwap(false, true) {
			p.emit(
				wikiPhaseEvent{
					Schema:         wikiPhaseSchemaVersion,
					SourceSHA:      p.sourceSHA,
					SourceModified: p.sourceModified,
					Execution:      p.execution,
					Tenant:         p.tenant,
					KB:             p.kb,
					Source:         p.source,
					TaskHash:       p.taskHash,
					TaskType:       p.taskType,
					Phase:          "diagnostic_limit",
					Event:          "limit",
					At:             p.now().UTC(),
					Reason:         "truncated",
					TimingScope:    "diagnostic_limit",
				},
			)
		}
		return wikiNoPhase
	}
	pageHash := ""
	if page != "" {
		pageHash = wikiDiagnosticHash(page)
	}
	entered := p.now()
	event := wikiPhaseEvent{
		Schema:         wikiPhaseSchemaVersion,
		SourceSHA:      p.sourceSHA,
		SourceModified: p.sourceModified,
		Execution:      p.execution,
		Tenant:         p.tenant,
		KB:             p.kb,
		Source:         p.source,
		TaskHash:       p.taskHash,
		TaskType:       p.taskType,
		Phase:          phase,
		PageHash:       pageHash,
		Span:           ticket / 2,
		Event:          "start",
		Entered:        entered.UTC(),
		At:             entered.UTC(),
		Reason:         "pending",
		TimingScope:    wikiPhaseTimingScope(phase),
	}
	p.emit(event)
	// Exclude start-event preparation/admission. Consumer I/O is entirely async.
	started := p.now()
	var ended atomic.Bool
	return func(err error) {
		if !ended.CompareAndSwap(false, true) {
			return
		}
		finished := p.now()
		baseline := started.UTC()
		event.Event = "end"
		event.At = finished.UTC()
		event.Started = &baseline
		event.ElapsedMS = finished.Sub(started).Milliseconds()
		event.Reason = "returned"
		if err != nil {
			event.Reason = "error"
		}
		if errors.Is(err, context.Canceled) {
			event.Reason = "canceled"
		}
		if errors.Is(err, context.DeadlineExceeded) {
			event.Reason = "timeout"
		}
		if errors.Is(err, errWikiDiagnosticBusy) {
			event.Reason = "busy"
		}
		if errors.Is(err, errWikiDiagnosticNotCoalesced) {
			event.Reason = "not_coalesced"
		}
		if errors.Is(err, errWikiDiagnosticNotFound) {
			event.Reason = "not_found"
		}
		p.emit(event)
	}
}
