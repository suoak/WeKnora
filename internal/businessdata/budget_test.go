package businessdata

import (
	"context"
	"errors"
	"testing"
	"time"
)

var testNow = time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)

func fixedNow() time.Time { return testNow }

func TestBudgetServerTimeoutRules(t *testing.T) {
	// 5-second attempt, just started: remaining 5s => clamped to 5000ms.
	b := NewAttemptBudget(testNow, 5)
	if ms, err := b.ServerTimeoutMillis(testNow); err != nil || ms != 5000 {
		t.Fatalf("expected 5000, got %d (%v)", ms, err)
	}
	// 2s attempt: remaining 2000ms => 2000.
	b2 := NewAttemptBudget(testNow, 2)
	if ms, err := b2.ServerTimeoutMillis(testNow); err != nil || ms != 2000 {
		t.Fatalf("expected 2000, got %d (%v)", ms, err)
	}
	// Remaining 1500ms after 500ms => floor 1500.
	if ms, err := b2.ServerTimeoutMillis(testNow.Add(500 * time.Millisecond)); err != nil || ms != 1500 {
		t.Fatalf("expected 1500, got %d (%v)", ms, err)
	}
	// Remaining 199ms: must refuse with TIMED_OUT, never dispatch zero SQL.
	if ms, err := b2.ServerTimeoutMillis(testNow.Add(1801 * time.Millisecond)); CodeOf(err) != CodeTimedOut || ms != 0 {
		t.Fatalf("remaining 199ms expected TIMED_OUT/0, got %d/%v", ms, err)
	}
	// Remaining exactly 200ms => floor 200ms, allowed.
	if ms, err := b2.ServerTimeoutMillis(testNow.Add(1800 * time.Millisecond)); err != nil || ms != 200 {
		t.Fatalf("remaining 200ms expected 200, got %d/%v", ms, err)
	}
	// Expired budget: TIMED_OUT.
	if ms, err := b2.ServerTimeoutMillis(testNow.Add(2 * time.Second)); CodeOf(err) != CodeTimedOut || ms != 0 {
		t.Fatalf("expired expected TIMED_OUT/0, got %d/%v", ms, err)
	}
	// Non-positive timeout normalizes to the default 5-second attempt.
	b3 := NewAttemptBudget(testNow, 0)
	if b3.Total != 5*time.Second {
		t.Fatalf("default attempt total = %v", b3.Total)
	}
	// Timeout above 5s clamps to 5s; below 1s clamps to 1s.
	if NewAttemptBudget(testNow, 30).Total != 5*time.Second {
		t.Fatalf("high timeout not clamped")
	}
	if NewAttemptBudget(testNow, 0).Total != 5*time.Second {
		t.Fatalf("zero timeout should use default")
	}
}

func TestBudgetWriteDeadlineAndCheckContext(t *testing.T) {
	b := NewAttemptBudget(testNow, 5)
	// Normal: now+1s.
	dl := b.WriteDeadline(testNow, time.Time{}, time.Time{})
	if !dl.Equal(testNow.Add(time.Second)) {
		t.Fatalf("write deadline = %v", dl)
	}
	// Key expiry earlier than now+1s wins.
	keyExpiry := testNow.Add(300 * time.Millisecond)
	if dl := b.WriteDeadline(testNow, keyExpiry, time.Time{}); !dl.Equal(keyExpiry) {
		t.Fatalf("key expiry should bound write deadline: %v", dl)
	}
	// Grant expiry earlier wins.
	grantExpiry := testNow.Add(100 * time.Millisecond)
	if dl := b.WriteDeadline(testNow, keyExpiry, grantExpiry); !dl.Equal(grantExpiry) {
		t.Fatalf("grant expiry should bound write deadline: %v", dl)
	}
	// Total deadline earlier wins.
	b0 := NewAttemptBudget(testNow, 1)
	if dl := b0.WriteDeadline(testNow, time.Time{}, time.Time{}); !dl.Equal(testNow.Add(time.Second)) {
		t.Fatalf("total deadline should bound write deadline: %v", dl)
	}

	ctx, cancel := context.WithCancel(context.Background())
	if err := b.CheckContext(ctx, testNow); err != nil {
		t.Fatalf("live context should pass: %v", err)
	}
	cancel()
	if err := b.CheckContext(ctx, testNow); CodeOf(err) != CodeCanceled {
		t.Fatalf("canceled context => CANCELED, got %v", err)
	}
	// Expired context deadline => TIMED_OUT.
	ctx2, cancel2 := context.WithDeadline(context.Background(), time.Now().Add(-time.Millisecond))
	defer cancel2()
	if err := b.CheckContext(ctx2, testNow); CodeOf(err) != CodeTimedOut {
		t.Fatalf("expired context deadline => TIMED_OUT, got %v", err)
	}
	// Shared attempt deadline expired even with live context => TIMED_OUT.
	if err := b.CheckContext(context.Background(), testNow.Add(6*time.Second)); CodeOf(err) != CodeTimedOut {
		t.Fatalf("expired attempt => TIMED_OUT, got %v", err)
	}
}

// fakeSource is an in-memory RowSource for deterministic scan tests.
type fakeSource struct {
	rows       []Row
	idx        int
	err        error
	closeErr   error
	closed     bool
	onNext     func(n int)
	nextCalled int
}

func (f *fakeSource) Next() bool {
	f.nextCalled++
	if f.onNext != nil {
		f.onNext(f.nextCalled)
	}
	if f.idx >= len(f.rows) {
		return false
	}
	f.idx++
	return true
}

func (f *fakeSource) Row() Row {
	if f.idx == 0 || f.idx > len(f.rows) {
		return nil
	}
	return f.rows[f.idx-1]
}

func (f *fakeSource) Err() error   { return f.err }
func (f *fakeSource) Close() error { f.closed = true; return f.closeErr }

func testColumns() []CompiledColumn {
	return []CompiledColumn{
		{FieldID: "id", Type: TypeBigInt, Encoding: EncodingString},
		{FieldID: "label", Type: TypeVarchar, Encoding: EncodingString},
	}
}

func makeRows(n int) []Row {
	rows := make([]Row, n)
	for i := range rows {
		rows[i] = Row{int64(i + 1), "row-" + string(rune('a'+i%26))}
	}
	return rows
}

func TestScanRowsLimitAndExtraObservation(t *testing.T) {
	// Exactly limit rows: has_more false, observed == limit.
	for _, tc := range []struct {
		rows     int
		limit    int
		wantRows int
		wantMore bool
		wantObs  int
	}{
		{0, 10, 0, false, 0},
		{5, 10, 5, false, 5},
		{10, 10, 10, false, 10},
		{11, 10, 10, true, 11},
		{1001, 1000, 1000, true, 1001},
		{1000, 1000, 1000, false, 1000},
	} {
		src := &fakeSource{rows: makeRows(tc.rows)}
		budget := NewAttemptBudget(testNow, 5)
		res, err := ScanRows(context.Background(), budget, fixedNow, src, testColumns(), tc.limit, 1000)
		if err != nil {
			t.Fatalf("rows=%d limit=%d: %v", tc.rows, tc.limit, err)
		}
		if len(res.Rows) != tc.wantRows || res.ObservedRows != tc.wantObs || res.HasMore != tc.wantMore {
			t.Errorf("rows=%d limit=%d: got len=%d observed=%d more=%v",
				tc.rows, tc.limit, len(res.Rows), res.ObservedRows, res.HasMore)
		}
		if !src.closed {
			t.Errorf("source not closed")
		}
	}
	// Limit exceeding max rows is clamped to the maximum, never above 1000.
	src := &fakeSource{rows: makeRows(1200)}
	res, err := ScanRows(context.Background(), NewAttemptBudget(testNow, 5), fixedNow, src, testColumns(), 5000, 1000)
	if err != nil {
		t.Fatalf("clamped scan: %v", err)
	}
	if len(res.Rows) != 1000 || !res.HasMore || res.ObservedRows != 1001 {
		t.Fatalf("clamped scan unexpected: len=%d more=%v obs=%d", len(res.Rows), res.HasMore, res.ObservedRows)
	}
	// Invalid non-positive limit rejected.
	src2 := &fakeSource{rows: makeRows(1)}
	budget := NewAttemptBudget(testNow, 5)
	_, scanErr := ScanRows(context.Background(), budget, fixedNow, src2, testColumns(), 0, 1000)
	if CodeOf(scanErr) != CodeInvalidArguments {
		t.Fatalf("zero limit should be invalid, got %v", err)
	}
}

func TestScanRowsCancellationAndErrorsDiscardBuffer(t *testing.T) {
	// Cancel mid-scan: already-buffered rows must be discarded, source closed.
	ctx, cancel := context.WithCancel(context.Background())
	src := &fakeSource{rows: makeRows(50), onNext: func(n int) {
		if n == 5 {
			cancel()
		}
	}}
	res, err := ScanRows(ctx, NewAttemptBudget(testNow, 5), fixedNow, src, testColumns(), 10, 1000)
	if CodeOf(err) != CodeCanceled {
		t.Fatalf("mid-scan cancel must return CANCELED, got %v", err)
	}
	if len(res.Rows) != 0 || res.ObservedRows != 0 || res.HasMore {
		t.Fatalf("canceled scan leaked partial rows: %+v", res)
	}
	if !src.closed {
		t.Fatalf("source not closed after cancel")
	}

	// Deadline expiry mid-scan: TIMED_OUT and discarded buffer.
	now := testNow
	clock := func() time.Time { return now }
	src2 := &fakeSource{rows: makeRows(50), onNext: func(n int) {
		if n == 3 {
			now = now.Add(6 * time.Second)
		}
	}}
	res2, err := ScanRows(context.Background(), NewAttemptBudget(testNow, 5), clock, src2, testColumns(), 10, 1000)
	if CodeOf(err) != CodeTimedOut {
		t.Fatalf("deadline expiry must return TIMED_OUT, got %v", err)
	}
	if len(res2.Rows) != 0 || res2.ObservedRows != 0 {
		t.Fatalf("timed-out scan leaked partial rows: %+v", res2)
	}

	// Source error at the end: SOURCE_UNAVAILABLE, buffer discarded.
	src3 := &fakeSource{rows: makeRows(5), err: errors.New("driver internal detail")}
	res3, err := ScanRows(context.Background(), NewAttemptBudget(testNow, 5), fixedNow, src3, testColumns(), 10, 1000)
	if CodeOf(err) != CodeSourceUnavailable {
		t.Fatalf("source error must map to SOURCE_UNAVAILABLE, got %v", err)
	}
	if len(res3.Rows) != 0 || res3.ObservedRows != 0 {
		t.Fatalf("source error leaked rows: %+v", res3)
	}
	if err.Error() != "SOURCE_UNAVAILABLE" {
		t.Fatalf("driver detail leaked into error: %q", err.Error())
	}
	// Row width mismatch: OUTPUT_ENCODING_ERROR, buffer discarded.
	src4 := &fakeSource{rows: []Row{{int64(1)}, {int64(2), "ok"}}}
	res4, err := ScanRows(context.Background(), NewAttemptBudget(testNow, 5), fixedNow, src4, testColumns(), 10, 1000)
	if CodeOf(err) != CodeOutputEncodingError || len(res4.Rows) != 0 {
		t.Fatalf("row width mismatch: got %v / %+v", err, res4)
	}
	// Already-expired budget: zero rows consumed, source closed.
	src5 := &fakeSource{rows: makeRows(10)}
	bExpired := NewAttemptBudget(testNow, 1)
	expiredClock := func() time.Time { return testNow.Add(2 * time.Second) }
	_, expiredErr := ScanRows(context.Background(), bExpired, expiredClock, src5, testColumns(), 10, 1000)
	if CodeOf(expiredErr) != CodeTimedOut {
		t.Fatalf("expired budget must return TIMED_OUT, got %v", expiredErr)
	}
	if src5.nextCalled != 0 {
		t.Fatalf("expired budget consumed rows: %d", src5.nextCalled)
	}
	if !src5.closed {
		t.Fatalf("expired budget did not close source")
	}
	// Nil source fails closed.
	budget := NewAttemptBudget(testNow, 5)
	_, nilErr := ScanRows(context.Background(), budget, fixedNow, nil, testColumns(), 10, 1000)
	if CodeOf(nilErr) != CodeSourceUnavailable {
		t.Fatalf("nil source must fail SOURCE_UNAVAILABLE, got %v", nilErr)
	}
	// Rows are detached copies: mutating the returned rows must not alias
	// the source's backing slice.
	backing := [][]any{{int64(1), "a"}, {int64(2), "b"}}
	srcRows := []Row{backing[0], backing[1]}
	src6 := &fakeSource{rows: srcRows}
	budget = NewAttemptBudget(testNow, 5)
	res6, err := ScanRows(context.Background(), budget, fixedNow, src6, testColumns(), 10, 1000)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	res6.Rows[0][1] = "mutated"
	if backing[0][1] != "a" {
		t.Fatalf("scan result aliases source row")
	}
}
