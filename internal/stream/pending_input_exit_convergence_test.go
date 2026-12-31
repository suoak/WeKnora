package stream

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func exitStopStream(t *testing.T, backend string) (
	interfaces.StreamManager, interfaces.StreamManager, interfaces.PendingInputKey,
) {
	t.Helper()
	a, b := pendingLifecycleStores(t, backend)
	key := interfaces.PendingInputKey{
		TenantID: 9007199254741027, OwnerID: "owner", SessionID: "s",
		SourceMessage: "m", SourceRun: "r", EventID: "first",
	}
	ctx := t.Context()
	require.NoError(t, a.SetLiveRun(ctx, "s", "m", "r"))
	require.NoError(t, a.AppendSteerEvents(ctx, "s", "m", []interfaces.StreamEvent{{
		ID: "first", Type: types.ResponseTypeSteer, Content: "same explicit task",
		Data: map[string]interface{}{"delivery": "inject"},
	}}))
	rows, err := a.(strictSteerReader).ReadSteerEventsStrict(ctx, "s", "m")
	require.NoError(t, err)
	gate := a.(interfaces.PendingInputLifecycle)
	won, err := gate.PreparePendingInput(ctx, key, "owner-nonce", rows, rows)
	require.NoError(t, err)
	require.True(t, won)
	won, err = gate.StartPendingInput(ctx, key, "owner-nonce")
	require.NoError(t, err)
	require.True(t, won)
	return a, b, key
}

func receiptExitRecorded(t *testing.T, manager interfaces.StreamManager, state *interfaces.PendingInputState) bool {
	t.Helper()
	require.NotNil(t, state)
	reader, ok := manager.(interface {
		PendingInputExitRecorded(context.Context, interfaces.PendingInputKey, string) (bool, error)
	})
	require.True(t, ok, "both backends expose the same typed exit fact")
	exited, err := reader.PendingInputExitRecorded(t.Context(), state.Key, state.Token)
	require.NoError(t, err)
	if redisManager, ok := manager.(*RedisStreamManager); ok {
		raw, err := redisManager.client.Get(t.Context(), redisManager.pendingStateKey(state.Key.SessionID)).Result()
		require.NoError(t, err)
		var record struct {
			Exited bool `json:"exit_recorded"`
		}
		require.NoError(t, json.Unmarshal([]byte(raw), &record))
		require.Equal(t, exited, record.Exited, "Redis stores the same fact in the bound receipt")
	} else {
		require.Empty(t, state.StorageRaw, "Memory does not synthesize a Redis CAS snapshot")
	}
	return exited
}

func confirmPendingStop(t *testing.T, manager interfaces.StreamManager, key interfaces.PendingInputKey, token string) {
	t.Helper()
	confirmer, ok := manager.(interface {
		ConfirmPendingInputStop(context.Context, interfaces.PendingInputKey, string) (bool, error)
	})
	require.True(t, ok)
	confirmed, err := confirmer.ConfirmPendingInputStop(t.Context(), key, token)
	require.NoError(t, err)
	require.True(t, confirmed)
}

func TestPendingInputExitAndStopConvergeWithoutReplay(t *testing.T) {
	for _, backend := range []string{"memory", "redis"} {
		for _, order := range []string{
			"exit_then_stop", "stop_then_exit", "concurrent", "stop_without_exit", "wrong_exit", "legacy_failed",
		} {
			t.Run(backend+"/"+order, func(t *testing.T) {
				a, b, key := exitStopStream(t, backend)
				ctx := t.Context()
				owner, stopper := a.(interfaces.PendingInputLifecycle), b.(interfaces.PendingInputLifecycle)
				stop := interfaces.StreamEvent{ID: "stop", Type: types.ResponseType("stop"), Done: true}
				stopCall := func() error {
					_, handled, err := stopper.StopPendingInput(ctx, key, stop)
					if err == nil && !handled {
						return errPendingHandoff
					}
					return err
				}
				switch order {
				case "exit_then_stop":
					require.NoError(t, owner.FinishPendingInput(ctx, key, "owner-nonce", false))
					state, err := stopper.LookupPendingInput(ctx, "s")
					require.NoError(t, err)
					require.NotNil(t, state)
					require.Equal(t, "failed", state.Phase)
					require.True(t, receiptExitRecorded(t, b, state))
					_, target, run := key.IDs()
					live, liveRun, err := b.GetLiveRun(ctx, "s")
					require.NoError(t, err)
					require.Equal(t, target, live)
					require.Equal(t, run, liveRun)
					require.NoError(t, stopCall())
				case "stop_then_exit":
					require.NoError(t, stopCall())
					require.NoError(t, owner.FinishPendingInput(ctx, key, "owner-nonce", false))
				case "concurrent":
					ready := make(chan struct{})
					results := make(chan error, 2)
					var group sync.WaitGroup
					group.Add(2)
					go func() {
						defer group.Done()
						<-ready
						results <- owner.FinishPendingInput(ctx, key, "owner-nonce", false)
					}()
					go func() { defer group.Done(); <-ready; results <- stopCall() }()
					close(ready)
					group.Wait()
					require.NoError(t, <-results)
					require.NoError(t, <-results)
				case "stop_without_exit":
					require.NoError(t, stopCall())
				case "legacy_failed":
					legacy, err := owner.LookupPendingInput(ctx, "s")
					require.NoError(t, err)
					require.NotNil(t, legacy)
					legacy.Phase = "failed"
					if memory, ok := a.(*MemoryStreamManager); ok {
						memory.mu.Lock()
						memory.pendingInputs["s"].Phase = "failed"
						memory.mu.Unlock()
					} else {
						redisManager := a.(*RedisStreamManager)
						raw, err := json.Marshal(legacy)
						require.NoError(t, err)
						require.NoError(t, redisManager.client.Set(ctx,
							redisManager.pendingStateKey("s"), raw, redisManager.ttl).Err())
					}
					require.NoError(t, stopCall())
				case "wrong_exit":
					require.Error(t, owner.FinishPendingInput(ctx, key, "wrong-nonce", false))
					wrong := key
					wrong.SourceRun = "other-run"
					require.Error(t, owner.FinishPendingInput(ctx, wrong, "owner-nonce", false))
					require.NoError(t, stopCall())
				}
				state, err := stopper.LookupPendingInput(ctx, "s")
				require.NoError(t, err)
				require.NotNil(t, state)
				require.Equal(t, key, state.Key, "including the full-width tenant namespace")
				require.Equal(t, "owner-nonce", state.Token)
				require.Equal(t, "stopped", state.Phase)
				_, heldTarget, heldRun := key.IDs()
				held, heldID, err := a.GetLiveRun(ctx, "s")
				require.NoError(t, err)
				require.Equal(t, heldTarget, held, "exit without SQL stop confirmation retains admission")
				require.Equal(t, heldRun, heldID)
				confirmPendingStop(t, b, key, "owner-nonce")
				unknown := order == "stop_without_exit" || order == "wrong_exit" || order == "legacy_failed"
				live, run, err := a.GetLiveRun(ctx, "s")
				require.NoError(t, err)
				if unknown {
					_, target, targetRun := key.IDs()
					require.Equal(t, target, live)
					require.Equal(t, targetRun, run)
					require.False(t, receiptExitRecorded(t, b, state), "a stop or invalid caller cannot invent an exit")
				} else {
					require.Empty(t, live)
					require.Empty(t, run)
					require.True(t, receiptExitRecorded(t, b, state))
					require.NoError(t, owner.FinishPendingInput(ctx, key, "owner-nonce", false))
					require.NoError(t, stopCall())
					_, target, _ := key.IDs()
					for _, binding := range [][2]string{
						{key.SourceMessage, "new-source-run"}, {target, "new-target-run"},
					} {
						require.NoError(t, b.ClaimLiveRun(ctx, "s", binding[0], binding[1]))
						require.NoError(t, b.AppendSteerEvents(ctx, "s", binding[0], []interfaces.StreamEvent{{
							ID: "new-" + binding[1], Type: types.ResponseTypeSteer, Content: "new round input",
							Data: map[string]interface{}{"delivery": "after"},
						}}))
						queueBefore, err := b.(strictSteerReader).ReadSteerEventsStrict(ctx, "s", binding[0])
						require.NoError(t, err)
						framesBefore, _, err := b.GetEvents(ctx, "s", binding[0], 0)
						require.NoError(t, err)
						require.NoError(t, owner.FinishPendingInput(ctx, key, "owner-nonce", false))
						require.NoError(t, stopCall())
						current, currentRun, err := a.GetLiveRun(ctx, "s")
						require.NoError(t, err)
						require.Equal(t, binding[0], current)
						require.Equal(t, binding[1], currentRun)
						queueAfter, err := b.(strictSteerReader).ReadSteerEventsStrict(ctx, "s", binding[0])
						require.NoError(t, err)
						require.Equal(t, queueBefore, queueAfter, "old stop cannot consume a rebound round's input")
						framesAfter, _, err := b.GetEvents(ctx, "s", binding[0], 0)
						require.NoError(t, err)
						require.Equal(t, framesBefore, framesAfter, "old stop cannot append to a rebound round")
					}
				}
				won, err := owner.StartPendingInput(ctx, key, "owner-nonce")
				require.NoError(t, err)
				require.False(t, won, "no exit/stop ordering grants a replay")
			})
		}
	}
}

type exitStopReadHook struct {
	command, key string
	armed        atomic.Bool
	hits         atomic.Int64
	after        func() error
	observed     error
}

func (h *exitStopReadHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *exitStopReadHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func (h *exitStopReadHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		err := next(ctx, cmd)
		args := cmd.Args()
		if err == nil && cmd.Name() == h.command && len(args) > 1 && args[1] == h.key &&
			h.armed.CompareAndSwap(true, false) {
			h.hits.Add(1)
			h.observed = h.after()
		}
		return err
	}
}

func TestPendingInputRedisExitStopMergesReadToCommitRaces(t *testing.T) {
	for _, order := range []string{"finish_read_then_stop", "stop_read_then_finish", "stop_queue_read_then_success"} {
		t.Run(order, func(t *testing.T) {
			left, right, key := exitStopStream(t, "redis")
			a, b := left.(*RedisStreamManager), right.(*RedisStreamManager)
			ctx := t.Context()
			stop := interfaces.StreamEvent{ID: "stop", Type: types.ResponseType("stop"), Done: true}
			stopCall := func() error {
				_, handled, err := b.StopPendingInput(ctx, key, stop)
				if err == nil && !handled {
					return errPendingHandoff
				}
				return err
			}
			hook := &exitStopReadHook{command: "get"}
			switch order {
			case "finish_read_then_stop":
				hook.key = a.pendingStateKey("s")
				hook.after = stopCall
				a.client.AddHook(hook)
				hook.armed.Store(true)
				require.NoError(t, a.FinishPendingInput(ctx, key, "owner-nonce", false))
			case "stop_read_then_finish":
				hook.key = b.pendingStateKey("s")
				hook.after = func() error { return a.FinishPendingInput(ctx, key, "owner-nonce", false) }
				b.client.AddHook(hook)
				hook.armed.Store(true)
				require.NoError(t, stopCall())
			case "stop_queue_read_then_success":
				hook.command, hook.key = "lrange", b.buildSteerKey("s", "m")
				hook.after = func() error { return a.FinishPendingInput(ctx, key, "owner-nonce", true) }
				b.client.AddHook(hook)
				hook.armed.Store(true)
				require.NoError(t, stopCall())
			}
			require.Equal(t, int64(1), hook.hits.Load(), "the read/commit interleaving actually happened")
			require.NoError(t, hook.observed)
			state, err := b.LookupPendingInput(ctx, "s")
			require.NoError(t, err)
			require.NotNil(t, state)
			require.Equal(t, key, state.Key)
			if order == "stop_queue_read_then_success" {
				require.Equal(t, "complete", state.Phase, "success committed before Stop keeps its history")
				frames, _, err := b.GetEvents(ctx, "s", "m", 0)
				require.NoError(t, err)
				require.Empty(t, frames)
			} else {
				require.Equal(t, "stopped", state.Phase)
				confirmPendingStop(t, b, key, "owner-nonce")
			}
			require.True(t, receiptExitRecorded(t, b, state))
			live, run, err := a.GetLiveRun(ctx, "s")
			require.NoError(t, err)
			require.Empty(t, live)
			require.Empty(t, run)
			won, err := b.StartPendingInput(ctx, key, "owner-nonce")
			require.NoError(t, err)
			require.False(t, won)
		})
	}
}
