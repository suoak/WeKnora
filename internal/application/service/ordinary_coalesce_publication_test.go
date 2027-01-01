package service

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/answerwindow"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/stretchr/testify/require"
)

// Match scopedProofStreamManager.AppendEvent: retry only the exact fresh
// sentinel on the same frame while nothing was written. Slow downstream work
// belongs inside CommitPublication, never between its proof and local check.
func ordinaryLivePublication(phase, root context.Context, delay time.Duration,
	proof func(context.Context) error, appendFrame func() error, onFresh ...func(),
) error {
	work, stop := event.PublicationContext(phase, root)
	defer stop()
	for {
		if err := event.PreparePublication(work); err != nil {
			return err
		}
		if err := proof(work); err != nil {
			return err
		}
		err := event.CommitPublication(work, func() error {
			if delay > 0 {
				select {
				case <-time.After(delay):
				case <-work.Done():
					return work.Err()
				}
			}
			return appendFrame()
		})
		if event.NeedsFreshPublicationProof(work, err) {
			for _, observe := range onFresh {
				observe()
			}
			continue
		}
		return err
	}
}

func TestOrdinaryCoalescePublicationFreshContract(t *testing.T) {
	for _, mode := range []string{"allow", "revoke_second", "queue_second", "unknown_ack", "mixed_denial"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				pending := false
				queue, proofs, writes, fresh := 0, 0, 0, 0
				ctx, window := answerwindow.New(t.Context(), t.Context(), start.Add(180*time.Second),
					start.Add(240*time.Second), 60*time.Second, true, func(context.Context) (bool, error) {
						queue++
						return pending, nil
					})
				defer window.Close()
				time.Sleep(160 * time.Second)
				require.NoError(t, window.AuthorizedBody(time.Now()))
				time.Sleep(19 * time.Second)
				ack := errors.New("synthetic ACK unknown after write")
				err := ordinaryLivePublication(ctx, t.Context(), 4*time.Second, func(context.Context) error {
					proofs++
					if proofs == 1 {
						require.Equal(t, start.Add(179*time.Second), time.Now())
						time.Sleep(2 * time.Second) // Live proof crosses retrieval, not the source append.
						require.Equal(t, start.Add(181*time.Second), time.Now())
						require.Zero(t, writes, "the first stale proof must never enter append")
						if mode == "queue_second" {
							pending = true
						}
						if mode == "mixed_denial" {
							return errors.Join(answerwindow.ErrFreshSnapshotRequired, access.ErrForbidden)
						}
					}
					if proofs == 2 && mode == "revoke_second" {
						return access.ErrForbidden
					}
					return nil
				}, func() error {
					writes++
					if mode == "unknown_ack" {
						return ack
					}
					return nil
				}, func() { fresh++ })
				switch mode {
				case "allow":
					require.NoError(t, err)
					require.Equal(t, 2, proofs)
					require.Equal(t, 1, writes)
					require.Equal(t, start.Add(185*time.Second), time.Now())
				case "unknown_ack":
					require.ErrorIs(t, err, ack)
					require.Equal(t, 2, proofs)
					require.Equal(t, 1, writes, "an uncertain actual append must not be retried")
				case "revoke_second":
					require.ErrorIs(t, err, access.ErrForbidden)
					require.Equal(t, 2, proofs)
					require.Zero(t, writes)
				case "queue_second":
					require.ErrorIs(t, err, answerwindow.ErrPendingInput)
					require.Equal(t, 1, proofs)
					require.Zero(t, writes)
				case "mixed_denial":
					require.ErrorIs(t, err, access.ErrForbidden)
					require.Equal(t, 1, proofs)
					require.Zero(t, writes)
				}
				if mode == "mixed_denial" {
					require.Zero(t, fresh, "mixed errors are never a retry signal")
				} else {
					require.Equal(t, 1, fresh, "the stale first proof must actually reach exact-fresh Commit rejection")
				}
				require.Greater(t, queue, 1, "refresh must use the strict queue seam")
				t.Logf("mode=%s elapsed=%s queue=%d proofs=%d writes=%d error=%v",
					mode, time.Since(start), queue, proofs, writes, err)
			})
		})
	}
}
