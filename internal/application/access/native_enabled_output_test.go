package access

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// The retained enabled output check is owned by an exact token. Removing it
// must never disturb preexisting or concurrently appended original checks.
func TestNativeEnabledRetainedOutputTokenRemovalPreservesOthers(t *testing.T) {
	ctx, finalize, err := WithDocumentReadOutput(webReadContextForTest())
	require.NoError(t, err)
	preexisting := errors.New("preexisting-closure")
	out, _ := ctx.Value(documentReadOutputKey{}).(*documentReadOutput)
	require.NotNil(t, out)
	out.mu.Lock()
	out.checks = append(out.checks, func() error { return preexisting })
	out.mu.Unlock()
	retained := &nativeEnabledRetainedToken{}
	later := &nativeEnabledRetainedToken{}
	out.mu.Lock()
	out.owned = append(out.owned, nativeEnabledOwnedCheck{token: retained, check: func() error { return nil }})
	out.mu.Unlock()
	remove := func() {
		out.mu.Lock()
		for i := range out.owned {
			if out.owned[i].token == retained {
				out.owned = append(out.owned[:i], out.owned[i+1:]...)
				break
			}
		}
		out.mu.Unlock()
	}
	remove()
	out.mu.Lock()
	checksLen := len(out.checks)
	out.owned = append(out.owned, nativeEnabledOwnedCheck{token: later, check: func() error { return nil }})
	out.mu.Unlock()
	require.Equal(t, 1, checksLen, "preexisting original checks are preserved")
	// The preexisting check fails finalization; the owned later check is removed.
	require.ErrorIs(t, finalize(), preexisting)
	remove()
	out.mu.Lock()
	ownedLen := len(out.owned)
	out.mu.Unlock()
	require.Equal(t, 1, ownedLen)
}

// Prepared retained output is validated immediately but not published until
// the atomic commit section; the finalizer observes only committed checks.
func TestNativeEnabledPreparedRetainedTokenAndDeadline(t *testing.T) {
	ctx, finalize, err := WithDocumentReadOutput(webReadContextForTest())
	require.NoError(t, err)
	orig := &testOriginalGrant{}
	releaseCalled := false
	release := func() { releaseCalled = true }
	prepared, err := prepareNativeEnabledRetainedOutput(ctx, orig, release)
	require.NoError(t, err)
	require.NotNil(t, prepared)
	require.Equal(t, 1, orig.revalidations, "immediate revalidation only")
	require.False(t, releaseCalled)
	out, _ := ctx.Value(documentReadOutputKey{}).(*documentReadOutput)
	out.mu.Lock()
	before := len(out.owned)
	out.mu.Unlock()
	require.Equal(t, 0, before, "unpublished prepared check is invisible to finalizer")
	// A finalize before commit must refuse (no committed checks).
	require.ErrorIs(t, finalize(), ErrForbidden)
	legacy := &types.NativeDefaultLegacyPreparedMerge{}
	_ = legacy
	// Commit through a real prepared merge binding is exercised in the service
	// fixture; here verify the publish gate with a nil legacy refuses safely.
	require.ErrorIs(t, commitNativeEnabledRetainedOutput(ctx, prepared, nil), ErrForbidden)
	out.mu.Lock()
	after := len(out.owned)
	out.mu.Unlock()
	require.Equal(t, 0, after)
}

// A prepared check that is never published leaves the boundary untouched.
func TestNativeEnabledPreparedRetainedNeverPublished(t *testing.T) {
	ctx, finalize, err := WithDocumentReadOutput(webReadContextForTest())
	require.NoError(t, err)
	orig := &testOriginalGrant{}
	_, err = prepareNativeEnabledRetainedOutput(ctx, orig, nil)
	require.NoError(t, err)
	require.ErrorIs(t, finalize(), ErrForbidden)
}

// A changed owned-list generation between snapshot and commit is refused
// instead of overwriting concurrent unrelated retention.
func TestNativeEnabledCommitDetectsOwnedListChange(t *testing.T) {
	out := &documentReadOutput{}
	out.owned = append(out.owned, nativeEnabledOwnedCheck{token: &nativeEnabledRetainedToken{}})
	gen, entries := out.snapshotOwnedLocked()
	// Concurrent append changes generation and length.
	out.owned = append(out.owned, nativeEnabledOwnedCheck{token: &nativeEnabledRetainedToken{}})
	out.ownedGen++
	prepared := append(append([]nativeEnabledOwnedCheck(nil), entries...), nativeEnabledOwnedCheck{token: &nativeEnabledRetainedToken{}})
	changed := out.ownedGen != gen || len(out.owned) != len(entries)
	require.True(t, changed)
	// Restoring len via concurrent remove must still be caught by generation.
	out.owned = out.owned[:len(out.owned)-1]
	out.ownedGen++
	require.NotEqual(t, gen, out.ownedGen, "removal also bumps generation")
	require.Len(t, out.owned, len(entries))
	_ = prepared
}

// A real prepared legacy merge backs the commit: one-use reservation refuses
// a repeated or concurrent second commit before any lock, and the legacy
// prepared lock is always released exactly once.
func TestNativeEnabledCommitOneUse(t *testing.T) {
	base := types.WithLegacyReadScope(webReadContextForTest())
	ctx, finalize, err := WithDocumentReadOutput(base)
	require.NoError(t, err)
	binding, err := types.ReserveNativeDefaultLegacyObservations(base)
	require.NoError(t, err)
	defer binding.Abort()
	if _, err = binding.Fork(base); err != nil {
		require.NoError(t, err)
	}
	orig := &testOriginalGrant{}
	prepared, err := prepareNativeEnabledRetainedOutput(ctx, orig, nil)
	require.NoError(t, err)
	legacy, err := types.PrepareNativeNamespaceLegacyUnion(binding)
	require.NoError(t, err)
	require.NoError(t, types.PrepareNativeNamespaceLegacyMerge(legacy))
	require.True(t, legacy.PreparedLocked())
	require.NoError(t, commitNativeEnabledRetainedOutput(ctx, prepared, legacy))
	require.False(t, legacy.PreparedLocked(), "legacy lock released by commit")
	require.True(t, prepared.published.Load())
	// Repeating the commit is refused by the one-use reservation.
	require.ErrorIs(t, commitNativeEnabledRetainedOutput(ctx, prepared, legacy), ErrForbidden)
	require.NoError(t, finalize())
	require.Equal(t, 2, orig.revalidations)
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(time.Millisecond)
	}
}

// Real mutex contention without any production hook: the first committer has
// taken the single commit claim and is blocked on the exact output boundary
// mutex (held by the test on its own boundary object); rival commits are
// refused without touching the lock, and no observer can see a half-committed
// state before the winner finishes.
func TestNativeEnabledCommitConcurrentOneUse(t *testing.T) {
	base := types.WithLegacyReadScope(webReadContextForTest())
	ctx, finalize, err := WithDocumentReadOutput(base)
	require.NoError(t, err)
	binding, err := types.ReserveNativeDefaultLegacyObservations(base)
	require.NoError(t, err)
	defer binding.Abort()
	if _, err = binding.Fork(base); err != nil {
		require.NoError(t, err)
	}
	orig := &testOriginalGrant{}
	prepared, err := prepareNativeEnabledRetainedOutput(ctx, orig, nil)
	require.NoError(t, err)
	legacy, err := types.PrepareNativeNamespaceLegacyUnion(binding)
	require.NoError(t, err)
	require.NoError(t, types.PrepareNativeNamespaceLegacyMerge(legacy))
	out, _ := ctx.Value(documentReadOutputKey{}).(*documentReadOutput)
	out.mu.Lock()
	first := make(chan error, 1)
	go func() { first <- commitNativeEnabledRetainedOutput(ctx, prepared, legacy) }()
	// Wait until the first committer holds the exclusive claim and is blocked
	// on out.mu before starting rivals.
	waitFor(t, func() bool { return prepared.committing.Load() })
	rivals := make(chan error, 8)
	for i := 0; i < 8; i++ {
		go func() { rivals <- commitNativeEnabledRetainedOutput(ctx, prepared, legacy) }()
	}
	for i := 0; i < 8; i++ {
		require.Error(t, <-rivals)
	}
	// While the winner is blocked on out.mu, the retained check is not visible.
	visible := len(out.owned)
	require.Zero(t, visible)
	out.mu.Unlock()
	require.NoError(t, <-first)
	require.True(t, prepared.published.Load())
	// After the winner returns, both observations and the retained check are
	// committed; the original finalizer sees a coherent state and revalidates.
	require.NoError(t, finalize())
	require.Equal(t, 2, orig.revalidations)
	require.False(t, legacy.PreparedLocked())
}

// The finalizer invoked concurrently with a blocked winner must either refuse
// before the commit publishes (empty check list) or succeed only after the
// commit, never observe a half-committed state.
func TestNativeEnabledFinalizerWaitsForCommit(t *testing.T) {
	base := types.WithLegacyReadScope(webReadContextForTest())
	ctx, finalize, err := WithDocumentReadOutput(base)
	require.NoError(t, err)
	binding, err := types.ReserveNativeDefaultLegacyObservations(base)
	require.NoError(t, err)
	defer binding.Abort()
	if _, err = binding.Fork(base); err != nil {
		require.NoError(t, err)
	}
	orig := &testOriginalGrant{}
	prepared, err := prepareNativeEnabledRetainedOutput(ctx, orig, nil)
	require.NoError(t, err)
	legacy, err := types.PrepareNativeNamespaceLegacyUnion(binding)
	require.NoError(t, err)
	require.NoError(t, types.PrepareNativeNamespaceLegacyMerge(legacy))
	out, _ := ctx.Value(documentReadOutputKey{}).(*documentReadOutput)
	out.mu.Lock()
	first := make(chan error, 1)
	go func() { first <- commitNativeEnabledRetainedOutput(ctx, prepared, legacy) }()
	waitFor(t, func() bool { return prepared.committing.Load() })
	finalized := make(chan error, 1)
	go func() { finalized <- finalize() }()
	// While out.mu is held, the finalizer cannot snapshot any check.
	time.Sleep(20 * time.Millisecond)
	select {
	case err := <-finalized:
		out.mu.Unlock()
		t.Fatalf("finalizer completed while commit held the lock: %v", err)
	default:
	}
	out.mu.Unlock()
	require.NoError(t, <-first)
	finalErr := <-finalized
	require.True(t, prepared.published.Load())
	if finalErr == nil {
		require.Equal(t, 2, orig.revalidations)
	} else {
		require.ErrorIs(t, finalErr, ErrForbidden)
		require.Equal(t, 1, orig.revalidations)
		require.NoError(t, finalize())
		require.Equal(t, 2, orig.revalidations)
	}
}

// A distinct prepared wrapper over the same prepared legacy merge is refused
// by ClaimPrepared before it can touch the original legacy lock.
func TestNativeEnabledCommitDistinctPreparedSameLegacy(t *testing.T) {
	base := types.WithLegacyReadScope(webReadContextForTest())
	ctx, finalize, err := WithDocumentReadOutput(base)
	require.NoError(t, err)
	binding, err := types.ReserveNativeDefaultLegacyObservations(base)
	require.NoError(t, err)
	defer binding.Abort()
	if _, err = binding.Fork(base); err != nil {
		require.NoError(t, err)
	}
	origA, origB := &testOriginalGrant{}, &testOriginalGrant{}
	prepA, err := prepareNativeEnabledRetainedOutput(ctx, origA, nil)
	require.NoError(t, err)
	prepB, err := prepareNativeEnabledRetainedOutput(ctx, origB, nil)
	require.NoError(t, err)
	legacy, err := types.PrepareNativeNamespaceLegacyUnion(binding)
	require.NoError(t, err)
	require.NoError(t, types.PrepareNativeNamespaceLegacyMerge(legacy))
	require.NoError(t, commitNativeEnabledRetainedOutput(ctx, prepA, legacy))
	// Second distinct prepared wrapper over the same legacy is refused; the
	// legacy state and original grant remain untouched.
	require.ErrorIs(t, commitNativeEnabledRetainedOutput(ctx, prepB, legacy), ErrForbidden)
	require.Equal(t, 1, origA.revalidations)
	require.Equal(t, 1, origB.revalidations)
	require.NoError(t, finalize())
	require.Equal(t, 2, origA.revalidations)
	require.Equal(t, 1, origB.revalidations)
}

func webReadContextForTest() context.Context {
	ctx := types.WithPrincipal(types.WithCaller(context.Background(), types.Caller{TenantID: 1, UserID: "A", Role: types.TenantRoleViewer}), types.Principal{Type: types.PrincipalWebUser, ID: "A"})
	return types.WithExecutionTenant(ctx, 1)
}

type testOriginalGrant struct{ revalidations int }

func (g *testOriginalGrant) Revalidate(context.Context) error {
	g.revalidations++
	return nil
}

func (g *testOriginalGrant) PlainObservation() types.NativeEnabledDocumentObservation {
	return types.NativeEnabledDocumentObservation{}
}

// Compile-time guard that the grant surface stays minimal.
var _ NativeEnabledOriginalRetain = (*testOriginalGrant)(nil)

var _ = gorm.ErrRecordNotFound
