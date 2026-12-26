package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

const phaseTestKB = "913b0c7f-de48-4e8c-a198-5276c21d79e5"

func phaseTestContext(t *testing.T) (context.Context, *wikiPhaseObservation, *[]wikiPhaseEvent) {
	t.Helper()
	t.Setenv("KNOWHUB_WIKI_PROGRESS_DIAGNOSTICS", "1")
	t.Setenv("KNOWHUB_WIKI_DIAGNOSTIC_KBS", phaseTestKB)
	ctx := withWikiPhaseDiagnostics(context.Background(), 10009, phaseTestKB, "", "wiki:finalize", "task")
	p := ctx.Value(wikiPhaseKey{}).(*wikiPhaseObservation)
	events := []wikiPhaseEvent{}
	p.emit = func(e wikiPhaseEvent) { events = append(events, e) }
	return ctx, p, &events
}
func TestWikiPhaseDiagnosticOffAndParentLifetime(t *testing.T) {
	t.Setenv("KNOWHUB_WIKI_PROGRESS_DIAGNOSTICS", "")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if withWikiPhaseDiagnostics(ctx, 1, phaseTestKB, "", "wiki:ingest", "task") != ctx {
		t.Fatal("off changed context")
	}
	t.Setenv("KNOWHUB_WIKI_PROGRESS_DIAGNOSTICS", "1")
	t.Setenv("KNOWHUB_WIKI_DIAGNOSTIC_KBS", phaseTestKB)
	child := withWikiPhaseDiagnostics(ctx, 1, phaseTestKB, "", "wiki:ingest", "task")
	a, _ := ctx.Deadline()
	b, _ := child.Deadline()
	if a != b {
		t.Fatal("deadline changed")
	}
	cancel()
	if child.Err() != context.Canceled {
		t.Fatal("parent cancellation detached")
	}
	t.Setenv("KNOWHUB_WIKI_DIAGNOSTIC_KBS", "")
	if withWikiPhaseDiagnostics(ctx, 1, phaseTestKB, "", "wiki:ingest", "task") != ctx {
		t.Fatal("missing exact filter enabled logs")
	}
}
func TestWikiPhaseDiagnosticRedactionAndTerminal(t *testing.T) {
	ctx, p, events := phaseTestContext(t)
	const canary = "SECRET-title-prompt-key-https://private/SQL"
	ctx = context.WithValue(ctx, "prompt", canary)
	ctx = withWikiDiagnosticPage(ctx, canary)
	done := wikiBeginPhase(ctx, "source_proof", "")
	if len(*events) != 1 || (*events)[0].Event != "start" {
		t.Fatal("hung boundary has no start")
	}
	done(errors.New(canary))
	done(nil)
	if len(*events) != 2 || (*events)[1].Reason != "error" || (*events)[0].Execution != p.execution {
		t.Fatal("terminal not idempotent")
	}
	b, _ := json.Marshal(events)
	if strings.Contains(string(b), canary) || (*events)[0].PageHash == "" {
		t.Fatal("private material leaked")
	}
	wikiBeginPhase(ctx, canary, canary)(nil)
	if len(*events) != 2 {
		t.Fatal("unbounded phase label")
	}
	wikiBeginPhase(ctx, "generation_lease_wait", "")(wikiDiagnosticBusy)
	if (*events)[3].Reason != "busy" {
		t.Fatal("busy cause lost")
	}
	wikiBeginPhase(ctx, "model_request", "")(context.Canceled)
	if (*events)[5].Reason != "canceled" {
		t.Fatal("cancel cause lost")
	}
}
func TestWikiPhaseDiagnosticConcurrentCap(t *testing.T) {
	ctx, _, events := phaseTestContext(t)
	var wg sync.WaitGroup
	for i := 0; i < 600; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); done := wikiBeginPhase(ctx, "generation_read", ""); done(nil); done(nil) }()
	}
	wg.Wait()
	if len(*events) != wikiPhaseEventCap+1 {
		t.Fatalf("event cap/limit marker mismatch: %d", len(*events))
	}
	limit := 0
	starts := map[int]int{}
	ends := map[int]int{}
	for _, e := range *events {
		switch e.Event {
		case "start":
			starts[e.Span]++
		case "end":
			ends[e.Span]++
		case "limit":
			limit++
		}
	}
	if limit != 1 || len(starts) != len(ends) {
		t.Fatal("limit marker or terminal pairing lost")
	}
	for id, n := range starts {
		if n != 1 || ends[id] != 1 {
			t.Fatal("duplicate terminal")
		}
	}
}

func BenchmarkWikiPhaseDiagnosticOff(b *testing.B) {
	b.Setenv("KNOWHUB_WIKI_PROGRESS_DIAGNOSTICS", "")
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ctx = withWikiPhaseDiagnostics(ctx, 10009, phaseTestKB, "", "wiki:ingest", "task")
		wikiBeginPhase(ctx, "generation_read", "")(nil)
	}
}
