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
	cases := []struct {
		name                                         string
		scopes, scopeFailures, frames, frameFailures int64
	}{
		{"clean_timer_first", 3, 0, 2, 0},
		{"clean_blocked", 3, 0, 2, 0},
		{"deny_original_scope", 2, 1, 0, 0},
		{"deny_original_validate", 2, 0, 1, 1},
		{"deny_refresh_scope", 3, 1, 1, 0},
		{"deny_refresh_validate", 3, 0, 2, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				root, _, reads := synthesisGuardScope(t)
				start := time.Now()
				release := make(chan struct{})
				refreshEntered := make(chan struct{}, 1)
				var calls atomic.Int64
				revoke := func() {
					reads.mu.Lock()
					reads.revoked = true
					reads.mu.Unlock()
				}
				phase, window := answerwindow.New(root, root, start.Add(180*time.Second),
					start.Add(240*time.Second), 60*time.Second, true, func(ctx context.Context) (bool, error) {
						if tc.name == "clean_blocked" && !time.Now().Before(start.Add(180*time.Second)) {
							select {
							case <-release:
							case <-ctx.Done():
								return false, ctx.Err()
							}
						}
						if !time.Now().Before(start.Add(181 * time.Second)) {
							if tc.name == "deny_refresh_scope" || tc.name == "deny_refresh_validate" {
								refreshEntered <- struct{}{}
								select {
								case <-release:
								case <-ctx.Done():
									return false, ctx.Err()
								}
								if tc.name == "deny_refresh_scope" {
									revoke()
								} else {
									reads.mu.Lock()
									reads.docHook = revoke
									reads.mu.Unlock()
								}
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
					if tc.name == "deny_original_scope" {
						revoke()
						return
					}
					reads.mu.Lock()
					reads.docHook = func() {
						time.Sleep(2 * time.Second)
						if tc.name == "deny_original_validate" {
							revoke()
						}
					}
					reads.mu.Unlock()
				}}
				out, err := (&webKnowledgeGuardedChat{inner: provider}).ChatStream(phase, nil, nil)
				require.NoError(t, err)
				time.Sleep(2 * time.Second)
				synctest.Wait()
				refreshObserved := false
				select {
				case <-refreshEntered:
					refreshObserved = true
				default:
				}
				var early []types.StreamResponse
				select {
				case frame, open := <-out:
					if open {
						early = append(early, frame)
					}
				default:
				}
				close(release) // Cleanup precedes assertions even when the old proof incorrectly escapes.
				got := append([]types.StreamResponse(nil), early...)
				for frame := range out {
					got = append(got, frame)
				}
				synctest.Wait()
				denied := tc.scopeFailures+tc.frameFailures != 0
				fields := timing.Close(denied, false)
				t.Logf("case=%s proof_timing=%v refresh_observed=%t", tc.name, fields, refreshObserved)
				require.Equal(t, int64(1), calls.Load(), "proof refresh never sends another model request")
				require.Equal(t, tc.scopes, fields["guard_scope_finished"])
				require.Equal(t, tc.scopeFailures, fields["guard_scope_failed"])
				require.Equal(t, tc.frames, fields["guard_validate_frame_finished"])
				require.Equal(t, tc.frameFailures, fields["guard_validate_frame_failed"])
				if tc.name == "deny_refresh_scope" || tc.name == "deny_refresh_validate" {
					require.True(t, refreshObserved, "replacement snapshot follows the first successful full proof")
				}
				if tc.name == "clean_blocked" || refreshObserved {
					require.Empty(t, early, "no body before the replacement snapshot and fresh proof")
				}
				if denied {
					for _, frame := range got {
						require.Equal(t, types.ResponseTypeError, frame.ResponseType)
					}
					require.ErrorIs(t, window.CheckLocal(), access.ErrForbidden)
				} else {
					require.Len(t, got, 1)
					require.Equal(t, "one guarded frame", got[0].Content)
					require.NoError(t, window.CheckLocal())
				}
			})
		})
	}
}
