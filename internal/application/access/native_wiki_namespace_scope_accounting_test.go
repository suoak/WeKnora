package access

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

// Unit lookup/policy instrumentation, not genuine database or transaction proof.
type a1Users struct {
	base  WebUserLookup
	hook  func()
	calls atomic.Int32
}

func (u *a1Users) GetUserByID(ctx context.Context, id string) (*types.User, error) {
	u.calls.Add(1)
	if u.hook != nil {
		u.hook()
	}
	return u.base.GetUserByID(ctx, id)
}

type a1KBLookup struct {
	row   *types.KnowledgeBase
	hook  func(context.Context) error
	calls atomic.Int32
}

func (l *a1KBLookup) GetKnowledgeBaseByIDOnly(ctx context.Context, id string) (*types.KnowledgeBase, error) {
	l.calls.Add(1)
	if l.hook != nil {
		if err := l.hook(ctx); err != nil {
			return nil, err
		}
	}
	if id != l.row.ID {
		return nil, ErrNotFound
	}
	row := *l.row
	return &row, nil
}

func a1Fixture(t *testing.T) (context.Context, *WebKnowledgeReadScope, *a1KBLookup, *a1Users) {
	t.Helper()
	r, users, _, _ := newWebWorkspaceFixture()
	u := &a1Users{base: users}
	r.Users = u
	ctx := webUserContext("user-a", 1, types.TenantRoleAdmin)
	ws, err := r.Resolve(ctx, &types.KnowledgeScope{Mode: types.KnowledgeScopeModeCurrentWorkspace})
	require.NoError(t, err)
	l := &a1KBLookup{row: &types.KnowledgeBase{ID: "a1-kb", TenantID: 1}}
	s, err := NewWebKnowledgeReadScope(ctx, ws, []*types.KnowledgeBase{l.row}, l, nil,
		webGraphDocuments{"a1-doc": {ID: "a1-doc", KnowledgeBaseID: l.row.ID, TenantID: 1}})
	require.NoError(t, err)
	ctx, err = s.Context(ctx)
	require.NoError(t, err)
	u.calls.Store(0)
	l.calls.Store(0)
	return ctx, s, l, u
}

func a1Uses(s *WebKnowledgeReadScope) uint64 {
	s.observedMu.Lock()
	defer s.observedMu.Unlock()
	return s.nativeUses
}

func TestNativeWikiA1ReservedEntryPointsRefuseBeforeLookup(t *testing.T) {
	cases := []string{"loaded", "context", "extract", "ids", "tenant", "kb", "metadata", "documents", "document", "sources", "references", "evidence", "evidence_refs", "history", "snapshot", "output", "graph"}
	for _, name := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, s, l, u := a1Fixture(t)
			r, err := s.tryReserveNativeScope()
			require.NoError(t, err)
			doc := &types.Knowledge{ID: "a1-doc", KnowledgeBaseID: "a1-kb", TenantID: 1}
			switch name {
			case "loaded":
				err = s.checkLoadedKB(ctx, l.row)
			case "context":
				_, err = s.Context(ctx)
			case "extract":
				var strict bool
				_, strict, err = WebKnowledgeReadScopeFromContext(ctx)
				require.True(t, strict)
			case "ids":
				require.Nil(t, s.KnowledgeBaseIDs())
				err = ErrForbidden
			case "tenant":
				require.Zero(t, s.KnowledgeBaseTenant("a1-kb"))
				err = ErrForbidden
			case "kb":
				err = s.CheckKnowledgeBase(ctx, "a1-kb", 1)
			case "metadata":
				_, err = s.SourceMetadata(ctx, "a1-kb")
			case "documents":
				_, err = s.Documents(ctx, "a1-kb", 1)
			case "document":
				err = s.CheckDocument(ctx, doc)
			case "sources":
				err = s.CheckSourceDocuments(ctx, "a1-kb", []string{"a1-doc"})
			case "references":
				err = s.CheckReferences(ctx, types.References{{KnowledgeID: "a1-doc", KnowledgeBaseID: "a1-kb"}})
			case "evidence":
				err = s.CheckEvidence(ctx, true, nil)
			case "evidence_refs":
				err = s.CheckEvidenceReferences(ctx, true, nil, nil)
			case "history":
				err = CheckWebHistoryMessage(ctx, &types.Message{Role: "user"})
			case "snapshot":
				_, err = s.EvidenceSnapshot(ctx)
			case "output":
				err = s.ValidateOutput(ctx)
			case "graph":
				_, err = SearchWebKnowledgeGraph(ctx, &webGraphStore{}, webGraphChunkStore{}, types.NameSpace{KnowledgeBase: "a1-kb"}, nil)
			}
			require.ErrorIs(t, err, ErrForbidden)
			require.Zero(t, u.calls.Load())
			require.Zero(t, l.calls.Load())
			require.Zero(t, a1Uses(s))
			require.ErrorIs(t, r.check(s), ErrForbidden)
			require.ErrorIs(t, r.release(s), ErrForbidden)
			require.ErrorIs(t, s.ValidateOutput(ctx), ErrWebKnowledgeCoverageIncomplete)
		})
	}
}

func TestNativeWikiA1AdmittedNestingAndPublicReentryAreDistinct(t *testing.T) {
	ctx, s, l, u := a1Fixture(t)
	l.hook = func(actual context.Context) error {
		require.Same(t, ctx, actual)
		require.EqualValues(t, 1, a1Uses(s), "internal admitted nesting uses one logical admission")
		_, err := s.tryReserveNativeScope()
		require.ErrorIs(t, err, ErrForbidden)
		u.hook = func() { require.EqualValues(t, 2, a1Uses(s), "external public reentry does not join the private use") }
		_, err = s.Context(ctx)
		u.hook = nil
		require.NoError(t, err)
		require.EqualValues(t, 1, a1Uses(s))
		return nil
	}
	selection, err := s.Documents(ctx, "a1-kb", 1)
	require.NoError(t, err)
	require.Equal(t, WebDocumentsInherit, selection.Mode)
	require.Zero(t, a1Uses(s))
	r, err := s.tryReserveNativeScope()
	require.NoError(t, err)
	require.NoError(t, r.release(s))
}

func TestNativeWikiA1UseReleaseOnErrorCancelAndPanic(t *testing.T) {
	for _, mode := range []string{"error", "cancel", "panic"} {
		t.Run(mode, func(t *testing.T) {
			ctx, s, l, _ := a1Fixture(t)
			cause := errors.New("original A1 lookup failure")
			panicValue := &struct{ value string }{"original panic"}
			if mode == "cancel" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			l.hook = func(ctx context.Context) error {
				if mode == "panic" {
					panic(panicValue)
				}
				if mode == "cancel" {
					return ctx.Err()
				}
				return cause
			}
			if mode == "panic" {
				func() {
					defer func() { require.Same(t, panicValue, recover()) }()
					_ = s.CheckKnowledgeBase(ctx, "a1-kb", 1)
					t.Fatal("panic lost")
				}()
			} else {
				err := s.CheckKnowledgeBase(ctx, "a1-kb", 1)
				if mode == "cancel" {
					require.ErrorIs(t, err, context.Canceled)
				} else {
					require.ErrorIs(t, err, cause)
				}
			}
			require.Zero(t, a1Uses(s))
			r, err := s.tryReserveNativeScope()
			require.NoError(t, err)
			require.NoError(t, r.release(s))
		})
	}
}

func TestNativeWikiA1GraphRegistersBeforeSlotAndReleasesOnCancel(t *testing.T) {
	ctx, s, l, u := a1Fixture(t)
	for i := 0; i < cap(s.graphSlots); i++ {
		s.graphSlots <- struct{}{}
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	u.hook = func() { once.Do(func() { close(entered); <-release }) }
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	t.Cleanup(func() {
		cancel()
		select {
		case <-release:
		default:
			close(release)
		}
	})
	done := make(chan error, 1)
	go func() {
		_, err := SearchWebKnowledgeGraph(ctx, &webGraphStore{}, webGraphChunkStore{}, types.NameSpace{KnowledgeBase: "a1-kb"}, nil)
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("graph revalidation not entered")
	}
	require.EqualValues(t, 1, a1Uses(s), "registration precedes even original accessor revalidation")
	_, err := s.tryReserveNativeScope()
	require.ErrorIs(t, err, ErrForbidden)
	require.Zero(t, l.calls.Load(), "full slot prevents graph namespace/document reads")
	cancel()
	close(release)
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("graph cancellation not released")
	}
	require.Zero(t, a1Uses(s))
	require.Equal(t, cap(s.graphSlots), len(s.graphSlots))
	s.observedMu.Lock()
	incomplete, epoch := s.coverageIncomplete, s.coverageEpoch
	s.observedMu.Unlock()
	require.True(t, incomplete)
	require.Positive(t, epoch)
}

func TestNativeWikiA1ReservationIdentityConflictAndStickyEpoch(t *testing.T) {
	for _, mode := range []string{"clean", "coverage", "observer", "version"} {
		t.Run(mode, func(t *testing.T) {
			ctx, s, _, _ := a1Fixture(t)
			r, err := s.tryReserveNativeScope()
			require.NoError(t, err)
			require.Error(t, (*webScopeReservation)(nil).check(s))
			require.Error(t, r.check(&WebKnowledgeReadScope{}))
			require.Error(t, r.release(&WebKnowledgeReadScope{}))
			_, err = s.tryReserveNativeScope()
			require.Error(t, err)
			require.NoError(t, r.check(s))
			switch mode {
			case "coverage":
				done := make(chan struct{})
				go func() { s.RecordCoverageFailure(); s.RecordCoverageFailure(); close(done) }()
				<-done
			case "observer":
				done := make(chan error, 1)
				go func() {
					done <- s.CheckDocument(ctx, &types.Knowledge{ID: "a1-doc", KnowledgeBaseID: "a1-kb", TenantID: 1})
				}()
				require.ErrorIs(t, <-done, ErrForbidden)
				s.observedMu.Lock()
				require.Empty(t, s.observed)
				s.observedMu.Unlock()
			case "version":
				// Data-only fault injection: no API is allowed to merge observations
				// while reserved. Verify the reservation refuses an internal conflict.
				s.observedMu.Lock()
				s.observationVersion++
				s.observedMu.Unlock()
			}
			if mode == "clean" {
				require.NoError(t, r.release(s))
			} else {
				require.ErrorIs(t, r.check(s), ErrForbidden)
				require.ErrorIs(t, r.release(s), ErrForbidden)
			}
			require.Error(t, r.check(s))
			require.Error(t, r.release(s))
			if mode != "clean" {
				s.observedMu.Lock()
				epoch := s.coverageEpoch
				incomplete := s.coverageIncomplete
				s.observedMu.Unlock()
				require.True(t, incomplete)
				require.Positive(t, epoch)
				s.RecordCoverageFailure()
				s.observedMu.Lock()
				require.Equal(t, epoch+1, s.coverageEpoch)
				s.observedMu.Unlock()
				_, err = s.tryReserveNativeScope()
				require.Error(t, err)
			} else {
				next, err := s.tryReserveNativeScope()
				require.NoError(t, err)
				require.NotSame(t, r, next)
				require.NoError(t, next.release(s))
			}
		})
	}
}

func TestNativeWikiA1WrongStaleUseAndLegacyFallback(t *testing.T) {
	ctx, s, _, _ := a1Fixture(t)
	use, err := s.beginWebScopeUse()
	require.NoError(t, err)
	copied := *use
	require.Error(t, copied.valid(s))
	copied.finish()
	require.EqualValues(t, 1, a1Uses(s), "a copied record cannot release another use")
	require.Error(t, use.valid(&WebKnowledgeReadScope{}))
	require.Error(t, (*webScopeUse)(nil).valid(s))
	_, err = s.tryReserveNativeScope()
	require.Error(t, err)
	use.finish()
	use.finish()
	require.Zero(t, a1Uses(s))
	require.Error(t, use.valid(s))
	require.Error(t, s.checkKnowledgeBaseAdmitted(use, ctx, "a1-kb", 1))
	require.Equal(t, []string{"a1-kb"}, s.KnowledgeBaseIDs())
	require.EqualValues(t, 1, s.KnowledgeBaseTenant("a1-kb"))
	_, strict, err := WebKnowledgeReadScopeFromContext(context.Background())
	require.NoError(t, err)
	require.False(t, strict)
	require.NoError(t, CheckWebHistoryMessage(context.Background(), &types.Message{Role: "user"}))
	_, err = (*WebKnowledgeReadScope)(nil).tryReserveNativeScope()
	require.Error(t, err)
}

func TestNativeWikiA1OutputDetectsCoverageDuringRevalidation(t *testing.T) {
	ctx, s, _, u := a1Fixture(t)
	var once sync.Once
	u.hook = func() { once.Do(func() { s.RecordCoverageFailure() }) }
	require.ErrorIs(t, s.ValidateOutput(ctx), ErrWebKnowledgeCoverageIncomplete)
	require.Zero(t, a1Uses(s))
	_, err := s.EvidenceSnapshot(ctx)
	require.ErrorIs(t, err, ErrWebKnowledgeCoverageIncomplete)
}

type a1PanicGraph struct {
	*webGraphStore
	value any
}

func (g a1PanicGraph) SearchNode(context.Context, types.NameSpace, []string) (*types.GraphData, error) {
	panic(g.value)
}

func TestNativeWikiA1GraphPanicReleasesSlotAndUse(t *testing.T) {
	ctx, s, _, _ := a1Fixture(t)
	value := &struct{ n int }{1}
	func() {
		defer func() { require.Same(t, value, recover()) }()
		_, _ = SearchWebKnowledgeGraph(ctx, a1PanicGraph{&webGraphStore{}, value}, webGraphChunkStore{}, types.NameSpace{KnowledgeBase: "a1-kb"}, nil)
		t.Fatal("panic lost")
	}()
	require.Zero(t, a1Uses(s))
	require.Empty(t, s.graphSlots)
	r, err := s.tryReserveNativeScope()
	require.NoError(t, err)
	require.NoError(t, r.release(s))
}
