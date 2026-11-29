//go:build portal_parallelism_operator

package service

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
)

type portalParallelismKey struct{}

type portalParallelismOption struct {
	limit    int
	observer *PortalParallelismObserver
}

var errPortalParallelismOption = errors.New("invalid trusted operator parallelism option")

// PortalBatchParallelismCompiledBase requires both exact source overlays at
// compile time. Omitting either cannot silently produce a misleading operator.
func PortalBatchParallelismCompiledBase() string {
	if portalParallelismCapOverlayBase != portalParallelismWorkerOverlayBase {
		return ""
	}
	return portalParallelismCapOverlayBase
}

// WithPortalBatchParallelism selects only the independent operator batch cap.
// It grants no authority, changes no budget, and has no public/env/header parser.
// Default production builds exclude this helper and both overlay call sites.
func WithPortalBatchParallelism(
	ctx context.Context,
	limit int,
	observer *PortalParallelismObserver,
) (context.Context, error) {
	if ctx == nil || observer == nil || (limit != 4 && limit != 8) {
		return ctx, errPortalParallelismOption
	}
	return context.WithValue(ctx, portalParallelismKey{}, portalParallelismOption{limit, observer}), nil
}

// PortalParallelismObserver measures whole admitted batch workers, not SQL or
// connections. Both cap4 and cap8 must attach the identical observer.
type PortalParallelismObserver struct {
	limit      atomic.Int64
	started    atomic.Uint64
	finished   atomic.Uint64
	active     atomic.Int64
	maximum    atomic.Int64
	violations atomic.Uint64
}

// PortalParallelismObservation is numeric-only and contains no object identity.
type PortalParallelismObservation struct {
	EffectiveWorkerLimit int64  `json:"effective_worker_limit"`
	WorkersStarted       uint64 `json:"workers_started"`
	WorkersFinished      uint64 `json:"workers_finished"`
	ActiveWorkers        int64  `json:"active_batch_workers"`
	MaxActiveWorkers     int64  `json:"max_active_batch_workers"`
	LimitViolations      uint64 `json:"worker_limit_violations"`
}

// NewPortalParallelismObserver creates an independent per-request observer.
func NewPortalParallelismObserver() *PortalParallelismObserver { return &PortalParallelismObserver{} }

// Snapshot reads counters; caller must join/drain before asserting final zeros.
func (o *PortalParallelismObserver) Snapshot() PortalParallelismObservation {
	if o == nil {
		return PortalParallelismObservation{}
	}
	return PortalParallelismObservation{
		EffectiveWorkerLimit: o.limit.Load(), WorkersStarted: o.started.Load(),
		WorkersFinished: o.finished.Load(), ActiveWorkers: o.active.Load(),
		MaxActiveWorkers: o.maximum.Load(), LimitViolations: o.violations.Load(),
	}
}

// Only called from the tagged overlay's already-selected normal batch branch.
func portalParallelismLimit(ctx context.Context) (int, bool) {
	option, ok := ctx.Value(portalParallelismKey{}).(portalParallelismOption)
	if !ok {
		return 0, false
	}
	option.observer.limit.Store(int64(option.limit))
	return option.limit, true
}

func portalParallelismWorker(ctx context.Context) func() {
	option, ok := ctx.Value(portalParallelismKey{}).(portalParallelismOption)
	if !ok {
		return func() {}
	}
	o := option.observer
	o.started.Add(1)
	active := o.active.Add(1)
	if active > int64(option.limit) {
		o.violations.Add(1)
	}
	for old := o.maximum.Load(); active > old; old = o.maximum.Load() {
		if o.maximum.CompareAndSwap(old, active) {
			break
		}
	}
	var once sync.Once
	return func() { once.Do(func() { o.active.Add(-1); o.finished.Add(1) }) }
}
