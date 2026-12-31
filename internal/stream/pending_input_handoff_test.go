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

func TestPendingInputAtomicHandoffStorage(t *testing.T) {
	for _, backend := range []string{"memory", "redis"} {
		for _, mode := range []string{"concurrent", "old_source", "old_request", "stop", "changed_queue"} {
			t.Run(backend+"/"+mode, func(t *testing.T) {
				var manager interfaces.StreamManager = NewMemoryStreamManager()
				if backend == "redis" {
					manager, _ = newTestRedisStreamManager(t, time.Hour)
				}
				ctx := t.Context()
				key := interfaces.PendingInputKey{
					TenantID: 1, SessionID: "s",
					SourceMessage: "m", SourceRun: "r", EventID: "first",
				}
				require.NoError(t, manager.SetLiveRun(ctx, "s", "m", "r"))
				require.NoError(t, manager.AppendSteerEvents(ctx, "s", "m", []interfaces.StreamEvent{
					{
						ID: "first", Type: types.ResponseTypeSteer, Content: "first task",
						Data: map[string]interface{}{"delivery": "inject"},
					},
					{
						ID: "next", Type: types.ResponseTypeSteer, Content: "next task",
						Data: map[string]interface{}{"delivery": "after"},
					},
				}))
				reader := manager.(strictSteerReader)
				snapshot, err := reader.ReadSteerEventsStrict(ctx, "s", "m")
				require.NoError(t, err)
				switch mode {
				case "old_source":
					require.NoError(t, manager.ClaimLiveRun(ctx, "s", "other", "r"))
				case "old_request":
					require.NoError(t, manager.ClaimLiveRun(ctx, "s", "m", "other"))
				case "stop":
					require.NoError(t, manager.AppendEvent(ctx, "s", "m", interfaces.StreamEvent{
						Type: types.ResponseType("stop"),
					}))
				case "changed_queue":
					require.NoError(t, manager.AppendSteerEvents(ctx, "s", "m", []interfaces.StreamEvent{{
						ID: "late", Type: types.ResponseTypeSteer, Data: map[string]interface{}{"delivery": "after"},
					}}))
				}
				claim := manager.(interfaces.PendingInputClaimer)
				var winners atomic.Int64
				var wait sync.WaitGroup
				ready := make(chan struct{})
				errors := make(chan error, 2)
				for range 2 {
					wait.Add(1)
					go func() {
						defer wait.Done()
						<-ready
						won, err := claim.ClaimPendingInput(ctx, key, snapshot, snapshot)
						if won {
							winners.Add(1)
						}
						errors <- err
					}()
				}
				close(ready)
				wait.Wait()
				for range 2 {
					require.NoError(t, <-errors)
				}
				_, target, request := key.IDs()
				moved, err := reader.ReadSteerEventsStrict(ctx, "s", target)
				require.NoError(t, err)
				old, err := reader.ReadSteerEventsStrict(ctx, "s", "m")
				require.NoError(t, err)
				if mode == "concurrent" {
					require.Equal(t, int64(1), winners.Load())
					require.Len(t, moved, 2)
					require.Equal(t, "first", moved[0].ID)
					require.Equal(t, true, moved[0].Data["pending_handoff_first"])
					require.Equal(t, true, moved[0].Data["consumed"])
					require.NotContains(t, moved[1].Data, "consumed")
					for _, row := range old {
						require.Equal(t, true, row.Data["consumed"])
					}
					live, run, err := manager.GetLiveRun(ctx, "s")
					require.NoError(t, err)
					require.Equal(t, target, live)
					require.Equal(t, request, run)
					won, err := claim.ClaimPendingInput(ctx, key, snapshot, snapshot)
					require.NoError(t, err)
					require.False(t, won, "a duplicate or lost acknowledgement never authorizes another launch")
				} else {
					require.Zero(t, winners.Load())
					require.Empty(t, moved)
					for _, row := range old {
						require.NotContains(t, row.Data, "consumed")
					}
					if mode == "old_source" || mode == "old_request" {
						require.NoError(t, claim.ReleasePendingInputSource(ctx, "s", "m", "r"))
						live, run, err := manager.GetLiveRun(ctx, "s")
						require.NoError(t, err)
						if mode == "old_source" {
							require.Equal(t, "other", live)
						} else {
							require.Equal(t, "m", live)
							require.Equal(t, "other", run)
						}
					}
				}
			})
		}
	}
}

func TestPendingInputCorruptRedisStopHistoryCannotClaim(t *testing.T) {
	manager, _ := newTestRedisStreamManager(t, time.Hour)
	ctx := context.Background()
	key := interfaces.PendingInputKey{
		TenantID: 1, SessionID: "s",
		SourceMessage: "m", SourceRun: "r", EventID: "first",
	}
	require.NoError(t, manager.SetLiveRun(ctx, "s", "m", "r"))
	require.NoError(t, manager.AppendSteerEvents(ctx, "s", "m", []interfaces.StreamEvent{{
		ID: "first", Type: types.ResponseTypeSteer, Content: "queued task",
		Data: map[string]interface{}{"delivery": "inject"},
	}}))
	snapshot, err := manager.ReadSteerEventsStrict(ctx, "s", "m")
	require.NoError(t, err)
	require.NoError(t, manager.client.RPush(ctx, manager.buildKey("s", "m"), "{broken").Err())
	won, err := manager.ClaimPendingInput(ctx, key, snapshot, snapshot)
	require.Error(t, err)
	require.False(t, won)
	live, run, err := manager.GetLiveRun(ctx, "s")
	require.NoError(t, err)
	require.Equal(t, "m", live)
	require.Equal(t, "r", run)
}

func TestPendingInputUnknownClaimAcknowledgementNeverAuthorizesReplay(t *testing.T) {
	for _, backend := range []string{"memory", "redis"} {
		t.Run(backend, func(t *testing.T) {
			var manager interfaces.StreamManager = NewMemoryStreamManager()
			if backend == "redis" {
				manager, _ = newTestRedisStreamManager(t, time.Hour)
			}
			ctx := t.Context()
			key := interfaces.PendingInputKey{
				TenantID: 1, SessionID: "s",
				SourceMessage: "m", SourceRun: "r", EventID: "first",
			}
			require.NoError(t, manager.SetLiveRun(ctx, "s", "m", "r"))
			require.NoError(t, manager.AppendSteerEvents(ctx, "s", "m", []interfaces.StreamEvent{{
				ID: "first", Type: types.ResponseTypeSteer, Content: "queued task",
				Data: map[string]interface{}{"delivery": "inject"},
			}}))
			reader := manager.(strictSteerReader)
			snapshot, err := reader.ReadSteerEventsStrict(ctx, "s", "m")
			require.NoError(t, err)
			claim := manager.(interfaces.PendingInputClaimer)
			lost := errors.New("fixture acknowledgement lost after storage commit")
			transport := func() (bool, error) {
				won, err := claim.ClaimPendingInput(ctx, key, snapshot, snapshot)
				if err == nil && won {
					return false, lost
				}
				return won, err
			}
			won, err := transport()
			require.ErrorIs(t, err, lost, "the acknowledgement loss is a transport stub, not a real network fault")
			require.False(t, won, "unknown commit cannot start a model")
			_, target, request := key.IDs()
			live, run, err := manager.GetLiveRun(ctx, "s")
			require.NoError(t, err)
			require.Equal(t, target, live)
			require.Equal(t, request, run)
			reserved, err := reader.ReadSteerEventsStrict(ctx, "s", target)
			require.NoError(t, err)
			require.Len(t, reserved, 1, "the first task remains on the stable destination for reconciliation")
			require.Equal(t, key.EventID, reserved[0].ID)
			require.Equal(t, true, reserved[0].Data["pending_handoff_first"])
			won, err = claim.ClaimPendingInput(ctx, key, snapshot, snapshot)
			require.NoError(t, err)
			require.False(t, won, "stable-key reconciliation does not issue a second launch permission")
		})
	}
}
