package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	phaseTestKB     = "913b0c7f-de48-4e8c-a198-5276c21d79e5"
	phaseTestSource = "a3b7dc2a-e970-5267-9602-ed8633005c69"
)

type phaseTestContextKey int

type phaseRecorder struct{ events chan wikiPhaseEvent }

func (r *phaseRecorder) take(t *testing.T, n int) []wikiPhaseEvent {
	t.Helper()
	out := make([]wikiPhaseEvent, 0, n)
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for len(out) < n {
		select {
		case e := <-r.events:
			out = append(out, e)
		case <-timer.C:
			t.Fatalf("only %d/%d diagnostic events delivered", len(out), n)
		}
	}
	return out
}

func phaseTestContext(t *testing.T) (context.Context, *wikiPhaseObservation, *phaseRecorder) {
	t.Helper()
	t.Setenv("KNOWHUB_WIKI_PROGRESS_DIAGNOSTICS", "1")
	t.Setenv("KNOWHUB_WIKI_DIAGNOSTIC_KBS", phaseTestKB)
	ctx := withWikiPhaseDiagnostics(
		context.Background(),
		10009,
		phaseTestKB,
		phaseTestSource,
		"wiki:finalize",
		"task",
	)
	p := ctx.Value(wikiPhaseKey{}).(*wikiPhaseObservation)
	r := &phaseRecorder{events: make(chan wikiPhaseEvent, 2048)}
	p.sink = newWikiPhaseSink(2048, func(e wikiPhaseEvent) error { r.events <- e; return nil })
	t.Cleanup(func() {
		close(p.sink.stop)
		select {
		case <-p.sink.stopped:
		case <-time.After(2 * time.Second):
			t.Error("diagnostic consumer did not stop")
		}
	})
	return ctx, p, r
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
	ctx, p, r := phaseTestContext(t)
	const canary = "SECRET-title-prompt-key-https://private/SQL"
	ctx = context.WithValue(ctx, phaseTestContextKey(0), canary)
	ctx = withWikiDiagnosticPage(ctx, canary)
	done := wikiBeginPhase(ctx, "source_proof", "")
	start := r.take(t, 1)[0]
	if start.Event != "start" || start.Started != nil {
		t.Fatal("start must not invent post-admission baseline")
	}
	done(errors.New(canary))
	done(nil)
	end := r.take(t, 1)[0]
	if end.Reason != "error" || end.Execution != p.execution || end.Started == nil {
		t.Fatal("terminal not idempotent")
	}
	b, _ := json.Marshal([]wikiPhaseEvent{start, end})
	if strings.Contains(string(b), canary) || start.PageHash == "" {
		t.Fatal("private material leaked")
	}
	before := p.reserved.Load()
	wikiBeginPhase(ctx, canary, canary)(nil)
	if p.reserved.Load() != before {
		t.Fatal("unbounded phase label")
	}
	wikiBeginPhase(ctx, "generation_lease_wait", "")(errWikiDiagnosticBusy)
	if r.take(t, 2)[1].Reason != "busy" {
		t.Fatal("busy cause lost")
	}
	wikiBeginPhase(ctx, "generation_read", "")(errWikiDiagnosticNotFound)
	if r.take(t, 2)[1].Reason != "not_found" {
		t.Fatal("expected absence mislabeled as failure")
	}
}

func TestWikiPhaseDiagnosticConcurrentCap(t *testing.T) {
	ctx, _, r := phaseTestContext(t)
	var wg sync.WaitGroup
	for i := 0; i < 600; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); done := wikiBeginPhase(ctx, "generation_read", ""); done(nil); done(nil) }()
	}
	wg.Wait()
	events := r.take(t, wikiPhaseEventCap+1)
	limit := 0
	starts := map[uint64]int{}
	ends := map[uint64]int{}
	for _, e := range events {
		switch e.Event {
		case "start":
			starts[e.Span]++
		case "end":
			ends[e.Span]++
		case "limit":
			limit++
			if e.Source != phaseTestSource {
				t.Fatal("limit lost exact source")
			}
		}
	}
	if limit != 1 || len(starts) != len(ends) {
		t.Fatal("limit marker or pairing lost")
	}
	for id, n := range starts {
		if n != 1 || ends[id] != 1 {
			t.Fatal("duplicate terminal")
		}
	}
}

func TestWikiPhaseDiagnosticBlockedSinkCancelAndRealTime(t *testing.T) {
	ctx, p, _ := phaseTestContext(t)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	blocked := make(chan struct{})
	release := make(chan struct{})
	out := make(chan wikiPhaseEvent, 8)
	var first atomic.Bool
	sink := newWikiPhaseSink(2, func(e wikiPhaseEvent) error {
		if first.CompareAndSwap(false, true) {
			close(blocked)
			<-release
		}
		out <- e
		return nil
	})
	original := p.sink
	p.sink = sink
	t.Cleanup(func() {
		p.sink = original
		close(sink.stop)
		select {
		case <-sink.stopped:
		case <-time.After(2 * time.Second):
			t.Error("blocked consumer did not stop")
		}
	})
	// Release even if a negative assertion fails, so the test cannot leak a worker.
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	done := wikiBeginPhase(ctx, "model_request", "")
	select {
	case <-blocked:
	case <-time.After(2 * time.Second):
		t.Fatal("sink did not block")
	}
	returned := make(chan struct{})
	go func() {
		cancel()
		done(context.Canceled)
		for i := 0; i < 100; i++ {
			wikiBeginPhase(ctx, "source_proof", "")(nil)
		}
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(2 * time.Second):
		t.Fatal("diagnostic backpressure blocked cancellation/return")
	}
	if sink.dropped.Load() == 0 || p.dropped.Load() == 0 {
		t.Fatal("saturation drops not counted")
	}
	time.Sleep(30 * time.Millisecond)
	released := time.Now()
	unblock()
	var end wikiPhaseEvent
	for i := 0; i < 3; i++ {
		select {
		case e := <-out:
			if e.Event == "end" && e.Span == 1 {
				end = e
			}
		case <-time.After(2 * time.Second):
			t.Fatal("queued evidence missing")
		}
	}
	if end.Started == nil || end.Reason != "canceled" ||
		!end.At.Before(released.Add(-20*time.Millisecond)) ||
		end.SinkDroppedTotal == 0 ||
		end.ExecutionDroppedTotal == 0 {
		t.Fatal("blocked sink polluted call timing or lost drop/cancel evidence")
	}
	if end.ElapsedMS != end.At.Sub(*end.Started).Milliseconds() {
		t.Fatal("duration uses publication or flush clock")
	}
}

func TestWikiPhaseDiagnosticPostAdmissionBaseline(t *testing.T) {
	ctx, p, r := phaseTestContext(t)
	var tick atomic.Int64
	p.now = func() time.Time { return time.Unix(tick.Add(1)*10, 0) }
	wikiBeginPhase(ctx, "generation_read", "")(nil)
	events := r.take(t, 2)
	if events[0].Entered.Unix() != 10 || events[0].Started != nil ||
		events[1].Started.Unix() != 20 ||
		events[1].At.Unix() != 30 ||
		events[1].ElapsedMS != 10000 {
		t.Fatal("start preparation was charged to measured call")
	}
}

func BenchmarkWikiPhaseDiagnosticTaskOff(b *testing.B) {
	b.Setenv("KNOWHUB_WIKI_PROGRESS_DIAGNOSTICS", "")
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		withWikiPhaseDiagnostics(ctx, 10009, phaseTestKB, "", "wiki:ingest", "task")
	}
}

func BenchmarkWikiPhaseDiagnosticBoundaryOff(b *testing.B) {
	ctx := context.Background()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		wikiBeginPhase(ctx, "generation_read", "")(nil)
	}
}

func phaseBenchmarkDeferred(ctx context.Context) (retErr error) {
	done := wikiBeginPhase(ctx, "generation_read", "")
	defer func() { done(retErr) }()
	return nil
}

func BenchmarkWikiPhaseDiagnosticBoundaryOffDeepDefer(b *testing.B) {
	ctx := context.Background()
	for i := 0; i < 12; i++ {
		ctx = context.WithValue(ctx, phaseTestContextKey(i), i)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = phaseBenchmarkDeferred(ctx)
	}
}

func BenchmarkWikiPhaseDiagnosticOnProducer(b *testing.B) {
	sink := newWikiPhaseSink(wikiPhaseQueueCap, func(e wikiPhaseEvent) error {
		buf, err := json.Marshal(e)
		if err != nil {
			return err
		}
		_, err = io.Discard.Write(buf)
		return err
	})
	defer func() { close(sink.stop); <-sink.stopped }()
	p := &wikiPhaseObservation{
		sink:      sink,
		now:       time.Now,
		execution: "benchmark",
		tenant:    10009,
		kb:        phaseTestKB,
		sourceSHA: "unknown",
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		p.reserved.Store(0)
		wikiBeginObservedPhase(p, "generation_read", "opaque-page")(nil)
	}
	b.StopTimer()
	b.ReportMetric(float64(sink.dropped.Load())/float64(2*b.N), "drops/event")
}

func BenchmarkWikiPhaseDiagnosticOnEncode(b *testing.B) {
	e := wikiPhaseEvent{
		Schema:    wikiPhaseSchemaVersion,
		Execution: "benchmark",
		Tenant:    10009,
		KB:        phaseTestKB,
		Phase:     "generation_read",
		Reason:    "returned",
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		buf, _ := json.Marshal(e)
		_, _ = io.Discard.Write(buf)
	}
}

func TestWikiPhaseDiagnosticWriterFailureIsCounted(t *testing.T) {
	out := make(chan wikiPhaseEvent, 2)
	var first atomic.Bool
	sink := newWikiPhaseSink(4, func(e wikiPhaseEvent) error {
		if first.CompareAndSwap(false, true) {
			return errors.New("SECRET sink failure")
		}
		out <- e
		return nil
	})
	defer func() { close(sink.stop); <-sink.stopped }()
	p := &wikiPhaseObservation{
		sink:      sink,
		now:       time.Now,
		execution: "test",
		tenant:    10009,
		kb:        phaseTestKB,
		sourceSHA: "unknown",
	}
	ctx := context.WithValue(context.Background(), wikiPhaseKey{}, p)
	wikiBeginPhase(ctx, "model_request", "")(nil)
	select {
	case e := <-out:
		if e.SinkWriteErrorsTotal != 1 || e.ExecutionDroppedTotal != 1 {
			t.Fatal("sink write loss hidden")
		}
		b, _ := json.Marshal(e)
		if strings.Contains(string(b), "SECRET") {
			t.Fatal("sink raw error leaked")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("consumer did not recover after failure")
	}
}

func TestWikiPhaseDiagnosticConcurrentEndIsNonblocking(t *testing.T) {
	ctx, p, r := phaseTestContext(t)
	done := wikiBeginPhase(ctx, "model_request", "")
	var wg sync.WaitGroup
	for i := 0; i < 128; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); done(context.Canceled) }()
	}
	wg.Wait()
	if !p.sink.tryEmit(wikiPhaseEvent{Event: "test_barrier"}) {
		t.Fatal("test barrier not admitted")
	}
	events := r.take(t, 3)
	if events[0].Event != "start" || events[1].Event != "end" ||
		events[2].Event != "test_barrier" ||
		p.reserved.Load() != 2 ||
		events[1].Reason != "canceled" {
		t.Fatal("concurrent end duplicated or stalled")
	}
	if wikiPhaseTimingScope(
		"commit_proof_cas",
	) != "inclusive_service_call_not_commit_attestation" ||
		wikiPhaseTimingScope(
			"finalize_settle",
		) != "inclusive_boundary_may_include_deferred_cleanup" {
		t.Fatal("inclusive timing scope became a commit/cleanup attestation")
	}
}
