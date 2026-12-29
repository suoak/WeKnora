package service

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

const webSearchStageEventBudget = 4096

type (
	webSearchStagesKey struct{}
	webSearchStageKey  struct{}
)

// WebDocumentSearchStageEvent contains only fixed labels and elapsed time.
// Nested stage durations are inclusive; SQL counters choose their own accounting.
type WebDocumentSearchStageEvent struct {
	Stage    string
	Phase    string
	Duration time.Duration
	Budget   string
}

func webSearchBudget(ctx context.Context) string {
	deadline, ok := ctx.Deadline()
	if !ok {
		return "none"
	}
	remaining := time.Until(deadline)
	switch {
	case remaining <= 0:
		return "expired"
	case remaining < 100*time.Millisecond:
		return "lt_100ms"
	case remaining < time.Second:
		return "lt_1s"
	default:
		return "gte_1s"
	}
}

type webSearchStages struct {
	mu        sync.Mutex
	callback  sync.Mutex
	remaining int
	observe   func(WebDocumentSearchStageEvent)
}

type webSearchStage struct {
	name   string
	parent *webSearchStage
	active atomic.Bool
}

// WithWebDocumentSearchStages installs bounded server-only diagnostic tracing.
// No HTTP input enables it and no event carries query, identity, SQL or error text.
// The callback is serialized within this observation, including concurrent branches.
func WithWebDocumentSearchStages(ctx context.Context, observe func(WebDocumentSearchStageEvent)) context.Context {
	if observe == nil {
		return ctx
	}
	return context.WithValue(ctx, webSearchStagesKey{}, &webSearchStages{
		remaining: webSearchStageEventBudget, observe: observe,
	})
}

func validWebSearchStage(stage string) bool {
	switch stage {
	case "rank_indexed", "rank_dimension", "rank_keyword", "rank_vector",
		"search", "preview", "preview_read", "target_wait", "embedding_prepare", "resolve", "rank",
		"rank_query", "rank_facts", "rank_document", "parsed_read",
		"body", "body_document", "body_presence", "engine_prepare", "keyword_retrieve", "vector_retrieve",
		"chunk_hydrate", "hit_dedupe", "final_validation", "hit_validation", "clocks", "clock_validation":
		return true
	default:
		return false
	}
}

func beginWebSearchStage(ctx context.Context, name string) (context.Context, func()) {
	observer, _ := ctx.Value(webSearchStagesKey{}).(*webSearchStages)
	if observer == nil || !validWebSearchStage(name) {
		return ctx, func() {}
	}
	observer.mu.Lock()
	if observer.remaining < 2 {
		observer.mu.Unlock()
		return ctx, func() {}
	}
	observer.remaining -= 2 // Reserve the end event even when other branches exhaust the budget.
	observer.mu.Unlock()
	parent, _ := ctx.Value(webSearchStageKey{}).(*webSearchStage)
	stage := &webSearchStage{name: name, parent: parent}
	stage.active.Store(true)
	emit := func(event WebDocumentSearchStageEvent) {
		observer.callback.Lock()
		defer observer.callback.Unlock()
		observer.observe(event)
	}
	started := time.Now()
	emit(WebDocumentSearchStageEvent{Stage: name, Phase: "begin", Budget: webSearchBudget(ctx)})
	var once sync.Once
	return context.WithValue(ctx, webSearchStageKey{}, stage), func() {
		once.Do(func() {
			stage.active.Store(false)
			emit(WebDocumentSearchStageEvent{
				Stage: name, Phase: "end", Duration: time.Since(started), Budget: webSearchBudget(ctx),
			})
		})
	}
}

// WebDocumentSearchStageLabels returns bounded active fixed labels for test SQL
// callbacks, innermost first without duplicates. Counting every label is inclusive;
// counting only the first is exclusive. Expired contexts carry no active stage.
func WebDocumentSearchStageLabels(ctx context.Context) []string {
	if observer, _ := ctx.Value(webSearchStagesKey{}).(*webSearchStages); observer == nil {
		return nil
	}
	stage, _ := ctx.Value(webSearchStageKey{}).(*webSearchStage)
	labels := make([]string, 0, 4)
	seen := map[string]bool{}
	for depth := 0; stage != nil && depth < 32; depth++ {
		if stage.active.Load() && validWebSearchStage(stage.name) && !seen[stage.name] {
			labels = append(labels, stage.name)
			seen[stage.name] = true
		}
		stage = stage.parent
	}
	return labels
}
