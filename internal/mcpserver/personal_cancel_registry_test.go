package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPersonalCancelIDExactTypeAndValue(t *testing.T) {
	groups := [][]string{
		{`0`, `-0`, `0.000e9999`},
		{`1`, `1.00`, `0.1e1`, `100e-2`},
		{`"0"`, `"\u0030"`},
		{`9007199254740993`, `90071992547409930e-1`},
		{`1e999999999999999999999`, `10e999999999999999999998`},
	}
	keys := map[personalCancelID]bool{}
	for _, group := range groups {
		first, valid := parsePersonalCancelID(json.RawMessage(group[0]))
		require.True(t, valid)
		require.False(t, keys[first], "distinct ID types/values must not alias")
		keys[first] = true
		for _, raw := range group {
			id, ok := parsePersonalCancelID(json.RawMessage(raw))
			require.True(t, ok)
			require.Equal(t, first, id)
		}
	}
	left, _ := parsePersonalCancelID(json.RawMessage(`9007199254740992`))
	right, _ := parsePersonalCancelID(json.RawMessage(`9007199254740993`))
	require.NotEqual(t, left, right)
	for _, raw := range []string{`null`, `true`, `[]`, `{}`, `1 2`, `01`, `"unterminated`} {
		_, ok := parsePersonalCancelID(json.RawMessage(raw))
		require.False(t, ok)
	}
	// No power-of-ten allocation: exponent text stays linear in input length.
	id, ok := parsePersonalCancelID(json.RawMessage("1e" + strings.Repeat("9", 8192)))
	require.True(t, ok)
	require.LessOrEqual(t, len(id.value), 8200)
}

func TestPersonalCancelRegistryAmbiguityActorTypeAndGeneration(t *testing.T) {
	r := newPersonalCancelRegistry(func() int { return 4 })
	key := personalCancelKey{
		personalCancelActor{kind: "web_user", user: "synthetic-a", keyID: 1},
		personalCancelID{'n', "0e0"},
	}
	first, err := r.register(&key, nil, func() {})
	require.NoError(t, err)
	second, err := r.register(&key, nil, func() {})
	require.NoError(t, err)
	_, outcome := r.lookup(key)
	require.Equal(t, "ambiguous", outcome)
	other := key
	other.actor.user = "synthetic-b"
	_, outcome = r.lookup(other)
	require.Equal(t, "unknown", outcome)
	other = key
	other.actor.keyID = 2
	_, outcome = r.lookup(other)
	require.Equal(t, "unknown", outcome)
	other = key
	other.id = personalCancelID{'s', "0"}
	_, outcome = r.lookup(other)
	require.Equal(t, "unknown", outcome)
	r.release(first)
	selected, outcome := r.lookup(key)
	require.Equal(t, "unique", outcome)
	require.Same(t, second, selected)
	r.release(first) // An old cleanup cannot delete a different live generation.
	selected, outcome = r.lookup(key)
	require.Equal(t, "unique", outcome)
	require.Same(t, second, selected)
	r.release(second)
	third, err := r.register(&key, nil, func() {})
	require.NoError(t, err)
	require.NotEqual(t, second.ticket, third.ticket)
	r.release(second)
	selected, outcome = r.lookup(key)
	require.Equal(t, "unique", outcome)
	require.Same(t, third, selected)
	r.release(third)
	require.Empty(t, r.active)
	require.Empty(t, r.buckets)
}

func TestPersonalCancelRegistryBoundedCloseAndDrain(t *testing.T) {
	r := newPersonalCancelRegistry(func() int { return 2 })
	var requests sync.WaitGroup
	entered := make(chan struct{}, 2)
	for range 2 {
		ctx, stop := context.WithCancel(context.Background())
		handle, err := r.register(nil, nil, stop)
		require.NoError(t, err)
		requests.Add(1)
		go func() { defer requests.Done(); entered <- struct{}{}; <-ctx.Done(); r.release(handle) }()
	}
	<-entered
	<-entered
	_, err := r.register(nil, nil, func() {})
	require.ErrorIs(t, err, errPersonalCancelBinding)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.NoError(t, r.close(ctx))
	requests.Wait()
	_, err = r.register(nil, nil, func() {})
	require.ErrorIs(t, err, errPersonalCancelBinding)
	require.Empty(t, r.active)
	require.Empty(t, r.buckets)
}

func TestPersonalCancelRegistryConcurrentReleaseAndLookup(t *testing.T) {
	r := newPersonalCancelRegistry(func() int { return 8 })
	key := personalCancelKey{
		personalCancelActor{kind: "web_user", user: "synthetic", keyID: 1},
		personalCancelID{'n', "1e0"},
	}
	var group sync.WaitGroup
	for range 8 {
		group.Add(1)
		go func() {
			defer group.Done()
			for range 25 {
				handle, err := r.register(&key, nil, func() {})
				if err != nil {
					continue
				}
				_, _ = r.lookup(key)
				r.release(handle)
				r.release(handle)
			}
		}()
	}
	group.Wait()
	require.Empty(t, r.active)
	require.Empty(t, r.buckets)
}

func TestPersonalCancelRegistryOwnsKeyAndRetainsSelectedGeneration(t *testing.T) {
	r := newPersonalCancelRegistry(func() int { return 2 })
	key := personalCancelKey{personalCancelActor{kind: "web_user", user: "synthetic", keyID: 1}, personalCancelID{'n', "0e0"}}
	original := key
	first, err := r.register(&key, nil, func() {})
	require.NoError(t, err)
	key.actor.user = "changed-caller-copy"
	selected, status := r.lookup(original)
	require.Equal(t, "unique", status)
	require.Same(t, first, selected)
	r.release(first)
	second, err := r.register(&original, nil, func() {})
	require.NoError(t, err)
	require.NotEqual(t, selected.ticket, second.ticket, "a previously selected cancellation cannot retarget ID reuse")
	r.release(selected)
	remaining, status := r.lookup(original)
	require.Equal(t, "unique", status)
	require.Same(t, second, remaining)
	r.release(second)
}

func TestPersonalCancelRegistryCloseDoesNotFalselyDiscardPendingWork(t *testing.T) {
	r := newPersonalCancelRegistry(func() int { return 1 })
	handle, err := r.register(nil, nil, func() {})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, r.close(ctx), context.DeadlineExceeded)
	require.Len(t, r.active, 1, "a worker that has not exited must remain owned")
	_, err = r.register(nil, nil, func() {})
	require.ErrorIs(t, err, errPersonalCancelBinding)
	r.release(handle)
	require.NoError(t, r.close(context.Background()))
	require.Empty(t, r.active)
}
