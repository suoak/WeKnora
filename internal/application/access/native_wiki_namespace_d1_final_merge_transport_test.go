package access_test

import (
	"context"
	"database/sql"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestD1FinalMergeCancelAfterActualForkLockWait(t *testing.T) {
	base := documentaccess.NewFromMigratedTemplate(t)
	b := &d1AdmissionBarrier{entered: make(chan struct{}), release: make(chan struct{}), life: make(chan context.Context, 1), endEntered: make(chan struct{}), endRelease: make(chan struct{}), rowEntered: make(chan struct{}), rowRelease: make(chan struct{})}
	pool := sql.OpenDB(d1AdmissionConnector{k1CountingConnector{base.DB.Dialector.(*sqlite.Dialector).DSN, &b.counts}, b})
	pool.SetMaxOpenConns(1)
	pool.SetMaxIdleConns(1)
	t.Cleanup(func() { b.unblock(); b.unblockEnd(); b.unblockRows(); _ = pool.Close() })
	root := base.DB.Session(&gorm.Session{NewDB: true, Initialized: true})
	root.Config.ConnPool = pool
	root.Statement.ConnPool = pool
	root.Statement.DB = root
	f := n1RealOnDB(t, true, root)
	b.unblock()
	b.pauseFreshInvalidCommit.Store(true)
	b.armed.Store(true)
	h, err := access.NewNativeWikiD1ForTest(f.db, f.ctx, "public-kb", []string{"public-doc"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.Abort(nil) })
	require.NoError(t, h.Check())
	require.EqualValues(t, 1, b.invalidQueries.Load(), "actual prefix released-invalid terminal completed")
	beforeLegacy, err := h.D1OriginalLegacyForTest()
	require.NoError(t, err)
	beforeWeb := h.OriginalVersion()
	completed := make(chan error, 1)
	go func() { completed <- h.Complete() }()
	select {
	case <-b.endEntered:
	case err := <-completed:
		t.Fatalf("completion stopped before final actual fresh commit: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("final actual fresh commit did not enter")
	}
	require.EqualValues(t, 2, b.invalidQueries.Load())
	releaseFork, err := h.LockD1ActualForkForTest()
	require.NoError(t, err)
	defer releaseFork()
	t.Cleanup(releaseFork)
	b.unblockEnd()
	waitN1Signal(t, h.CleanupDone())
	require.True(t, h.Released())
	require.Zero(t, pool.Stats().InUse)
	// Channels above establish final fresh release. Observe the genuine mutex
	// wait after the earlier base.Err check; no fake callback marks progress.
	deadline := time.After(500 * time.Millisecond)
	for {
		stack := make([]byte, 1<<20)
		n := runtime.Stack(stack, true)
		if strings.Contains(string(stack[:n]), "(*NativeDefaultLegacyObservationBinding).D1CopyFootprint") {
			break
		}
		select {
		case err := <-completed:
			t.Fatalf("completion bypassed the real held fork mutex: %v", err)
		case <-deadline:
			t.Fatal("did not observe actual final copy-footprint mutex wait")
		default:
			runtime.Gosched()
		}
	}
	require.NoError(t, h.D1ParentErrorForTest())
	beforeQueries := b.queries.Load()
	h.CancelD1ParentForTest()
	require.ErrorIs(t, h.D1ParentErrorForTest(), context.Canceled)
	releaseFork()
	select {
	case err := <-completed:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("canceled merge admission did not release data-owner locks")
	}
	afterLegacy, err := h.D1OriginalLegacyForTest()
	require.NoError(t, err)
	require.Equal(t, beforeLegacy, afterLegacy, "original real Legacy observations remain untouched")
	require.Equal(t, beforeWeb, h.OriginalVersion())
	require.Zero(t, h.OriginalObservedCount())
	require.Equal(t, beforeQueries, b.queries.Load(), "no SQL after canceled final merge admission")
	require.True(t, h.Released())
	require.Zero(t, pool.Stats().InUse)
	require.Error(t, h.Complete())
}
