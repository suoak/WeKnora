package stream

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

func pendingLifecycleStores(t *testing.T, backend string) (interfaces.StreamManager, interfaces.StreamManager) {
	t.Helper()
	if backend == "memory" {
		m := NewMemoryStreamManager()
		return m, m
	}
	a, mini := newTestRedisStreamManager(t, time.Hour)
	b, err := NewRedisStreamManager(mini.Addr(), "", "", 0, a.prefix, a.ttl)
	require.NoError(t, err)
	require.NotSame(t, a.client, b.client)
	t.Cleanup(func() { _ = b.Close() })
	return a, b
}

func TestPendingInputLifecycleSeparateCallersStopAndUnknownStart(t *testing.T) {
	for _, backend := range []string{"memory", "redis"} {
		for _, mode := range []string{
			"stop_before_start", "start_then_stop_source", "start_then_stop_target", "scope_drift",
		} {
			t.Run(backend+"/"+mode, func(t *testing.T) {
				a, b := pendingLifecycleStores(t, backend)
				// These roots are independent; B cannot cancel A's context.
				ctxA, cancelA := context.WithCancel(context.Background())
				ctxB, cancelB := context.WithCancel(context.Background())
				defer cancelA()
				defer cancelB()
				key := interfaces.PendingInputKey{
					TenantID: 1, OwnerID: "owner", SessionID: "s",
					SourceMessage: "m", SourceRun: "r", EventID: "first",
				}
				require.NoError(t, a.SetLiveRun(ctxA, "s", "m", "r"))
				require.NoError(t, a.AppendSteerEvents(ctxA, "s", "m", []interfaces.StreamEvent{
					{ID: "first", Type: types.ResponseTypeSteer, Content: "first task", Data: map[string]interface{}{
						"delivery": "inject", "knowledge_scope": map[string]interface{}{
							"mode": "selected", "tenant_ids": []uint64{2}, "knowledge_base_ids": []string{"kb"},
						},
					}},
					{
						ID: "second", Type: types.ResponseTypeSteer, Content: "next task",
						Data: map[string]interface{}{"delivery": "after"},
					},
				}))
				readerA := a.(strictSteerReader)
				readerB := b.(strictSteerReader)
				gateA := a.(interfaces.PendingInputLifecycle)
				gateB := b.(interfaces.PendingInputLifecycle)
				snapshot, err := readerA.ReadSteerEventsStrict(ctxA, "s", "m")
				require.NoError(t, err)
				prepared, err := gateA.PreparePendingInput(ctxA, key, "unique-owner", snapshot, snapshot)
				require.NoError(t, err)
				require.True(t, prepared)
				before, err := readerB.ReadSteerEventsStrict(ctxB, "s", "m")
				require.NoError(t, err)
				require.Len(t, before, 2)
				for _, row := range before {
					require.NotEqual(t, true, row.Data["consumed"])
				}
				_, target, run := key.IDs()
				live, liveRun, err := b.GetLiveRun(ctxB, "s")
				require.NoError(t, err)
				require.Equal(t, "m", live, "preparation does not advertise an unstarted model")
				require.Equal(t, "r", liveRun)
				stop := interfaces.StreamEvent{
					ID: "stop", Type: types.ResponseType("stop"), Done: true, Timestamp: time.Now(),
				}
				if mode == "stop_before_start" {
					state, handled, err := gateB.StopPendingInput(ctxB, key, stop)
					require.NoError(t, err)
					require.True(t, handled)
					require.Equal(t, "stopped", state.Phase)
					won, err := gateA.StartPendingInput(ctxA, key, "unique-owner")
					require.NoError(t, err)
					require.False(t, won, "healthy independent caller cannot bypass the committed stop")
					require.NoError(t, ctxA.Err())
					state, err = gateA.LookupPendingInput(ctxA, "s")
					require.NoError(t, err)
					require.False(t, state.Issued, "zero issuance, independently of local cancellation")
					return
				}
				if mode == "scope_drift" {
					ok, err := b.UpdateSteerEventData(ctxB, "s", "m", "first", map[string]interface{}{
						"knowledge_scope": map[string]interface{}{
							"mode": "selected", "knowledge_base_ids": []string{"other"},
						},
					})
					require.NoError(t, err)
					require.True(t, ok)
					won, err := gateA.StartPendingInput(ctxA, key, "unique-owner")
					require.Error(t, err)
					require.False(t, won)
					return
				}
				won, err := gateA.StartPendingInput(ctxA, key, "unique-owner")
				require.NoError(t, err)
				require.True(t, won)
				// Drop the acknowledgement at the caller boundary, then construct
				// a fresh Redis client with no invocation-local state to reconcile.
				rebuilt := gateB
				if original, ok := a.(*RedisStreamManager); ok {
					client, err := NewRedisStreamManager(original.client.Options().Addr, "", "", 0,
						original.prefix, original.ttl)
					require.NoError(t, err)
					t.Cleanup(func() { _ = client.Close() })
					rebuilt = client
				}
				again, err := rebuilt.StartPendingInput(ctxB, key, "unique-owner")
				require.NoError(t, err)
				require.False(t, again)
				again, err = rebuilt.PreparePendingInput(ctxB, key, "new-invocation", snapshot, snapshot)
				require.NoError(t, err)
				require.False(t, again)
				state, err := rebuilt.LookupPendingInput(ctxB, "s")
				require.NoError(t, err)
				require.Equal(t, key, state.Key)
				require.True(t, state.Issued)
				retained, err := readerB.ReadSteerEventsStrict(ctxB, "s", "m")
				require.NoError(t, err)
				require.Len(t, retained, 2)
				require.NotEqual(t, true, retained[0].Data["consumed"], "an unknown first task remains visible")
				moved, err := readerB.ReadSteerEventsStrict(ctxB, "s", target)
				require.NoError(t, err)
				require.Len(t, moved, 1)
				require.Equal(t, "second", moved[0].ID, "the first task is not injected a second time")
				stopKey := key
				if mode == "start_then_stop_target" {
					stopKey.SourceMessage, stopKey.SourceRun = target, run
				}
				state, handled, err := gateB.StopPendingInput(ctxB, stopKey, stop)
				require.NoError(t, err)
				require.True(t, handled)
				require.Equal(t, "stopped", state.Phase)
				frames, _, err := a.GetEvents(ctxA, "s", target, 0)
				require.NoError(t, err)
				require.NotEmpty(t, frames)
				require.Equal(t, types.ResponseType("stop"), frames[len(frames)-1].Type)
				require.NoError(t, ctxA.Err(), "distributed stop delivery does not rely on sharing A's cancel chain")
			})
		}
	}
}

func TestPendingInputLifecycleConcurrentStartupAndRetainedFailure(t *testing.T) {
	for _, backend := range []string{"memory", "redis"} {
		t.Run(backend, func(t *testing.T) {
			a, b := pendingLifecycleStores(t, backend)
			ctx := t.Context()
			key := interfaces.PendingInputKey{
				TenantID: 1, OwnerID: "owner", SessionID: "s",
				SourceMessage: "source", SourceRun: "original", EventID: "first",
			}
			require.NoError(t, a.SetLiveRun(ctx, "s", "source", "original"))
			require.NoError(t, a.AppendSteerEvents(ctx, "s", "source", []interfaces.StreamEvent{{
				ID: "first", Type: types.ResponseTypeSteer, Content: "new task",
				Data: map[string]interface{}{"delivery": "inject"},
			}}))
			snapshot, err := a.(strictSteerReader).ReadSteerEventsStrict(ctx, "s", "source")
			require.NoError(t, err)
			first, second := a.(interfaces.PendingInputLifecycle), b.(interfaces.PendingInputLifecycle)
			won, err := first.PreparePendingInput(ctx, key, "nonce", snapshot, snapshot)
			require.NoError(t, err)
			require.True(t, won)
			var winners atomic.Int64
			var group sync.WaitGroup
			start := make(chan struct{})
			results := make(chan error, 2)
			for _, caller := range []interfaces.PendingInputLifecycle{first, second} {
				group.Add(1)
				go func() {
					defer group.Done()
					<-start
					win, err := caller.StartPendingInput(ctx, key, "nonce")
					if win {
						winners.Add(1)
					}
					// A losing raw CAS may report uncertainty instead of false;
					// neither result can issue another QA call.
					if !win && errors.Is(err, errPendingHandoff) {
						err = nil
					}
					results <- err
				}()
			}
			close(start)
			group.Wait()
			for range 2 {
				require.NoError(t, <-results)
			}
			require.Equal(t, int64(1), winners.Load())
			require.NoError(t, second.FinishPendingInput(ctx, key, "nonce", false))
			state, err := first.LookupPendingInput(ctx, "s")
			require.NoError(t, err)
			require.Equal(t, "failed", state.Phase)
			require.True(t, state.Issued)
			won, err = first.StartPendingInput(ctx, key, "nonce")
			require.NoError(t, err)
			require.False(t, won)
			rows, err := a.(strictSteerReader).ReadSteerEventsStrict(ctx, "s", "source")
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.NotEqual(t, true, rows[0].Data["consumed"])
			_, target, _ := key.IDs()
			dropper := a.(interface {
				DropMessageStreams(context.Context, string, []string) error
			})
			require.NoError(t, dropper.DropMessageStreams(ctx, "s", []string{target}))
			state, err = second.LookupPendingInput(ctx, "s")
			require.NoError(t, err)
			require.Nil(t, state, "rewind removes the retained locator with its deleted destination")
		})
	}
}

func TestPendingInputFinishReleasesOnlyMatchingTerminalRun(t *testing.T) {
	for _, backend := range []string{"memory", "redis"} {
		for _, mode := range []string{"complete", "stopped", "failed_unknown", "rebound_request", "rebound_message"} {
			t.Run(backend+"/"+mode, func(t *testing.T) {
				a, b := pendingLifecycleStores(t, backend)
				ctx := t.Context()
				key := interfaces.PendingInputKey{
					TenantID: 1, OwnerID: "owner", SessionID: "s",
					SourceMessage: "m", SourceRun: "r", EventID: "first",
				}
				require.NoError(t, a.SetLiveRun(ctx, "s", "m", "r"))
				require.NoError(t, a.AppendSteerEvents(ctx, "s", "m", []interfaces.StreamEvent{{
					ID: "first", Type: types.ResponseTypeSteer, Content: "only task",
					Data: map[string]interface{}{"delivery": "inject"},
				}}))
				rows, err := a.(strictSteerReader).ReadSteerEventsStrict(ctx, "s", "m")
				require.NoError(t, err)
				gate := a.(interfaces.PendingInputLifecycle)
				won, err := gate.PreparePendingInput(ctx, key, "nonce", rows, rows)
				require.NoError(t, err)
				require.True(t, won)
				won, err = gate.StartPendingInput(ctx, key, "nonce")
				require.NoError(t, err)
				require.True(t, won)
				_, target, run := key.IDs()
				switch mode {
				case "stopped":
					peer := b.(interfaces.PendingInputLifecycle)
					_, handled, err := peer.StopPendingInput(ctx, key, interfaces.StreamEvent{
						ID: "stop", Type: types.ResponseType("stop"), Done: true,
					})
					require.NoError(t, err)
					require.True(t, handled)
					confirmPendingStop(t, b, key, "nonce")
				case "rebound_request":
					require.NoError(t, b.ClaimLiveRun(ctx, "s", target, "new-run"))
				case "rebound_message":
					require.NoError(t, b.ClaimLiveRun(ctx, "s", "new-message", "new-run"))
				}
				success := mode != "stopped" && mode != "failed_unknown"
				require.NoError(t, gate.FinishPendingInput(ctx, key, "nonce", success))
				live, liveRun, err := b.GetLiveRun(ctx, "s")
				require.NoError(t, err)
				switch mode {
				case "failed_unknown":
					require.Equal(t, target, live)
					require.Equal(t, run, liveRun)
				case "rebound_request":
					require.Equal(t, target, live)
					require.Equal(t, "new-run", liveRun)
				case "rebound_message":
					require.Equal(t, "new-message", live)
					require.Equal(t, "new-run", liveRun)
				default:
					require.Empty(t, live)
					require.Empty(t, liveRun)
				}
			})
		}
	}
}
