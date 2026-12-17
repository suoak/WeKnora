package access_test

import (
	"errors"
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
)

func TestD1ReleasedActualHelperErrorsDrainExactTransactions(t *testing.T) {
	for _, name := range []string{"owner", "private", "assets_close", "source", "alive", "invalid_union"} {
		t.Run(name, func(t *testing.T) {
			h, b, pool := d1AdmissionFixturePlan(t, false, []string{"public-doc"}, name == "alive")
			b.armed.Store(false)
			if name == "private" || name == "alive" {
				_, err := h.KB("public-kb")
				require.NoError(t, err)
			} else {
				require.NoError(t, h.CaptureForReleased())
			}
			b.unblock()
			b.queries.Store(0)
			b.counts.begins.Store(0)
			b.counts.commits.Store(0)
			b.counts.rollbacks.Store(0)
			cause := errors.New("D1 actual released " + name + " driver cause")
			terminal := ""
			switch name {
			case "owner":
				terminal = "terminal 1"
				b.failQueryPrefix = "SELECT owner_id"
				b.queryCause = cause
			case "private":
				terminal = "terminal 5"
				b.failQueryPrefix = "SELECT EXISTS(SELECT 1 FROM knowledge_bases checked_kb"
				b.queryCause = cause
			case "assets_close":
				terminal = "terminal 2"
				b.failClosePrefix = "SELECT k.id,k.tenant_id,k.knowledge_base_id"
				b.closeCause = cause
			case "source":
				terminal = "terminal 3"
				b.failQueryPrefix = "SELECT k.tenant_id,k.knowledge_base_id AS kb_id"
				b.queryCause = cause
			case "alive":
				terminal = "terminal 6"
				b.failQueryPrefix = "SELECT EXISTS(SELECT 1 FROM knowledge_bases WHERE id="
				b.queryCause = cause
			case "invalid_union":
				terminal = "terminal 7"
				b.failQueryPrefix = "SELECT EXISTS(SELECT 1 FROM ("
				b.queryCause = cause
			}
			b.armed.Store(true)
			err := h.CheckReleased()
			require.ErrorIs(t, err, cause)
			require.True(t, strings.Contains(err.Error(), terminal), "actual fixed helper must own the failing consumer: %v", err)
			require.Zero(t, h.OriginalObservedCount())
			s := h.Snapshot()
			require.False(t, s.Current)
			require.False(t, s.Tx)
			require.False(t, s.Busy)
			require.False(t, s.Pending)
			require.Zero(t, s.NamespaceUses)
			require.EqualValues(t, b.counts.begins.Load(), b.counts.commits.Load()+b.counts.rollbacks.Load())
			require.Positive(t, b.counts.rollbacks.Load())
			before := b.queries.Load()
			row, again := h.User(h.Context(), "B")
			require.Nil(t, row)
			require.ErrorIs(t, again, cause)
			require.Equal(t, before, b.queries.Load())
			require.ErrorIs(t, h.Abort(err), cause)
			waitN1Signal(t, h.Done())
			require.Zero(t, pool.Stats().InUse)
		})
	}
}
