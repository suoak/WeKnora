package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Diagnostic events are not durable state or publication/settlement evidence.
// Default off; an explicit exact KB allowlist is also mandatory. No context
// fields, error strings or payloads are formatted, even on private contexts.
const wikiPhaseEventCap = 1024

var wikiDiagnosticBusy = errors.New("diagnostic_busy")
var wikiDiagnosticNotCoalesced = errors.New("diagnostic_not_coalesced")

type wikiPhaseKey struct{}
type wikiPhasePageKey struct{}

func withWikiDiagnosticPage(ctx context.Context, page string) context.Context {
	if ctx.Value(wikiPhaseKey{}) == nil {
		return ctx
	}
	return context.WithValue(ctx, wikiPhasePageKey{}, page)
}

type wikiPhaseObservation struct {
	mu                             sync.Mutex
	count                          int
	limitSent                      bool
	execution                      string
	sourceSHA                      string
	sourceModified                 *bool
	tenant                         uint64
	kb, source, taskHash, taskType string
	emit                           func(wikiPhaseEvent)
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
	Span           int       `json:"phase_id"`
	Event          string    `json:"event"`
	Started        time.Time `json:"phase_started_at"`
	At             time.Time `json:"observed_at"`
	ElapsedMS      int64     `json:"elapsed_ms"`
	Reason         string    `json:"reason"`
}

func wikiDiagnosticHash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func withWikiPhaseDiagnostics(ctx context.Context, tenant uint64, kb, source, taskType, taskID string) context.Context {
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
	p := &wikiPhaseObservation{execution: uuid.NewString(), tenant: tenant, kb: kb, source: source, taskHash: wikiDiagnosticHash(taskID), taskType: taskType}
	p.sourceSHA = "unknown"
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
	p.emit = func(e wikiPhaseEvent) { b, _ := json.Marshal(e); log.Printf("wiki_phase %s", b) }
	return context.WithValue(ctx, wikiPhaseKey{}, p)
}

func wikiPhaseAllowed(phase string) bool {
	switch phase {
	case "execution", "generation_admission", "generation_source_fence", "generation_lease_wait", "generation_lease_held", "generation_wait_successor", "claim_recovery", "prepare", "map", "taxonomy", "reduce", "postprocess", "settle", "followup", "source_proof", "generation_read", "slug_lock_wait", "page_reduce", "page_generation", "model_request", "commit_proof_cas", "finalize_prepare", "finalize_rows", "finalize_block", "finalize_source_proof", "finalize_index", "finalize_backlink_preflight", "finalize_clean_links", "finalize_cross_links", "finalize_backlink_commit", "finalize_prune", "finalize_settle":
		return true
	}
	return false
}

// A start event is emitted before the boundary: a hung call remains visible.
// End is idempotent and records only error categories, never err.Error().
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
	started := time.Now()
	pageHash := ""
	if page != "" {
		pageHash = wikiDiagnosticHash(page)
	}
	p.mu.Lock()
	if p.count >= wikiPhaseEventCap {
		if !p.limitSent {
			p.limitSent = true
			p.emit(wikiPhaseEvent{Schema: 1, SourceSHA: p.sourceSHA, SourceModified: p.sourceModified, Execution: p.execution, Tenant: p.tenant, KB: p.kb, TaskHash: p.taskHash, TaskType: p.taskType, Phase: "diagnostic_limit", Event: "limit", At: started.UTC(), Reason: "truncated"})
		}
		p.mu.Unlock()
		return wikiNoPhase
	}
	p.count += 2
	span := p.count / 2
	event := wikiPhaseEvent{Schema: 1, SourceSHA: p.sourceSHA, SourceModified: p.sourceModified, Execution: p.execution, Tenant: p.tenant, KB: p.kb, Source: p.source, TaskHash: p.taskHash, TaskType: p.taskType, Phase: phase, PageHash: pageHash, Span: span, Event: "start", Started: started.UTC(), At: started.UTC(), Reason: "pending"}
	p.emit(event)
	p.mu.Unlock()
	var once sync.Once
	return func(err error) {
		once.Do(func() {
			event.Event = "end"
			event.At = time.Now().UTC()
			event.ElapsedMS = time.Since(started).Milliseconds()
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
			if errors.Is(err, wikiDiagnosticBusy) {
				event.Reason = "busy"
			}
			if errors.Is(err, wikiDiagnosticNotCoalesced) {
				event.Reason = "not_coalesced"
			}
			p.mu.Lock()
			defer p.mu.Unlock()
			p.emit(event)
		})
	}
}
