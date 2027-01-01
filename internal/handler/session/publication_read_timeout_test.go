package session

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/answerwindow"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type publicationReadBarrier struct {
	mode    string
	armed   atomic.Bool
	reads   atomic.Int64
	entered chan context.Context
	release chan struct{}
	raw     chan error
}

func (b *publicationReadBarrier) interrupt(ctx context.Context) (bool, error) {
	if !b.armed.Load() {
		return false, nil
	}
	if b.reads.Add(1) != 1 {
		return false, nil
	}
	b.entered <- ctx
	select {
	case <-ctx.Done():
	case <-b.release:
	}
	err := ctx.Err()
	switch b.mode {
	case "denied":
		err = access.ErrForbidden
	case "mixed_denial":
		err = errors.Join(context.DeadlineExceeded, access.ErrForbidden)
	case "unknown":
		err = errors.Join(context.DeadlineExceeded, errors.New("PRIVATE unknown cleanup"))
	case "bare_query":
		err = context.DeadlineExceeded
	}
	b.raw <- err
	return true, err
}

type publicationTimeoutKBs struct {
	streamProofKBs
	barrier *publicationReadBarrier
}

func (k publicationTimeoutKBs) GetKnowledgeBaseByIDOnly(ctx context.Context, id string) (*types.KnowledgeBase, error) {
	if interrupted, err := k.barrier.interrupt(ctx); interrupted {
		return nil, access.ObserveStreamProofReadErrorContext(ctx, err)
	}
	return k.streamProofKBs.GetKnowledgeBaseByIDOnly(ctx, id)
}

type publicationTimeoutDocs struct {
	streamProofDocuments
	barrier *publicationReadBarrier
	reads   atomic.Int64
}

func (d *publicationTimeoutDocs) GetKnowledgeByIDOnly(ctx context.Context, id string) (*types.Knowledge, error) {
	// One pending proof reads the document for KB selection, scope references,
	// then metadata. The interrupted lookup is the real metadata dependency.
	if d.barrier.armed.Load() {
		if d.reads.Add(1) == 3 {
			if interrupted, err := d.barrier.interrupt(ctx); interrupted {
				return nil, access.ObserveStreamProofReadErrorContext(ctx, err)
			}
		}
	}
	return d.streamProofDocuments.GetKnowledgeByIDOnly(ctx, id)
}

type publicationTimeoutStore struct {
	*streamProofEvents
	unknown  bool
	attempts atomic.Int64
	entered  chan context.Context
}

func (s *publicationTimeoutStore) AppendEvent(ctx context.Context, session, message string,
	frame interfaces.StreamEvent,
) error {
	if s.unknown && frame.Content == "uncommitted tail" {
		s.attempts.Add(1)
		if err := s.streamProofEvents.AppendEvent(ctx, session, message, frame); err != nil {
			return err
		}
		s.entered <- ctx
		<-ctx.Done() // Stored, but the acknowledgement is unknown: never replay.
		return context.DeadlineExceeded
	}
	return s.streamProofEvents.AppendEvent(ctx, session, message, frame)
}

func TestSessionPublicationReadTimeoutKeepsDenialPrecedenceAndSeals(t *testing.T) {
	for _, mode := range []string{
		"kb_deadline", "metadata_deadline", "denied", "mixed_denial", "unknown",
		"bare_query", "parent_cancel", "concurrent_denial", "unknown_append",
	} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, root, s, messages, base, user, refs := scopedStreamFixture(t)
				selection := &types.KnowledgeScope{
					Mode: types.KnowledgeScopeModeSelected, TenantIDs: []uint64{2},
					KnowledgeBaseIDs: []string{"kb-b1"},
				}
				ws, err := h.webWorkspaceAccess.Resolve(root, selection)
				require.NoError(t, err)
				root, err = ws.Context(root)
				require.NoError(t, err)
				messages.row.ExecutionContext.KnowledgeScope = selection.Clone()
				s.assistantMessage.ExecutionContext.KnowledgeScope = selection.Clone()
				parent, cancel := context.WithCancel(root)
				defer cancel()
				s.asyncCtx, s.cancel = parent, cancel
				s.setKnowledgeEvidenceProvider(func(context.Context) (types.References, error) { return refs, nil })
				storeMessages := &renewedAuthorityMessages{ordinaryProgressMessages: ordinaryProgressMessages{messages}}
				h.messageService = storeMessages
				barrier := &publicationReadBarrier{
					mode: mode, entered: make(chan context.Context, 1),
					release: make(chan struct{}), raw: make(chan error, 1),
				}
				if mode == "metadata_deadline" {
					h.knowledgeService = &publicationTimeoutDocs{
						streamProofDocuments: h.knowledgeService.(streamProofDocuments), barrier: barrier,
					}
				} else {
					h.knowledgebaseService = publicationTimeoutKBs{h.knowledgebaseService.(streamProofKBs), barrier}
				}
				store := &publicationTimeoutStore{
					streamProofEvents: base, unknown: mode == "unknown_append", entered: make(chan context.Context, 1),
				}
				producer := &scopedProofStreamManager{StreamManager: store, handler: h, stream: s, tenant: 1}
				bus := event.NewEventBus()
				handler := NewAgentStreamHandler(parent, "s", "m", "r", 1, time.Time{},
					s.assistantMessage, producer, bus, nil, nil, nil)
				handler.streamContext, s.streamHandler = s, handler
				handler.Subscribe()
				start := time.Now()
				time.Sleep(145850 * time.Millisecond)
				require.Equal(t, start.Add(145850*time.Millisecond), time.Now(), "seventh ordinary round start")
				phase, window := answerwindow.New(parent, parent, start.Add(180*time.Second),
					start.Add(240*time.Second), 60*time.Second, true,
					func(context.Context) (bool, error) { return false, nil })
				defer window.Close()
				phase = event.CapturePublications(event.PublicationParent(phase, parent))
				body := func(text string) error {
					return bus.Emit(phase, event.Event{
						ID: "same-answer", Type: event.EventAgentFinalAnswer,
						Data: event.AgentFinalAnswerData{Content: text},
					})
				}
				for _, at := range []time.Duration{
					148040 * time.Millisecond, 183 * time.Second, 210 * time.Second, 233628 * time.Millisecond,
				} {
					time.Sleep(time.Until(start.Add(at)))
					candidate := time.Now()
					require.NoError(t, body("verified progress. "))
					require.NoError(t, window.AuthorizedBody(candidate))
				}
				time.Sleep(time.Until(start.Add(239144 * time.Millisecond)))
				require.NoError(t, phase.Err())
				require.NoError(t, parent.Err())
				barrier.armed.Store(mode != "unknown_append")
				result := make(chan error, 1)
				go func() { result <- body("uncommitted tail") }()
				resultRead := false
				defer func() {
					cancel()
					if !resultRead {
						select {
						case <-result:
						case <-time.After(2 * time.Second):
							t.Error("publication did not exit after parent cancellation")
						}
					}
				}()
				entered := barrier.entered
				if mode == "unknown_append" {
					entered = store.entered
				}
				var readContext context.Context
				select {
				case readContext = <-entered:
				case early := <-result:
					resultRead = true
					t.Fatalf("publication exited before the intended operation: %v", early)
				case <-time.After(2 * time.Second):
					t.Fatal("publication did not enter the intended operation")
				}
				require.NoError(t, readContext.Err(), "the in-flight operation started before the hard boundary")
				if mode == "metadata_deadline" {
					reads := h.knowledgeService.(*publicationTimeoutDocs).reads.Load()
					require.EqualValues(t, 3, reads, "the interrupted query is the metadata lookup")
				}
				switch mode {
				case "bare_query":
					time.Sleep(256 * time.Millisecond)
					close(barrier.release)
				case "parent_cancel":
					time.Sleep(456 * time.Millisecond)
					cancel()
				case "concurrent_denial":
					time.Sleep(656 * time.Millisecond)
					user.IsActive = false
					row, lookupErr := h.streamAuthMessage(root, "s", "m")
					require.NoError(t, lookupErr)
					denial := h.authorizeStreamMessage(root, row)
					require.ErrorIs(t, denial, access.ErrForbidden,
						"an independent real live proof observed revocation")
					window.Reject(denial) // The production guard records its actual rejected proof this way.
				default:
					time.Sleep(856 * time.Millisecond)
				}
				select {
				case err = <-result:
					resultRead = true
				case <-time.After(2 * time.Second):
					t.Fatal("publication did not return after the injected boundary")
				}
				synctest.Wait()
				require.Error(t, err)
				if mode != "unknown_append" {
					select {
					case raw := <-barrier.raw:
						require.Error(t, raw, "the intended read failure was actually returned")
					case <-time.After(time.Second):
						t.Fatal("the intended read did not return its injected error")
					}
				}
				timeout := mode == "kb_deadline" || mode == "metadata_deadline"
				terminal := s.getFailureTerminal()
				require.NotNil(t, terminal)
				if timeout {
					require.ErrorIs(t, err, context.DeadlineExceeded)
					require.NotErrorIs(t, err, access.ErrForbidden)
					require.Equal(t, "deadline_exceeded", terminal.Code)
					require.Equal(t, "retrieval_overall", terminal.DeadlineOrigin)
					fields := window.DiagnosticFields(time.Now())
					require.EqualValues(t, 91960, fields["answer_window_first_age_ms"])
					require.EqualValues(t, 6372, fields["answer_window_last_body_age_ms"])
				} else {
					require.ErrorIs(t, err, access.ErrForbidden)
					require.Equal(t, "access_denied", terminal.Code,
						"deadline observation cannot rewrite a denial/unknown write")
				}
				require.True(t, s.proofSealed)
				require.Positive(t, messages.clears)
				h.completeStreamAssistantMessage(root, s, "", "")
				require.Zero(t, storeMessages.unsealedFinalizes.Load())
				require.Equal(t, 1, messages.finalizeCalls)
				require.Zero(t, messages.messageUpdates)
				require.False(t, messages.row.ExecutionContext.KnowledgeEvidenceVerified)
				require.Empty(t, messages.row.Content)
				require.Empty(t, messages.row.KnowledgeReferences)
				require.Equal(t, terminal.Code, messages.row.ExecutionContext.ExecutionTerminal.Code)
				for _, frame := range base.events {
					require.NotEqual(t, types.ResponseTypeReferences, frame.Type)
					require.NotContains(t, frame.Content, "PRIVATE")
					if frame.Type == types.ResponseTypeAnswer {
						require.False(t, frame.Done)
						if mode != "unknown_append" {
							require.NotEqual(t, "uncommitted tail", frame.Content)
						}
					}
				}
				last := base.events[len(base.events)-1]
				require.Equal(t, types.ResponseTypeError, last.Type)
				require.True(t, last.Done)
				if timeout {
					require.Contains(t, last.Content, "narrower question")
				}
				before := len(base.events)
				// The failed handler ignores late chunks. The sealed writer independently rejects them.
				answerBefore := handler.finalAnswer
				require.NoError(t, body("late replay attempt"))
				require.Equal(t, answerBefore, handler.finalAnswer)
				require.ErrorIs(t, producer.AppendEvent(root, "s", "m", interfaces.StreamEvent{
					Type: types.ResponseTypeAnswer, Content: "late replay attempt",
				}), access.ErrForbidden)
				require.Len(t, base.events, before)
				if mode == "unknown_append" {
					require.EqualValues(t, 1, store.attempts.Load())
				}
				reload := continueScopedFixture(root, t, h, "")
				require.Equal(t, http.StatusForbidden, reload.Code, "failed proof never grants source replay")
				require.NotContains(t, reload.Body.String(), "verified progress")
			})
		})
	}
}
