package session

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/answerwindow"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlog "gorm.io/gorm/logger"
)

type laterDocumentRead struct {
	interfaces.KnowledgeService
	fallback streamProofDocuments
	armed    atomic.Bool
	nth      int
	mode     string
	ids      []string
	started  chan context.Context
	raw      chan error
}

func (d *laterDocumentRead) GetKnowledgeByIDOnly(ctx context.Context, id string) (*types.Knowledge, error) {
	if !d.armed.Load() {
		return d.fallback.GetKnowledgeByIDOnly(ctx, id)
	}
	d.ids = append(d.ids, id)
	if len(d.ids) != d.nth {
		return d.fallback.GetKnowledgeByIDOnly(ctx, id)
	}
	d.started <- ctx
	row, err := d.KnowledgeService.GetKnowledgeByIDOnly(ctx, id)
	d.raw <- err
	switch d.mode {
	case "denied":
		return nil, access.ErrForbidden
	case "mixed_denial":
		return nil, errors.Join(err, access.ErrForbidden)
	case "mixed_unknown":
		return nil, errors.Join(err, errors.New("PRIVATE cleanup failure"))
	case "unobserved":
		return nil, ctx.Err()
	default:
		return row, err
	}
}

func TestPublicationLaterDocumentReadPreservesOnlyBoundPureInterruption(t *testing.T) {
	for _, stage := range []struct {
		name string
		nth  int
	}{{"check_references", 2}, {"validate_output", 4}} {
		for _, mode := range []string{"pure", "denied", "mixed_denial", "mixed_unknown", "unobserved", "revoked"} {
			t.Run(stage.name+"/"+mode, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					h, root, s, messages, base, user, refs := scopedStreamFixture(t)
					control := &publicationTraceControl{
						mode: "overall", entered: make(chan context.Context, 1), release: make(chan struct{}),
						interrupted: make(chan time.Time, 1),
					}
					var release sync.Once
					defer release.Do(func() { close(control.release) })
					template, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: gormlog.Discard})
					require.NoError(t, err)
					conn, err := template.DB()
					require.NoError(t, err)
					defer func() { require.NoError(t, conn.Close()) }()
					db := template.Session(&gorm.Session{NewDB: true, Initialized: true})
					kbRepo := repository.NewKnowledgeBaseRepository(db)
					docRepo := repository.NewKnowledgeRepository(db)
					pool := sql.OpenDB(publicationTraceConnector{control})
					defer func() { require.NoError(t, pool.Close()) }()
					db.Config.ConnPool, db.Statement.ConnPool = pool, pool
					db.Statement.DB = db
					db.Config.Logger = publicationTraceLogger{Interface: gormlog.Discard, control: control}
					_, docs := publicationTraceServices(t, kbRepo, docRepo)
					lookup := &laterDocumentRead{
						KnowledgeService: docs, fallback: h.knowledgeService.(streamProofDocuments),
						nth: stage.nth, mode: mode,
						started: make(chan context.Context, 1), raw: make(chan error, 1),
					}
					h.knowledgeService = lookup
					storeMessages := &renewedAuthorityMessages{
						ordinaryProgressMessages: ordinaryProgressMessages{messages},
					}
					h.messageService = storeMessages
					parent, cancel := context.WithCancel(root)
					defer cancel()
					s.asyncCtx, s.cancel = parent, cancel
					s.setKnowledgeEvidenceProvider(func(context.Context) (types.References, error) { return refs, nil })
					manager := &scopedProofStreamManager{StreamManager: base, handler: h, stream: s, tenant: 1}
					bus := event.NewEventBus()
					handler := NewAgentStreamHandler(parent, "s", "m", "r", 1, time.Time{},
						s.assistantMessage, manager, bus, nil, nil, nil)
					handler.streamContext, s.streamHandler = s, handler
					handler.Subscribe()
					start := time.Now()
					phase, window := answerwindow.New(parent, parent, start.Add(5*time.Second),
						start.Add(12*time.Second), 4*time.Second, true,
						func(context.Context) (bool, error) { return false, nil })
					defer window.Close()
					phase = event.CapturePublications(event.PublicationParent(phase, parent))
					body := func(content string) error {
						return bus.Emit(phase, event.Event{
							ID: "same-source", Type: event.EventAgentFinalAnswer,
							Data: event.AgentFinalAnswerData{Content: content},
						})
					}
					for _, at := range []time.Duration{3 * time.Second, 6 * time.Second, 9 * time.Second} {
						time.Sleep(time.Until(start.Add(at)))
						require.NoError(t, body("verified body "))
						require.NoError(t, window.AuthorizedBody(time.Now()))
					}
					lookup.armed.Store(true)
					result := make(chan error, 1)
					go func() { result <- body("unverified late body") }()
					resultRead := false
					defer func() {
						release.Do(func() { close(control.release) })
						cancel()
						if !resultRead {
							select {
							case <-result:
							case <-time.After(2 * time.Second):
								t.Error("late proof read did not exit after release")
							}
						}
					}()
					select {
					case readCtx := <-lookup.started:
						require.NoError(t, readCtx.Err())
						require.Equal(t, start.Add(9*time.Second), time.Now())
					case early := <-result:
						resultRead = true
						t.Fatalf("intended later read was not reached: %v", early)
					case <-time.After(time.Second):
						t.Fatal("intended later read was not started")
					}
					interruptedAt := start.Add(12 * time.Second)
					if mode == "revoked" {
						time.Sleep(time.Second)
						user.IsActive = false
						_, denial := h.webWorkspaceAccess.Resolve(parent, messages.row.ExecutionContext.KnowledgeScope)
						require.ErrorIs(t, denial, access.ErrForbidden)
						require.NoError(t, parent.Err())
						window.Reject(denial)
						interruptedAt = start.Add(10 * time.Second)
					}
					select {
					case <-control.entered:
						require.Equal(t, interruptedAt, time.Now())
					case <-time.After(4 * time.Second):
						t.Fatal("the real later First did not reach Trace")
					}
					require.EqualValues(t, 1, control.queries.Load())
					require.Equal(t, interruptedAt, <-control.interrupted)
					time.Sleep(time.Until(start.Add(13 * time.Second)))
					release.Do(func() { close(control.release) })
					select {
					case err = <-result:
						resultRead = true
					case <-time.After(time.Second):
						t.Fatal("later proof did not return after Trace release")
					}
					synctest.Wait()
					raw := <-lookup.raw
					require.Error(t, raw)
					observed, proven := event.PublicationReadTime(raw)
					require.True(t, proven, "the actual GORM read supplied its pre-Trace bound fact")
					require.Equal(t, interruptedAt, observed)
					require.Equal(t, stage.nth, len(lookup.ids))
					for _, id := range lookup.ids {
						require.Equal(t, "doc-b", id, "every prior document read reached the same evidence binding")
					}
					terminal := s.getFailureTerminal()
					require.NotNil(t, terminal)
					if mode == "pure" {
						require.ErrorIs(t, err, context.DeadlineExceeded)
						require.NotErrorIs(t, err, access.ErrForbidden)
						require.Equal(t, "deadline_exceeded", terminal.Code)
						require.Equal(t, "retrieval_overall", terminal.DeadlineOrigin)
					} else {
						require.ErrorIs(t, err, access.ErrForbidden)
						require.Equal(t, "access_denied", terminal.Code)
					}
					require.True(t, s.proofSealed)
					h.completeStreamAssistantMessage(root, s, "", "")
					require.Zero(t, storeMessages.unsealedFinalizes.Load())
					require.Equal(t, 1, messages.finalizeCalls)
					require.Zero(t, messages.messageUpdates)
					require.False(t, messages.row.ExecutionContext.KnowledgeEvidenceVerified)
					require.Empty(t, messages.row.Content)
					require.Empty(t, messages.row.KnowledgeReferences)
					require.Equal(t, terminal.Code, messages.row.ExecutionContext.ExecutionTerminal.Code)
					for _, frame := range base.events {
						require.NotEqual(t, "unverified late body", frame.Content)
						require.NotEqual(t, types.ResponseTypeReferences, frame.Type)
						require.NotContains(t, frame.Content, "PRIVATE")
						if frame.Type == types.ResponseTypeAnswer {
							require.False(t, frame.Done)
						}
					}
					before := len(base.events)
					// The failed handler ignores late chunks. The sealed writer independently rejects them.
					answerBefore := handler.finalAnswer
					require.NoError(t, body("late replay"))
					require.Equal(t, answerBefore, handler.finalAnswer)
					require.ErrorIs(t, manager.AppendEvent(root, "s", "m", interfaces.StreamEvent{
						Type: types.ResponseTypeAnswer, Content: "late replay",
					}), access.ErrForbidden)
					require.Len(t, base.events, before)
				})
			})
		}
	}
}
