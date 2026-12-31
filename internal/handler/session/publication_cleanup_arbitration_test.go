package session

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/answerwindow"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type publicationCleanupReadback struct {
	*streamProofMessages
	mode    string
	entered chan struct{}
	release chan struct{}
	reads   int
}

func TestPublicationOverallTimeoutHintKeepsExistingFailureContracts(t *testing.T) {
	deadline := &types.MessageExecutionTerminal{Code: "deadline_exceeded", DeadlineOrigin: "retrieval_overall"}
	require.Contains(t, scopedStreamErrorMessage(deadline), "narrower question")
	deadline.DeadlineOrigin = "parent"
	require.Equal(t, "This turn timed out before completion; please retry.", scopedStreamErrorMessage(deadline))
	deadline.Code = "access_denied"
	require.Equal(t, scopedStreamAccessDenied, scopedStreamErrorMessage(deadline))
}

func (m *publicationCleanupReadback) ClearMessageEvidence(ctx context.Context, session, id string) error {
	if m.mode == "early_denial_unconfirmed" {
		return errors.New("unconfirmed clear")
	}
	return m.streamProofMessages.ClearMessageEvidence(ctx, session, id)
}

func (m *publicationCleanupReadback) GetMessageStreamAuth(
	ctx context.Context, session, id string,
) (*types.Message, error) {
	m.reads++
	close(m.entered)
	select {
	case <-m.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return m.streamProofMessages.GetMessageStreamAuth(ctx, session, id)
}

func TestPublicationCleanupReadbackArbitratesDenialWithoutLosingStateProtection(t *testing.T) {
	for _, mode := range []string{
		"late_denial", "early_denial_committed", "early_denial_unconfirmed", "denial_before_binding",
	} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, root, s, messages, base, user, refs := scopedStreamFixture(t)
				messages.row.ExecutionContext.KnowledgeEvidence = refs
				messages.row.ExecutionContext.KnowledgeEvidenceVerified = true
				parent, cancel := context.WithCancel(root)
				defer cancel()
				s.asyncCtx, s.cancel = parent, cancel
				start := time.Now()
				phase, window := answerwindow.New(parent, parent, start.Add(5*time.Second),
					start.Add(12*time.Second), 4*time.Second, true,
					func(context.Context) (bool, error) { return false, nil })
				defer window.Close()
				for _, at := range []time.Duration{3 * time.Second, 6 * time.Second, 9 * time.Second} {
					time.Sleep(time.Until(start.Add(at)))
					require.NoError(t, window.AuthorizedBody(time.Now()))
				}
				work, done := event.PublicationContext(phase, parent)
				defer done()
				deadline, bounded := work.Deadline()
				require.True(t, bounded)
				require.Equal(t, start.Add(12*time.Second), deadline)
				require.NoError(t, work.Err())
				time.Sleep(3 * time.Second)
				// Reaching the clock boundary does not order the deadline callback
				// before this goroutine. Observe the read only after real cancellation.
				<-work.Done()
				require.Equal(t, deadline, time.Now())
				winner := window.OverallDeadlineCause()
				require.NotNil(t, winner)
				require.Same(t, winner, context.Cause(phase))
				require.Same(t, winner, context.Cause(work))
				require.ErrorIs(t, winner, context.DeadlineExceeded)
				require.NoError(t, parent.Err())
				read := event.ObservePublicationRead(work, context.Canceled)
				cause := event.BindOverallPublicationReadDeadline(work, read, time.Now())
				require.True(t, event.IsOverallPublicationReadDeadline(work, cause))
				m := &publicationCleanupReadback{
					streamProofMessages: messages, mode: mode,
					entered: make(chan struct{}), release: make(chan struct{}),
				}
				var release sync.Once
				defer release.Do(func() { close(m.release) })
				h.messageService = m
				manager := &scopedProofStreamManager{StreamManager: base, handler: h, stream: s, tenant: 1}
				reject := func() {
					user.IsActive = false
					_, denied := h.webWorkspaceAccess.Resolve(parent, messages.row.ExecutionContext.KnowledgeScope)
					require.ErrorIs(t, denied, access.ErrForbidden,
						"the independent real resolver observed revoked identity")
					window.Reject(denied)
				}
				if mode != "late_denial" {
					reject()
				}
				if mode == "denial_before_binding" {
					read = event.ObservePublicationRead(work, context.Canceled)
					cause = event.BindOverallPublicationReadDeadline(work, read, time.Now())
					require.False(t, event.IsOverallPublicationReadDeadline(work, cause),
						"the real refusal prevents even creating the deadline result")
				}
				if mode == "early_denial_committed" || mode == "denial_before_binding" {
					messages.row.IsCompleted, messages.row.Content = true, "already committed successful body"
				}
				result := make(chan error, 1)
				go func() { result <- manager.failLocked(work, "s", "m", m, cause) }()
				readResult := false
				defer func() {
					release.Do(func() { close(m.release) })
					if !readResult {
						select {
						case <-result:
						case <-time.After(6 * time.Second):
							t.Error("failure publisher did not return after release")
						}
					}
				}()
				select {
				case <-m.entered:
				case err := <-result:
					readResult = true
					t.Fatalf("state confirmation was skipped after a trusted interruption: %v", err)
				case <-time.After(time.Second):
					t.Fatal("state confirmation was not entered")
				}
				if mode == "late_denial" {
					reject()
				}
				release.Do(func() { close(m.release) })
				select {
				case err := <-result:
					readResult = true
					require.ErrorIs(t, err, access.ErrForbidden)
				case <-time.After(time.Second):
					t.Fatal("failure publisher did not return")
				}
				synctest.Wait()
				require.Equal(t, 1, m.reads)
				if mode == "early_denial_committed" || mode == "denial_before_binding" {
					require.Empty(t, base.events)
					require.Nil(t, s.getFailureTerminal())
					require.False(t, s.proofSealed)
					require.Equal(t, "already committed successful body", messages.row.Content)
					require.True(t, messages.row.ExecutionContext.KnowledgeEvidenceVerified)
					return
				}
				require.Equal(t, "access_denied", s.getFailureTerminal().Code)
				require.True(t, s.proofSealed)
				require.Len(t, base.events, 1)
				last := base.events[0]
				require.Equal(t, types.ResponseTypeError, last.Type)
				require.Equal(t, scopedStreamAccessDenied, last.Content)
				require.True(t, last.Done)
				if mode == "early_denial_unconfirmed" {
					require.Equal(t, true, last.Data[scopedClearUnconfirmed])
					require.False(t, messages.row.IsCompleted)
				}
			})
		})
	}
}
