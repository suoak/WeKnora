package synthesistiming

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSynthesisTimingControlledClockAndUnfinished(t *testing.T) {
	now := time.Unix(100, 0)
	ctx, c := begin(context.Background(), func() time.Time { return now })
	outer := Start(ctx, Publication)
	now = now.Add(3 * time.Millisecond)
	inner := Start(ctx, LiveProof)
	now = now.Add(7 * time.Millisecond)
	inner.End(errors.New("private diagnostic must never be retained"))
	Observe(ctx, FirstGuardContent)
	Observe(ctx, FirstGuardContent)
	now = now.Add(2 * time.Millisecond)
	outer.End(nil)
	late := Start(ctx, GuardReceive)
	fields := c.Close(true, false)
	require.Equal(t, int64(12*time.Millisecond), fields["publication_total_ns"])
	require.Equal(t, int64(7*time.Millisecond), fields["live_proof_total_ns"])
	require.Equal(t, int64(1), fields["live_proof_failed"])
	require.Equal(t, int64(10*time.Millisecond), fields["first_guard_content_ns"])
	require.Equal(t, int64(1), fields["guard_receive_unfinished"])
	require.Equal(t, false, fields["timing_complete"])
	require.Equal(t, true, fields["durations_overlap"])
	now = now.Add(time.Hour)
	late.End(nil)
	Start(ctx, Append).End(nil)
	// The published scalar snapshot is detached, including from late work.
	require.Equal(t, int64(0), fields["guard_receive_finished"])
	require.Equal(t, int64(0), fields["append_started"])
	for key, value := range fields {
		switch value.(type) {
		case int, int64, bool:
		default:
			t.Fatalf("non-scalar diagnostic field %s", key)
		}
	}
}

func TestSynthesisTimingIsolationConcurrentAndOrdinary(t *testing.T) {
	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{name: "absent_context"},
		{name: "ordinary_context", ctx: context.Background()},
	} {
		t.Run(tc.name, func(_ *testing.T) {
			Start(tc.ctx, ChatStream).End(nil)
			Observe(tc.ctx, FirstGuardFrame)
		})
	}
	root := context.Background()
	Start(root, ChatStream).End(nil)
	Observe(root, FirstGuardContent)
	ctx, a := Begin(root)
	other, b := Begin(ctx)
	var workers sync.WaitGroup
	for range 20 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for range 10 {
				Start(ctx, GuardValidateFrame).End(nil)
				Observe(ctx, FirstGuardFrame)
			}
		}()
	}
	Start(other, ChatStream).End(nil)
	workers.Wait()
	fa, fb := a.Close(false, true), b.Close(false, false)
	require.Equal(t, int64(200), fa["guard_validate_frame_finished"])
	require.Equal(t, int64(0), fa["chat_stream_started"])
	require.Equal(t, int64(0), fb["guard_validate_frame_started"])
	require.Equal(t, int64(1), fb["chat_stream_finished"])
	require.Equal(t, true, fa["timing_complete"])
}
