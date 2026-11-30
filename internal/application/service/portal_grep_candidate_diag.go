//go:build portal_grep_candidate_diag

package service

import (
	"context"
	"database/sql/driver"
	"sync"

	"github.com/jackc/pgx/v5/pgconn"
)

type grepBranch uint8

const (
	grepSearchContext grepBranch = iota + 1
	grepTargetRevalidate
	grepRetrievalGuard
	grepRetrievalError
	grepCandidateGate
	grepDocument
	grepPublishedContext
	grepChunkRead
	grepCanonicalGate
	grepSanitize
	grepGroupContext
	grepBatchBackend
	grepSplitContext
	grepSplitBackend
	grepBatchCandidateGate
)

type grepErrorKind uint8

const (
	grepOpaque grepErrorKind = iota
	grepDeadline
	grepCanceled
	grepBadConnection
	grepTypedSQL
)

type grepContextState uint8

const (
	grepContextLive grepContextState = iota
	grepContextDeadline
	grepContextCanceled
)

type grepSQLState uint8

const (
	grepSQLUnknown grepSQLState = iota
	grepSQL57014
	grepSQL25P02
	grepSQL40001
	grepSQL40P01
	grepSQL08006
	grepSQLOther
)

type grepEvent struct {
	Branch   grepBranch
	Error    grepErrorKind
	Context  grepContextState
	SQLState grepSQLState
}
type grepSink struct {
	mu     sync.Mutex
	first  grepEvent
	counts [16]uint64
}
type grepSinkKey struct{}

func withGrepSink(ctx context.Context) (context.Context, *grepSink) {
	s := &grepSink{}
	return context.WithValue(ctx, grepSinkKey{}, s), s
}
func (s *grepSink) snapshot() (grepEvent, [16]uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.first, s.counts
}

// The first observation is scheduling-dependent; it is not errgroup's winner.
// No Error(), query, object identity, message or SQL is retained.
func grepObserve(ctx context.Context, branch grepBranch, err error) {
	s, _ := ctx.Value(grepSinkKey{}).(*grepSink)
	if s == nil {
		return
	}
	if err == nil {
		return
	}
	event := grepEvent{Branch: branch}
	// These RHS values have known comparable concrete types. Interface equality
	// first compares dynamic types: a slice/map-backed custom error has a different
	// type and is never compared as a value. No user-defined method is dispatched.
	switch err {
	case context.DeadlineExceeded:
		event.Error = grepDeadline
	case context.Canceled:
		event.Error = grepCanceled
	case driver.ErrBadConn:
		event.Error = grepBadConnection
	default:
		// Deliberately do not inspect wrapped/custom errors or call SQLState().
		if state, ok := err.(*pgconn.PgError); ok && state != nil {
			event.Error = grepTypedSQL
			switch state.Code {
			case "57014":
				event.SQLState = grepSQL57014
			case "25P02":
				event.SQLState = grepSQL25P02
			case "40001":
				event.SQLState = grepSQL40001
			case "40P01":
				event.SQLState = grepSQL40P01
			case "08006":
				event.SQLState = grepSQL08006
			default:
				event.SQLState = grepSQLOther
			}
		}
	}
	switch ctx.Err() {
	case context.DeadlineExceeded:
		event.Context = grepContextDeadline
	case context.Canceled:
		event.Context = grepContextCanceled
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.first.Branch == 0 {
		s.first = event
	}
	if int(branch) < len(s.counts) {
		s.counts[branch]++
	}
}
