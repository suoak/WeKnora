package stream

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestPendingInputRetainedSourceExitPrecedesStop(t *testing.T) {
	for _, backend := range []string{"memory", "redis"} {
		for _, first := range []string{"exit", "stop"} {
			t.Run(backend+"/"+first, func(t *testing.T) {
				a, b := pendingLifecycleStores(t, backend)
				ctx := t.Context()
				key := interfaces.PendingInputKey{
					TenantID: 1, OwnerID: "owner", SessionID: "s", SourceMessage: "m", SourceRun: "r",
				}
				require.NoError(t, a.SetLiveRun(ctx, "s", "m", "r"))
				require.NoError(t, a.AppendSteerEvents(ctx, "s", "m", []interfaces.StreamEvent{{
					ID: "first", Type: types.ResponseTypeSteer, Content: "retained task",
					Data: map[string]interface{}{"delivery": "after"},
				}}))
				exiter, supported := a.(interface {
					RetainPendingInputSourceExit(context.Context, interfaces.PendingInputKey) error
				})
				require.True(t, supported)
				gate := b.(interfaces.PendingInputLifecycle)
				stop := func() {
					state, handled, err := gate.StopPendingInput(ctx, key, interfaces.StreamEvent{
						ID: "stop", Type: types.ResponseType("stop"), Done: true,
					})
					require.NoError(t, err)
					require.True(t, handled)
					require.NotNil(t, state)
					confirmPendingStop(t, b, key, "")
				}
				if first == "exit" {
					require.NoError(t, exiter.RetainPendingInputSourceExit(ctx, key))
					state, err := gate.LookupPendingInput(ctx, "s")
					require.NoError(t, err)
					require.NotNil(t, state)
					require.Equal(t, key, state.Key)
					require.True(t, receiptExitRecorded(t, b, state))
					stop()
				} else {
					stop()
					live, run, err := b.GetLiveRun(ctx, "s")
					require.NoError(t, err)
					require.Equal(t, "m", live)
					require.Equal(t, "r", run)
					require.NoError(t, exiter.RetainPendingInputSourceExit(ctx, key))
				}
				live, run, err := a.GetLiveRun(ctx, "s")
				require.NoError(t, err)
				require.Empty(t, live)
				require.Empty(t, run)
				require.NoError(t, a.SetLiveRun(ctx, "s", "m", "new-run"))
				require.NoError(t, exiter.RetainPendingInputSourceExit(ctx, key))
				confirmPendingStop(t, b, key, "")
				live, run, err = b.GetLiveRun(ctx, "s")
				require.NoError(t, err)
				require.Equal(t, "m", live)
				require.Equal(t, "new-run", run)
			})
		}
	}
}

func TestPendingInputChainStopKeepsCompletedSourceFrames(t *testing.T) {
	for _, backend := range []string{"memory", "redis"} {
		for _, endpoint := range []string{"source", "target"} {
			t.Run(backend+"/"+endpoint, func(t *testing.T) {
				a, b, first := exitStopStream(t, backend)
				ctx := t.Context()
				_, source, sourceRun := first.IDs()
				require.NoError(t, a.AppendEvent(ctx, "s", source, interfaces.StreamEvent{
					ID: "successful", Type: types.ResponseTypeAnswer, Content: "successful A", Done: true,
				}))
				require.NoError(t, a.AppendSteerEvents(ctx, "s", source, []interfaces.StreamEvent{{
					ID: "next", Type: types.ResponseTypeSteer, Content: "task B",
					Data: map[string]interface{}{"delivery": "after"},
				}}))
				require.NoError(t, a.(interfaces.PendingInputLifecycle).FinishPendingInput(
					ctx, first, "owner-nonce", true))
				key := first
				key.SourceMessage, key.SourceRun, key.EventID = source, sourceRun, "next"
				rows, err := a.(strictSteerReader).ReadSteerEventsStrict(ctx, "s", source)
				require.NoError(t, err)
				gate := b.(interfaces.PendingInputLifecycle)
				won, err := gate.PreparePendingInput(ctx, key, "second-nonce", rows, rows)
				require.NoError(t, err)
				require.True(t, won)
				won, err = gate.StartPendingInput(ctx, key, "second-nonce")
				require.NoError(t, err)
				require.True(t, won)
				before, _, err := a.GetEvents(ctx, "s", source, 0)
				require.NoError(t, err)
				stopKey := key
				_, target, run := key.IDs()
				if endpoint == "target" {
					stopKey.SourceMessage, stopKey.SourceRun = target, run
				}
				_, handled, err := gate.StopPendingInput(ctx, stopKey, interfaces.StreamEvent{
					ID: "stop", Type: types.ResponseType("stop"), Done: true,
				})
				require.NoError(t, err)
				require.True(t, handled)
				after, _, err := a.GetEvents(ctx, "s", source, 0)
				require.NoError(t, err)
				require.Equal(t, before, after, "a retained successful source is not cancelled by the next task")
				frames, _, err := a.GetEvents(ctx, "s", target, 0)
				require.NoError(t, err)
				require.Len(t, frames, 1)
				require.Equal(t, types.ResponseType("stop"), frames[0].Type)
			})
		}
	}
}

type retainedExitReadHook struct{ exitStopReadHook }

func (h *retainedExitReadHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		err := next(ctx, cmd)
		args := cmd.Args()
		if (err == nil || err == redis.Nil) && cmd.Name() == "get" && len(args) > 1 && args[1] == h.key &&
			h.armed.CompareAndSwap(true, false) {
			h.hits.Add(1)
			h.observed = h.after()
		}
		return err
	}
}

func TestPendingInputRedisRetainedExitMergesReadToStopRace(t *testing.T) {
	for _, order := range []string{"exit_read_then_stop", "stop_read_then_exit"} {
		t.Run(order, func(t *testing.T) {
			left, right := pendingLifecycleStores(t, "redis")
			a, b := left.(*RedisStreamManager), right.(*RedisStreamManager)
			ctx := t.Context()
			key := interfaces.PendingInputKey{
				TenantID: 9007199254741027, OwnerID: "owner", SessionID: "s", SourceMessage: "m", SourceRun: "r",
			}
			require.NoError(t, a.SetLiveRun(ctx, "s", "m", "r"))
			require.NoError(t, a.AppendSteerEvents(ctx, "s", "m", []interfaces.StreamEvent{{
				ID: "first", Type: types.ResponseTypeSteer, Content: "pending task",
				Data: map[string]interface{}{"delivery": "after"},
			}}))
			exiter, supported := any(a).(interface {
				RetainPendingInputSourceExit(context.Context, interfaces.PendingInputKey) error
			})
			require.True(t, supported)
			exit := func() error { return exiter.RetainPendingInputSourceExit(ctx, key) }
			stop := func() error {
				_, handled, err := b.StopPendingInput(ctx, key, interfaces.StreamEvent{
					ID: "stop", Type: types.ResponseType("stop"), Done: true,
				})
				if err == nil && !handled {
					return errPendingHandoff
				}
				return err
			}
			hook := &retainedExitReadHook{exitStopReadHook: exitStopReadHook{key: a.pendingStateKey("s")}}
			if order == "exit_read_then_stop" {
				hook.after = stop
				a.client.AddHook(hook)
				hook.armed.Store(true)
				require.NoError(t, exit())
			} else {
				hook.after = exit
				b.client.AddHook(hook)
				hook.armed.Store(true)
				require.NoError(t, stop())
			}
			require.EqualValues(t, 1, hook.hits.Load())
			require.NoError(t, hook.observed)
			confirmPendingStop(t, b, key, "")
			state, err := b.LookupPendingInput(ctx, "s")
			require.NoError(t, err)
			require.NotNil(t, state)
			require.Equal(t, key, state.Key)
			require.True(t, receiptExitRecorded(t, b, state))
			live, run, err := a.GetLiveRun(ctx, "s")
			require.NoError(t, err)
			require.Empty(t, live)
			require.Empty(t, run)
		})
	}
}
