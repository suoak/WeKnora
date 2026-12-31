package synthesistiming

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/Tencent/WeKnora/internal/common"
)

// These limits bound diagnostic memory only. They never admit, cancel, retry
// or limit an agent/tool request. Overflow is counted rather than blocking it.
const ordinaryReportCapacity = 32

type ordinaryReportsKey struct{}

type ordinaryBatch struct {
	fields  []map[string]interface{}
	dropped uint64
}

// OrdinaryReports retains only detached scalar diagnostics until its owner has
// finished execution and persistence. It retains no context or source values.
type OrdinaryReports struct {
	mu      sync.Mutex
	batch   ordinaryBatch
	closed  bool
	publish func(ordinaryBatch)
}

// BeginOrdinaryReports creates an owner for one QA invocation. The owner must
// call SubmitOrdinaryReports after its existing persistence/teardown completes.
// Inheriting a previous invocation's collector never reuses that collector.
func BeginOrdinaryReports(ctx context.Context) (context.Context, *OrdinaryReports) {
	r := &OrdinaryReports{publish: submitOrdinaryBatch}
	return context.WithValue(ctx, ordinaryReportsKey{}, r), r
}

// DeferOrdinaryReports gives direct loop callers the original synchronous
// delivery, but only after all loop decisions and completion events. A QA-owned
// collector defers delivery further, until its caller has persisted the turn.
func DeferOrdinaryReports(ctx context.Context) (context.Context, func()) {
	if r, _ := ctx.Value(ordinaryReportsKey{}).(*OrdinaryReports); r != nil {
		return ctx, func() {}
	}
	r := &OrdinaryReports{}
	return context.WithValue(ctx, ordinaryReportsKey{}, r), func() { logOrdinaryBatch(r.take()) }
}

// DeferAsyncOrdinaryReports isolates the public engine's complete call from log
// sinks. A QA-owned collector keeps ownership through its later persistence.
func DeferAsyncOrdinaryReports(ctx context.Context) (context.Context, func()) {
	if r, _ := ctx.Value(ordinaryReportsKey{}).(*OrdinaryReports); r != nil {
		return ctx, func() {}
	}
	ctx, reports := BeginOrdinaryReports(ctx)
	return ctx, reports.SubmitOrdinaryReports
}

// RecordOrdinaryReport copies fixed fields without logging or external I/O.
// Only scalar types used by our server snapshots are retained. Unsupported
// values, such as an error, context, slice or object, are never kept.
func RecordOrdinaryReport(ctx context.Context, fields map[string]interface{}) {
	r, _ := ctx.Value(ordinaryReportsKey{}).(*OrdinaryReports)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	if len(r.batch.fields) == ordinaryReportCapacity {
		r.batch.dropped++
		return
	}
	detached := make(map[string]interface{}, len(fields))
	for key, value := range fields {
		switch value.(type) {
		case bool, int, int64, uint64, string:
			detached[key] = value
		}
	}
	r.batch.fields = append(r.batch.fields, detached)
}

func (r *OrdinaryReports) take() ordinaryBatch {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return ordinaryBatch{}
	}
	r.closed = true
	batch := r.batch
	r.batch = ordinaryBatch{}
	return batch
}

// SubmitOrdinaryReports releases retained data once, without waiting for a log
// sink. No request goroutine or context is retained by the process dispatcher.
func (r *OrdinaryReports) SubmitOrdinaryReports() {
	if r == nil {
		return
	}
	batch := r.take()
	if len(batch.fields) != 0 || batch.dropped != 0 {
		r.publish(batch)
	}
}

type ordinaryDispatcher struct {
	queue   chan ordinaryBatch
	dropped atomic.Uint64
	log     func(ordinaryBatch)
}

func (d *ordinaryDispatcher) submit(batch ordinaryBatch) {
	select {
	case d.queue <- batch:
	default:
		d.dropped.Add(uint64(len(batch.fields)) + batch.dropped)
	}
}

func (d *ordinaryDispatcher) run() {
	for batch := range d.queue {
		batch.dropped += d.dropped.Swap(0)
		d.log(batch)
	}
}

// One process-lifetime consumer, created outside request/synctest scopes. A
// blocked sink can occupy this one worker and a fixed queue, never one worker
// per request. Tests construct a private dispatcher and close/reclaim it.
var ordinaryLogDispatcher = func() *ordinaryDispatcher {
	d := &ordinaryDispatcher{queue: make(chan ordinaryBatch, ordinaryReportCapacity), log: logOrdinaryBatch}
	go d.run()
	return d
}()

func submitOrdinaryBatch(batch ordinaryBatch) { ordinaryLogDispatcher.submit(batch) }

func logOrdinaryBatch(batch ordinaryBatch) {
	for _, fields := range batch.fields {
		common.PipelineInfo(context.Background(), "Agent", "ordinary_window_timing", fields)
	}
	if batch.dropped != 0 {
		common.PipelineWarn(context.Background(), "Agent", "ordinary_window_timing_dropped",
			map[string]interface{}{"dropped_reports": batch.dropped})
	}
}
