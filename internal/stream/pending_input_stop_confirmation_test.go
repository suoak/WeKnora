package stream

import (
	"context"
	"sync"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

func TestPendingInputSQLConfirmationAndExitCommute(t *testing.T) {
	for _, backend := range []string{"memory", "redis"} {
		for _, order := range []string{"confirmation_first", "exit_first", "concurrent"} {
			t.Run(backend+"/"+order, func(t *testing.T) {
				a, b, key := exitStopStream(t, backend)
				ctx := t.Context()
				gate := a.(interfaces.PendingInputLifecycle)
				_, handled, err := gate.StopPendingInput(ctx, key, interfaces.StreamEvent{
					ID: "stop", Type: types.ResponseType("stop"), Done: true,
				})
				require.NoError(t, err)
				require.True(t, handled)
				confirmation := b.(interface {
					ConfirmPendingInputStop(context.Context, interfaces.PendingInputKey, string) (bool, error)
				})
				confirmed, err := confirmation.ConfirmPendingInputStop(ctx, key, "wrong-token")
				require.Error(t, err)
				require.False(t, confirmed)
				exit := func() error { return gate.FinishPendingInput(ctx, key, "owner-nonce", false) }
				confirm := func() error {
					won, err := confirmation.ConfirmPendingInputStop(ctx, key, "owner-nonce")
					if err == nil && !won {
						return errPendingHandoff
					}
					return err
				}
				_, target, run := key.IDs()
				held := func() {
					require.NoError(t, b.(interfaces.PendingInputClaimer).ReleasePendingInputSource(
						ctx, "s", target, run))
					live, liveRun, err := a.GetLiveRun(ctx, "s")
					require.NoError(t, err)
					require.Equal(t, target, live, "generic cleanup cannot supply the missing acknowledgement")
					require.Equal(t, run, liveRun)
				}
				held()
				switch order {
				case "confirmation_first":
					require.NoError(t, confirm())
					held()
					require.NoError(t, exit())
				case "exit_first":
					require.NoError(t, exit())
					held()
					require.NoError(t, confirm())
				case "concurrent":
					ready, results := make(chan struct{}), make(chan error, 2)
					var group sync.WaitGroup
					for _, operation := range []func() error{confirm, exit} {
						group.Add(1)
						go func() { defer group.Done(); <-ready; results <- operation() }()
					}
					close(ready)
					group.Wait()
					require.NoError(t, <-results)
					require.NoError(t, <-results)
				}
				live, liveRun, err := a.GetLiveRun(ctx, "s")
				require.NoError(t, err)
				require.Empty(t, live)
				require.Empty(t, liveRun)
				require.NoError(t, exit())
				require.NoError(t, confirm())
				won, err := gate.StartPendingInput(ctx, key, "owner-nonce")
				require.NoError(t, err)
				require.False(t, won)
			})
		}
	}
}

func TestPendingInputUnpreparedSourceRequiresRealExitAndSQLConfirmation(t *testing.T) {
	for _, backend := range []string{"memory", "redis"} {
		t.Run(backend, func(t *testing.T) {
			a, b := pendingLifecycleStores(t, backend)
			ctx := t.Context()
			key := interfaces.PendingInputKey{
				TenantID: 1, OwnerID: "owner", SessionID: "s", SourceMessage: "m", SourceRun: "r",
			}
			require.NoError(t, a.SetLiveRun(ctx, "s", "m", "r"))
			require.NoError(t, a.AppendSteerEvents(ctx, "s", "m", []interfaces.StreamEvent{{
				ID: "first", Type: types.ResponseTypeSteer, Content: "pending task",
				Data: map[string]interface{}{"delivery": "after"},
			}}))
			_, handled, err := b.(interfaces.PendingInputLifecycle).StopPendingInput(ctx, key, interfaces.StreamEvent{
				ID: "stop", Type: types.ResponseType("stop"), Done: true,
			})
			require.NoError(t, err)
			require.True(t, handled)
			confirmPendingStop(t, b, key, "")
			finisher := a.(interface {
				FinishPendingInputSource(context.Context, string, string, string) error
			})
			require.NoError(t, finisher.FinishPendingInputSource(ctx, "s", "m", "wrong-run"))
			require.NoError(t, b.(interfaces.PendingInputClaimer).ReleasePendingInputSource(ctx, "s", "m", "r"))
			live, run, err := a.GetLiveRun(ctx, "s")
			require.NoError(t, err)
			require.Equal(t, "m", live)
			require.Equal(t, "r", run)
			require.NoError(t, finisher.FinishPendingInputSource(ctx, "s", "m", "r"))
			live, run, err = b.GetLiveRun(ctx, "s")
			require.NoError(t, err)
			require.Empty(t, live)
			require.Empty(t, run)
			require.NoError(t, a.SetLiveRun(ctx, "s", "m", "new-run"))
			require.NoError(t, finisher.FinishPendingInputSource(ctx, "s", "m", "r"))
			confirmPendingStop(t, b, key, "")
			live, run, err = b.GetLiveRun(ctx, "s")
			require.NoError(t, err)
			require.Equal(t, "m", live)
			require.Equal(t, "new-run", run)
		})
	}
}
