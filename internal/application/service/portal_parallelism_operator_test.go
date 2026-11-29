//go:build portal_parallelism_operator

package service

import (
	"context"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
)

func parallelismBatchContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, portalBatchEnginesKey{}, map[string]access.DocumentRetriever{"synthetic": nil})
}

func TestPortalParallelismDefaultAndPublicInputsCannotEnable(t *testing.T) {
	request := httptest.NewRequest("POST", "/api/v1/mcp/personal?Parallelism=8",
		strings.NewReader(`{"Parallelism":8,"parallelism":8}`))
	request.Header.Set("X-Parallelism", "8")
	request.Header.Set("Parallelism", "8")
	t.Setenv("PORTAL_PARALLELISM", "8")
	t.Setenv("Parallelism", "8")
	ctx := request.Context()
	require.Equal(t, 4, portalBatchConcurrency(parallelismBatchContext(ctx)))
	require.Equal(t, 8, portalBatchConcurrency(ctx), "original no-batch fallback remains8")
	for _, limit := range []int{0, 1, 3, 5, 9, 32, -1} {
		updated, err := WithPortalBatchParallelism(ctx, limit, NewPortalParallelismObserver())
		require.Error(t, err)
		require.Equal(t, ctx, updated)
	}
	_, err := WithPortalBatchParallelism(ctx, 8, nil)
	require.Error(t, err)
	_, err = WithPortalBatchParallelism(nil, 8, NewPortalParallelismObserver())
	require.Error(t, err)
}

func TestPortalParallelismTrustedNormalBatchOnly(t *testing.T) {
	for _, limit := range []int{4, 8} {
		observer := NewPortalParallelismObserver()
		ctx, err := WithPortalBatchParallelism(context.Background(), limit, observer)
		require.NoError(t, err)
		require.Equal(t, 8, portalBatchConcurrency(ctx), "do not override the independent no-batch branch")
		require.Zero(t, observer.Snapshot().EffectiveWorkerLimit)
		require.Equal(t, limit, portalBatchConcurrency(parallelismBatchContext(ctx)))
		require.EqualValues(t, limit, observer.Snapshot().EffectiveWorkerLimit)
	}
}

func TestPortalParallelismWorkersObserveExactCapCancelAndDrain(t *testing.T) {
	for _, limit := range []int{4, 8} {
		t.Run(strconv.Itoa(limit), func(t *testing.T) {
			observer := NewPortalParallelismObserver()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ctx, err := WithPortalBatchParallelism(parallelismBatchContext(ctx), limit, observer)
			require.NoError(t, err)
			group, run := errgroup.WithContext(ctx)
			group.SetLimit(portalBatchConcurrency(ctx))
			entered := make(chan struct{}, limit)
			var submitted sync.WaitGroup
			submitted.Add(1)
			go func() {
				defer submitted.Done()
				for range 2 * limit {
					group.Go(func() error {
						done := portalParallelismWorker(ctx)
						defer done()
						select {
						case entered <- struct{}{}:
						default:
						}
						<-run.Done()
						return run.Err()
					})
				}
			}()
			for range limit {
				select {
				case <-entered:
				case <-time.After(time.Second):
					t.Fatal("synthetic workers did not reach the selected cap")
				}
			}
			before := observer.Snapshot()
			require.EqualValues(t, limit, before.ActiveWorkers)
			require.EqualValues(t, limit, before.MaxActiveWorkers)
			cancel()
			submitted.Wait()
			require.ErrorIs(t, group.Wait(), context.Canceled)
			after := observer.Snapshot()
			require.Zero(t, after.ActiveWorkers)
			require.Zero(t, after.LimitViolations)
			require.EqualValues(t, 2*limit, after.WorkersStarted)
			require.Equal(t, after.WorkersStarted, after.WorkersFinished)
			require.EqualValues(t, limit, after.MaxActiveWorkers)
		})
	}
}

func TestPortalParallelismStopIsIdempotent(t *testing.T) {
	observer := NewPortalParallelismObserver()
	ctx, err := WithPortalBatchParallelism(parallelismBatchContext(context.Background()), 4, observer)
	require.NoError(t, err)
	_ = portalBatchConcurrency(ctx)
	stop := portalParallelismWorker(ctx)
	stop()
	stop()
	require.EqualValues(t, 1, observer.Snapshot().WorkersFinished)
	require.Zero(t, observer.Snapshot().ActiveWorkers)
}
