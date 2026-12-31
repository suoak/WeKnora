package service

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/answerwindow"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/synthesistiming"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestAnswerWindowGuardRefreshesProofAfterCleanCutoffCrossing(t *testing.T) {
	for _, revoke := range []bool{false, true} {
		t.Run(map[bool]string{false: "clean", true: "revoked_during_queue_read"}[revoke], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				root, _, reads := synthesisGuardScope(t)
				start := time.Now()
				release := make(chan struct{})
				var calls atomic.Int64
				phase, window := answerwindow.New(root, root, start.Add(180*time.Second),
					start.Add(240*time.Second), 60*time.Second, true, func(ctx context.Context) (bool, error) {
						if !time.Now().Before(start.Add(180 * time.Second)) {
							select {
							case <-release:
							case <-ctx.Done():
								return false, ctx.Err()
							}
						}
						return false, nil
					})
				defer window.Close()
				time.Sleep(160 * time.Second)
				require.NoError(t, window.AuthorizedBody(time.Now()))
				time.Sleep(19 * time.Second)
				phase, timing := synthesistiming.Begin(phase)
				provider := &synthesisGuardProvider{frames: []types.StreamResponse{{
					ResponseType: types.ResponseTypeAnswer, Content: "one guarded frame",
				}}, open: func() {
					calls.Add(1)
					reads.mu.Lock()
					reads.docHook = func() { time.Sleep(2 * time.Second) }
					reads.mu.Unlock()
				}}
				out, err := (&webKnowledgeGuardedChat{inner: provider}).ChatStream(phase, nil, nil)
				require.NoError(t, err)
				time.Sleep(2 * time.Second)
				synctest.Wait()
				var early []types.StreamResponse
				select {
				case frame, open := <-out:
					if open {
						early = append(early, frame)
					}
				default:
				}
				reads.mu.Lock()
				reads.revoked = revoke
				reads.mu.Unlock()
				close(release)
				var got []types.StreamResponse
				for frame := range out {
					got = append(got, frame)
				}
				synctest.Wait()
				require.Empty(t, early, "no frame is released before the replacement snapshot and fresh proof")
				require.Equal(t, int64(1), calls.Load(), "proof refresh never sends another model request")
				if revoke {
					for _, frame := range got {
						require.Equal(t, types.ResponseTypeError, frame.ResponseType)
					}
					require.ErrorIs(t, window.Check(), access.ErrForbidden)
				} else {
					require.Len(t, got, 1)
					require.Equal(t, "one guarded frame", got[0].Content)
					require.NoError(t, window.CheckLocal())
				}
				fields := timing.Close(revoke, false)
				t.Logf("revoke=%t proof_timing=%v", revoke, fields)
				require.Equal(t, int64(2), fields["guard_validate_frame_finished"])
			})
		})
	}
}
