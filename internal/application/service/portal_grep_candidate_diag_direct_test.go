//go:build portal_grep_candidate_diag

package service

import (
	"context"
	"database/sql/driver"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

type grepPoisonError struct{ calls atomic.Int32 }

func (p *grepPoisonError) Error() string    { p.calls.Add(1); return "PRIVATE_POISON" }
func (p *grepPoisonError) Is(error) bool    { p.calls.Add(1); return true }
func (p *grepPoisonError) As(any) bool      { p.calls.Add(1); return true }
func (p *grepPoisonError) Unwrap() error    { p.calls.Add(1); return context.DeadlineExceeded }
func (p *grepPoisonError) SQLState() string { p.calls.Add(1); return "57014" }

type grepSliceError []*atomic.Int32

func (p grepSliceError) touch()           { p[0].Add(1) }
func (p grepSliceError) Error() string    { p.touch(); return "PRIVATE_SLICE" }
func (p grepSliceError) Is(error) bool    { p.touch(); return true }
func (p grepSliceError) As(any) bool      { p.touch(); return true }
func (p grepSliceError) Unwrap() error    { p.touch(); return context.Canceled }
func (p grepSliceError) SQLState() string { p.touch(); return "57014" }

type grepWrappedError struct {
	err   error
	calls *atomic.Int32
}

func (p grepWrappedError) Error() string { p.calls.Add(1); return "PRIVATE_WRAPPED" }
func (p grepWrappedError) Unwrap() error { p.calls.Add(1); return p.err }

func TestGrepDiagnosticDirectErrorsNoCustomMethods(t *testing.T) {
	poison := &grepPoisonError{}
	var sliceCalls, wrapperCalls atomic.Int32
	var typedNil *pgconn.PgError
	wrappedPG := grepWrappedError{err: &pgconn.PgError{Code: "57014"}, calls: &wrapperCalls}
	cases := []struct {
		name string
		err  error
	}{
		{"custom_stateful", poison},
		{"noncomparable_slice", grepSliceError{&sliceCalls}},
		{"wrapped_concrete_pg", wrappedPG},
		{"typed_nil_pg", typedNil},
		{"nil", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			grepObserve(context.Background(), grepRetrievalError, tc.err)
			ctx, sink := withGrepSink(context.Background())
			for i := 0; i < 3; i++ {
				grepObserve(ctx, grepRetrievalError, tc.err)
			}
			first, counts := sink.snapshot()
			if tc.name == "nil" {
				if first != (grepEvent{}) || counts != ([16]uint64{}) {
					t.Fatal("nil error must emit no event")
				}
			} else if first.Error != grepOpaque || first.SQLState != grepSQLUnknown || counts[grepRetrievalError] != 3 {
				t.Fatal("opaque event/count invariant failed")
			}
			if poison.calls.Load() != 0 || sliceCalls.Load() != 0 || wrapperCalls.Load() != 0 {
				t.Fatal("custom error method was invoked")
			}
		})
	}
}
func TestGrepDiagnosticDirectKnownErrorsAndContext(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		kind  grepErrorKind
		state grepSQLState
	}{
		{"deadline", context.DeadlineExceeded, grepDeadline, grepSQLUnknown},
		{"canceled", context.Canceled, grepCanceled, grepSQLUnknown},
		{"badconn", driver.ErrBadConn, grepBadConnection, grepSQLUnknown},
		{"pg", &pgconn.PgError{Code: "57014"}, grepTypedSQL, grepSQL57014},
		{"pg_other", &pgconn.PgError{Code: "PRIVATE_ARBITRARY"}, grepTypedSQL, grepSQLOther},
		{"wrapped_deadline", fmt.Errorf("synthetic: %w", context.DeadlineExceeded), grepOpaque, grepSQLUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, sink := withGrepSink(context.Background())
			grepObserve(ctx, grepRetrievalError, tc.err)
			first, _ := sink.snapshot()
			if first.Error != tc.kind || first.SQLState != tc.state {
				t.Fatal("direct classification invariant failed")
			}
		})
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, expire := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer expire()
	for _, tc := range []struct {
		name string
		ctx  context.Context
		want grepContextState
	}{{"canceled", canceled, grepContextCanceled}, {"deadline", expired, grepContextDeadline}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, sink := withGrepSink(tc.ctx)
			grepObserve(ctx, grepRetrievalError, driver.ErrBadConn)
			first, _ := sink.snapshot()
			if first.Context != tc.want {
				t.Fatal("standard context classification invariant failed")
			}
		})
	}
}
