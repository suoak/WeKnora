package stream

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

func requireSourceResultInputStored(t *testing.T, manager interfaces.StreamManager) {
	t.Helper()
	rows, err := manager.(strictSteerReader).ReadSteerEventsStrict(t.Context(), "s", "m")
	require.NoError(t, err, "a real producer record must survive serialization and strict reading")
	require.Len(t, rows, 1)
	require.Equal(t, "next", rows[0].ID)
	require.Equal(t, map[string]interface{}{"delivery": "after"}, rows[0].Data)
	var stored map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(rows[0].SteerSnapshotRaw), &stored))
	require.NotEmpty(t, stored["data"], "omitempty must not remove the control data before the tested operation")
}

func TestPendingInputRetainedSourceStoredResultIsMonotonic(t *testing.T) {
	for _, backend := range []string{"memory", "redis"} {
		for _, result := range []string{"success", "failure", "unknown_then_confirmed"} {
			t.Run(backend+"/"+result, func(t *testing.T) {
				a, b := pendingLifecycleStores(t, backend)
				ctx := t.Context()
				key := interfaces.PendingInputKey{
					TenantID: 9007199254741027, OwnerID: "owner", SessionID: "s", SourceMessage: "m", SourceRun: "r",
				}
				require.NoError(t, a.SetLiveRun(ctx, "s", "m", "r"))
				require.NoError(t, a.AppendEvent(ctx, "s", "m", interfaces.StreamEvent{
					ID: "finished", Type: types.ResponseTypeComplete, Done: true,
				}))
				require.NoError(t, a.AppendSteerEvents(ctx, "s", "m", []interfaces.StreamEvent{{
					ID: "next", Type: types.ResponseTypeSteer, Content: "retained task",
					Data: map[string]interface{}{"delivery": "after"},
				}}))
				requireSourceResultInputStored(t, b)
				writer, supported := a.(interface {
					RetainPendingInputSourceResult(context.Context, interfaces.PendingInputKey, bool) error
				})
				require.True(t, supported)
				require.NoError(t, writer.RetainPendingInputSourceResult(ctx, key, result == "success"))
				reader := b.(interface {
					PendingInputSourceCompleted(context.Context, interfaces.PendingInputKey, string) (bool, error)
				})
				completed, err := reader.PendingInputSourceCompleted(ctx, key, "")
				require.NoError(t, err)
				require.Equal(t, result == "success", completed)
				if result == "unknown_then_confirmed" {
					confirmer, ok := b.(interface {
						ConfirmPendingInputSourceCompletion(
							context.Context, interfaces.PendingInputKey, string,
						) (bool, error)
					})
					require.True(t, ok)
					wrong := key
					wrong.SourceRun = "wrong-run"
					confirmed, err := confirmer.ConfirmPendingInputSourceCompletion(ctx, wrong, "")
					require.Error(t, err)
					require.False(t, confirmed)
					confirmed, err = confirmer.ConfirmPendingInputSourceCompletion(ctx, key, "")
					require.NoError(t, err)
					require.True(t, confirmed)
				}
				// An exit-only replay cannot erase an already saved successful outcome.
				require.NoError(t, writer.RetainPendingInputSourceResult(ctx, key, false))
				completed, err = reader.PendingInputSourceCompleted(ctx, key, "")
				require.NoError(t, err)
				require.Equal(t, result != "failure", completed)
				before, _, err := a.GetEvents(ctx, "s", "m", 0)
				require.NoError(t, err)
				gate := b.(interfaces.PendingInputLifecycle)
				state, handled, err := gate.StopPendingInput(ctx, key, interfaces.StreamEvent{
					ID: "stop", Type: types.ResponseType("stop"), Done: true,
				})
				require.NoError(t, err)
				require.True(t, handled)
				require.NotNil(t, state)
				after, _, err := a.GetEvents(ctx, "s", "m", 0)
				require.NoError(t, err)
				if result != "failure" {
					require.Equal(t, before, after)
				} else {
					require.Len(t, after, len(before)+1)
				}
				live, run, err := a.GetLiveRun(ctx, "s")
				require.NoError(t, err)
				require.Equal(t, "m", live, "saved success does not acknowledge a Stop's SQL persistence")
				require.Equal(t, "r", run)
				confirmPendingStop(t, b, key, "")
				live, run, err = a.GetLiveRun(ctx, "s")
				require.NoError(t, err)
				require.Empty(t, live)
				require.Empty(t, run)
			})
		}
	}
}

func TestPendingInputSourceCompletionCannotInventExitOrReverseStop(t *testing.T) {
	for _, backend := range []string{"memory", "redis"} {
		t.Run(backend, func(t *testing.T) {
			a, b := pendingLifecycleStores(t, backend)
			ctx := t.Context()
			key := interfaces.PendingInputKey{
				TenantID: 1, OwnerID: "owner", SessionID: "s", SourceMessage: "m", SourceRun: "r",
			}
			require.NoError(t, a.SetLiveRun(ctx, "s", "m", "r"))
			require.NoError(t, a.AppendSteerEvents(ctx, "s", "m", []interfaces.StreamEvent{{
				ID: "next", Type: types.ResponseTypeSteer, Content: "retained task",
				Data: map[string]interface{}{"delivery": "after"},
			}}))
			requireSourceResultInputStored(t, b)
			gate := b.(interfaces.PendingInputLifecycle)
			_, handled, err := gate.StopPendingInput(ctx, key, interfaces.StreamEvent{
				ID: "stop", Type: types.ResponseType("stop"), Done: true,
			})
			require.NoError(t, err)
			require.True(t, handled)
			stopped, err := gate.LookupPendingInput(ctx, "s")
			require.NoError(t, err)
			require.NotNil(t, stopped)
			require.Equal(t, key, stopped.Key)
			require.Equal(t, "stopped", stopped.Phase)
			require.False(t, receiptExitRecorded(t, b, stopped), "the first rejection must be for missing exit")
			confirmer, supported := a.(interface {
				ConfirmPendingInputSourceCompletion(context.Context, interfaces.PendingInputKey, string) (bool, error)
			})
			require.True(t, supported)
			confirmed, err := confirmer.ConfirmPendingInputSourceCompletion(ctx, key, "")
			require.Error(t, err, "SQL completion cannot manufacture a missing owning exit")
			require.False(t, confirmed)
			writer, supported := a.(interface {
				RetainPendingInputSourceResult(context.Context, interfaces.PendingInputKey, bool) error
			})
			require.True(t, supported)
			require.NoError(t, writer.RetainPendingInputSourceResult(ctx, key, true))
			require.True(t, receiptExitRecorded(t, b, stopped),
				"the second rejection is after a real exit acknowledgement")
			confirmed, err = confirmer.ConfirmPendingInputSourceCompletion(ctx, key, "")
			require.NoError(t, err)
			require.False(t, confirmed, "a Stop that already won is not reclassified by a later draft")
			reader := a.(interface {
				PendingInputSourceCompleted(context.Context, interfaces.PendingInputKey, string) (bool, error)
			})
			completed, err := reader.PendingInputSourceCompleted(ctx, key, "")
			require.NoError(t, err)
			require.False(t, completed)
			confirmPendingStop(t, b, key, "")
			require.NoError(t, a.SetLiveRun(ctx, "s", "m", "new-run"))
			require.NoError(t, writer.RetainPendingInputSourceResult(ctx, key, true))
			confirmPendingStop(t, b, key, "")
			live, run, err := a.GetLiveRun(ctx, "s")
			require.NoError(t, err)
			require.Equal(t, "m", live)
			require.Equal(t, "new-run", run)
		})
	}
}

func TestPendingInputRedisStopPreservesConcurrentSourceCompletion(t *testing.T) {
	left, right := pendingLifecycleStores(t, "redis")
	a, b := left.(*RedisStreamManager), right.(*RedisStreamManager)
	ctx := t.Context()
	key := interfaces.PendingInputKey{
		TenantID: 9007199254741027, OwnerID: "owner", SessionID: "s", SourceMessage: "m", SourceRun: "r",
	}
	require.NoError(t, a.SetLiveRun(ctx, "s", "m", "r"))
	require.NoError(t, a.AppendSteerEvents(ctx, "s", "m", []interfaces.StreamEvent{{
		ID: "next", Type: types.ResponseTypeSteer, Content: "retained task",
		Data: map[string]interface{}{"delivery": "after"},
	}}))
	requireSourceResultInputStored(t, b)
	require.NoError(t, a.RetainPendingInputSourceExit(ctx, key))
	completedBefore, err := a.PendingInputSourceCompleted(ctx, key, "")
	require.NoError(t, err)
	require.False(t, completedBefore, "the completion is introduced by the later hook, not the fixture")
	confirmer, supported := any(a).(interface {
		ConfirmPendingInputSourceCompletion(context.Context, interfaces.PendingInputKey, string) (bool, error)
	})
	require.True(t, supported)
	hook := &exitStopReadHook{command: "get", key: b.pendingStateKey("s"), after: func() error {
		won, err := confirmer.ConfirmPendingInputSourceCompletion(ctx, key, "")
		if err == nil && !won {
			return errPendingHandoff
		}
		return err
	}}
	b.client.AddHook(hook)
	hook.armed.Store(true)
	state, handled, err := b.StopPendingInput(ctx, key, interfaces.StreamEvent{
		ID: "stop", Type: types.ResponseType("stop"), Done: true,
	})
	require.NoError(t, err)
	require.True(t, handled)
	require.NotNil(t, state)
	require.Equal(t, key, state.Key)
	require.EqualValues(t, 1, hook.hits.Load())
	require.NoError(t, hook.observed)
	completed, err := a.PendingInputSourceCompleted(ctx, key, "")
	require.NoError(t, err)
	require.True(t, completed, "the Stop CAS uses the live completion fact rather than its earlier read")
	frames, _, err := a.GetEvents(ctx, "s", "m", 0)
	require.NoError(t, err)
	require.Empty(t, frames)
	confirmPendingStop(t, b, key, "")
}
