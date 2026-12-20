package access_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/stretchr/testify/require"
)

func TestD1OriginalScopeUseRejectsForeignCopiedCompleted(t *testing.T) {
	for _, mode := range []string{"wrong_reservation", "wrong_completion", "copied", "completed"} {
		t.Run(mode, func(t *testing.T) {
			h, b, _ := d1AdmissionFixture(t, false)
			b.unblock()
			require.NoError(t, h.InstallInvalidUse(mode))
			row, err := h.User(h.Context(), "B")
			require.Nil(t, row)
			require.ErrorIs(t, err, access.ErrForbidden)
			require.Zero(t, b.counts.begins.Load())
			require.Zero(t, b.queries.Load())
			require.Equal(t, uint64(2), h.Snapshot().Queries)
			h.ClearInvalidUse()
			row, err = h.User(h.Context(), "B")
			require.Nil(t, row)
			require.Error(t, err, "malformed issued-use binding poisons this operation")
			require.Zero(t, b.counts.begins.Load())
			require.Zero(t, b.queries.Load())
			require.False(t, h.OriginalDataUseActive())
			_ = h.Abort(err)
			waitN1Signal(t, h.Done())
			s := h.Snapshot()
			require.Zero(t, s.NamespaceUses)
			require.False(t, s.OriginalUse)
			require.False(t, s.Current)
			require.False(t, s.Busy)
			require.False(t, s.Tx)
		})
	}
}

func TestD1OriginalScopeUseRejectsCancelAndClosedOwner(t *testing.T) {
	for _, mode := range []string{"canceled", "closed"} {
		t.Run(mode, func(t *testing.T) {
			h, b, _ := d1AdmissionFixture(t, false)
			b.unblock()
			ctx, cancel := context.WithCancel(h.Context())
			defer cancel()
			cause := errors.New("D1 original use closed cause")
			if mode == "canceled" {
				cancel()
			} else {
				require.ErrorIs(t, h.OwnerClose(false, cause), cause)
			}
			err := h.ValidateOriginal(ctx)
			require.Error(t, err)
			if mode == "canceled" {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.ErrorIs(t, err, cause)
			}
			require.Zero(t, b.counts.begins.Load())
			require.Zero(t, b.queries.Load())
			require.False(t, h.OriginalDataUseActive())
			s := h.Snapshot()
			require.Zero(t, s.NamespaceUses)
			require.False(t, s.OriginalUse)
			require.False(t, s.Current)
			require.False(t, s.Busy)
			require.False(t, s.Tx)
		})
	}
}

func TestD1OriginalScopeUseRealBeginInvalidationAndClose(t *testing.T) {
	for _, mode := range []string{"coverage_invalidation", "concurrent_close"} {
		t.Run(mode, func(t *testing.T) {
			h, b, pool := d1AdmissionFixture(t, true)
			result := make(chan error, 1)
			go func() { result <- h.ValidateOriginal(h.Context()) }()
			waitN1Signal(t, b.entered)
			raw := <-b.life
			s := h.Snapshot()
			require.Equal(t, 1, s.NamespaceUses)
			require.True(t, s.OriginalUse)
			require.True(t, s.Current)
			cause := errors.New("D1 genuine close during original-scope validation")
			var closed chan error
			if mode == "coverage_invalidation" {
				h.InvalidateCoverage()
			} else {
				closed = make(chan error, 1)
				go func() { closed <- h.OwnerClose(false, cause) }()
				waitN1Signal(t, h.Context().Done())
			}
			require.NoError(t, raw.Err())
			require.Zero(t, b.counts.rollbacks.Load())
			require.Zero(t, b.queries.Load())
			b.unblock()
			select {
			case err := <-result:
				require.Error(t, err)
				if mode == "coverage_invalidation" {
					require.ErrorIs(t, err, access.ErrForbidden)
				} else {
					require.ErrorIs(t, err, cause)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("original use and short-Tx end formed a circular drain wait")
			}
			if closed != nil {
				select {
				case err := <-closed:
					require.ErrorIs(t, err, cause)
				case <-time.After(5 * time.Second):
					t.Fatal("close did not confirm original use release")
				}
			}
			require.Zero(t, b.queries.Load(), "refusal precedes every header/material data SQL")
			require.EqualValues(t, 1, b.counts.begins.Load())
			require.EqualValues(t, 1, b.counts.rollbacks.Load())
			require.Zero(t, b.counts.commits.Load())
			require.False(t, h.OriginalDataUseActive())
			s = h.Snapshot()
			require.Zero(t, s.NamespaceUses)
			require.False(t, s.OriginalUse)
			require.False(t, s.Current)
			require.False(t, s.Busy)
			require.False(t, s.Tx)
			require.False(t, s.Pending)
			_ = h.Abort(nil)
			waitN1Signal(t, h.Done())
			require.Zero(t, pool.Stats().InUse)
		})
	}
}
