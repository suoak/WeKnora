package session

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/synthesistiming"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type synthesisTimingUsers struct {
	*webScopeUsers
	before func(context.Context)
}

func (u *synthesisTimingUsers) GetUserByID(ctx context.Context, id string) (*types.User, error) {
	if u.before != nil {
		u.before(ctx)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return u.webScopeUsers.GetUserByID(ctx, id)
}

type synthesisTimingAppend struct {
	*streamProofEvents
	before func()
}

func (s *synthesisTimingAppend) AppendEvent(ctx context.Context, session, message string,
	frame interfaces.StreamEvent,
) error {
	if s.before != nil {
		s.before()
	}
	return s.streamProofEvents.AppendEvent(ctx, session, message, frame)
}

func TestScopedSynthesisTimingProofAndActualAppendGates(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, ctx, stream, _, base, _, refs := scopedStreamFixture(t)
		ctx, timing := synthesistiming.Begin(ctx)
		stream.setKnowledgeEvidenceProvider(func(context.Context) (types.References, error) { return refs, nil })
		proofEntered, proofRelease := make(chan struct{}), make(chan struct{})
		appendEntered, appendRelease := make(chan struct{}), make(chan struct{})
		var proofOnce sync.Once
		h.webWorkspaceAccess.Users = &synthesisTimingUsers{
			webScopeUsers: h.webWorkspaceAccess.Users.(*webScopeUsers),
			before: func(context.Context) {
				proofOnce.Do(func() { close(proofEntered); <-proofRelease })
			},
		}
		underlying := &synthesisTimingAppend{streamProofEvents: base, before: func() {
			close(appendEntered)
			<-appendRelease
		}}
		manager := &scopedProofStreamManager{StreamManager: underlying, handler: h, stream: stream, tenant: 1}
		done := make(chan error, 1)
		go func() {
			done <- manager.AppendEvent(ctx, "s", "m", interfaces.StreamEvent{
				Type: types.ResponseTypeAnswer, Content: "synthetic source",
			})
		}()
		<-proofEntered
		synctest.Wait()
		require.Empty(t, base.events, "a proof still in progress cannot append")
		time.Sleep(11 * time.Millisecond)
		close(proofRelease)
		<-appendEntered
		synctest.Wait()
		require.Empty(t, base.events, "entering Append is distinct from successful Append")
		time.Sleep(19 * time.Millisecond)
		close(appendRelease)
		require.NoError(t, <-done)
		fields := timing.Close(false, false)
		t.Logf("proof and append timing=%v", fields)
		require.Len(t, base.events, 1)
		require.Equal(t, int64(1), fields["live_proof_finished"])
		require.Equal(t, int64(11*time.Millisecond), fields["live_proof_total_ns"])
		require.Equal(t, int64(1), fields["append_finished"])
		require.Equal(t, int64(19*time.Millisecond), fields["append_total_ns"])
		require.Equal(t, true, fields["timing_complete"])
	})
}

func TestScopedSynthesisTimingRevokeAndCancelKeepSealing(t *testing.T) {
	for _, kind := range []string{"revoke", "cancel"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, root, stream, messages, base, user, refs := scopedStreamFixture(t)
				ctx, cancel := context.WithCancel(root)
				defer cancel()
				ctx, timing := synthesistiming.Begin(ctx)
				stream.setKnowledgeEvidenceProvider(func(context.Context) (types.References, error) {
					return refs, nil
				})
				entered, release := make(chan struct{}), make(chan struct{})
				var once sync.Once
				h.webWorkspaceAccess.Users = &synthesisTimingUsers{
					webScopeUsers: h.webWorkspaceAccess.Users.(*webScopeUsers),
					before: func(context.Context) {
						once.Do(func() { close(entered); <-release })
					},
				}
				manager := &scopedProofStreamManager{StreamManager: base, handler: h, stream: stream, tenant: 1}
				done := make(chan error, 1)
				go func() {
					done <- manager.AppendEvent(ctx, "s", "m", interfaces.StreamEvent{
						Type: types.ResponseTypeAnswer, Content: "must-not-publish",
					})
				}()
				<-entered
				synctest.Wait()
				if kind == "revoke" {
					user.IsActive = false // The only reader is held before its read, with no other producer.
				} else {
					cancel()
				}
				close(release)
				err := <-done
				fields := timing.Close(true, false)
				t.Logf("branch=%s timing=%v", kind, fields)
				require.ErrorIs(t, err, access.ErrForbidden, "preserve the original fail-closed mapping")
				require.True(t, stream.proofSealed)
				require.Positive(t, messages.clears)
				require.False(t, messages.row.ExecutionContext.KnowledgeEvidenceVerified)
				for _, frame := range base.events {
					require.Equal(t, types.ResponseTypeError, frame.Type)
					require.NotContains(t, frame.Content, "must-not-publish")
				}
				require.Equal(t, int64(1), fields["live_proof_failed"])
				require.Equal(t, int64(1), fields["append_finished"], "failure delivery remains an actual append")
			})
		})
	}
}

func TestScopedSynthesisTimingSurvivesPublicationContext(t *testing.T) {
	root, timing := synthesistiming.Begin(t.Context())
	phase, cancel := context.WithTimeout(root, time.Minute)
	defer cancel()
	phase = event.PublicationParent(phase, root)
	for _, ctx := range []context.Context{phase, event.AnswerCommitted(phase)} {
		work, stop := event.PublicationContext(ctx, t.Context())
		synthesistiming.Start(context.WithoutCancel(work), synthesistiming.Append).End(nil)
		stop()
	}
	fields := timing.Close(false, true)
	require.Equal(t, int64(2), fields["append_finished"])
}
