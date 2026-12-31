package session

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/answerwindow"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlog "gorm.io/gorm/logger"
)

type publicationTraceControl struct {
	mode          string
	entered       chan context.Context
	release       chan struct{}
	queries       atomic.Int64
	interrupted   chan time.Time
	driverEntered chan context.Context
	driverRelease chan struct{}
}

type publicationTraceCancelKey struct{}

type publicationTraceConnector struct{ control *publicationTraceControl }

func (c publicationTraceConnector) Driver() driver.Driver { return c }
func (c publicationTraceConnector) Open(string) (driver.Conn, error) {
	return c.Connect(context.Background())
}

func (c publicationTraceConnector) Connect(context.Context) (driver.Conn, error) {
	return publicationTraceConn{c.control}, nil
}

type publicationTraceConn struct{ control *publicationTraceControl }

func (publicationTraceConn) Close() error { return nil }
func (publicationTraceConn) Begin() (driver.Tx, error) {
	return nil, errors.New("unexpected transaction")
}

func (publicationTraceConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unexpected prepare")
}

func (c publicationTraceConn) QueryContext(ctx context.Context, _ string, _ []driver.NamedValue) (driver.Rows, error) {
	c.control.queries.Add(1)
	if c.control.mode == "independent_child_late" {
		cancel, ok := ctx.Value(publicationTraceCancelKey{}).(context.CancelFunc)
		if !ok {
			return nil, errors.New("missing child cancel fixture")
		}
		cancel()
		c.control.driverEntered <- ctx
		<-c.control.driverRelease
		c.control.interrupted <- time.Now()
		return nil, ctx.Err()
	}
	if c.control.mode == "overall" {
		<-ctx.Done()
		c.control.interrupted <- time.Now()
		return nil, ctx.Err()
	}
	c.control.interrupted <- time.Now()
	return nil, context.DeadlineExceeded
}

type publicationTraceLogger struct {
	gormlog.Interface
	control *publicationTraceControl
}

func (l publicationTraceLogger) Trace(ctx context.Context, begin time.Time,
	fc func() (string, int64), err error,
) {
	if err != nil {
		l.control.entered <- ctx
		<-l.control.release
	}
	l.Interface.Trace(ctx, begin, fc, err)
}

type publicationRegularKB struct {
	interfaces.KnowledgeBaseService
	fallback  streamProofKBs
	armed     *atomic.Bool
	child     bool
	childLate bool
}

func (s publicationRegularKB) GetKnowledgeBaseByIDOnly(ctx context.Context, id string) (*types.KnowledgeBase, error) {
	if !s.armed.Load() {
		return s.fallback.GetKnowledgeBaseByIDOnly(ctx, id)
	}
	if s.child {
		child, cancel := context.WithCancel(ctx)
		defer cancel()
		if s.childLate {
			ctx = context.WithValue(child, publicationTraceCancelKey{}, cancel)
		} else {
			cancel()
			ctx = child
		}
	}
	return s.KnowledgeBaseService.GetKnowledgeBaseByIDOnly(ctx, id)
}

type publicationRegularDocument struct {
	interfaces.KnowledgeService
	fallback  streamProofDocuments
	armed     *atomic.Bool
	child     bool
	childLate bool
}

func (s publicationRegularDocument) GetKnowledgeByIDOnly(ctx context.Context, id string) (*types.Knowledge, error) {
	if !s.armed.Load() {
		return s.fallback.GetKnowledgeByIDOnly(ctx, id)
	}
	if s.child {
		child, cancel := context.WithCancel(ctx)
		defer cancel()
		if s.childLate {
			ctx = context.WithValue(child, publicationTraceCancelKey{}, cancel)
		} else {
			cancel()
			ctx = child
		}
	}
	return s.KnowledgeService.GetKnowledgeByIDOnly(ctx, id)
}

func TestPublicationRegularGormTraceCannotCreateReadProvenance(t *testing.T) {
	for _, kind := range []string{"kb", "document"} {
		for _, mode := range []string{"early_sql", "overall", "independent_child", "independent_child_late"} {
			t.Run(kind+"/"+mode, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					h, root, s, messages, base, _, refs := scopedStreamFixture(t)
					control := &publicationTraceControl{
						mode: mode, entered: make(chan context.Context, 1), release: make(chan struct{}),
						interrupted:   make(chan time.Time, 1),
						driverEntered: make(chan context.Context, 1), driverRelease: make(chan struct{}),
					}
					var release, releaseDriver sync.Once
					defer release.Do(func() { close(control.release) })
					defer releaseDriver.Do(func() { close(control.driverRelease) })
					// Real ordinary GORM repositories construct against SQLite, then
					// use an instrumented database/sql driver only for the failed First.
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
					kbService, docService := publicationTraceServices(t, kbRepo, docRepo)
					var armed atomic.Bool
					if kind == "kb" {
						h.knowledgebaseService = publicationRegularKB{
							KnowledgeBaseService: kbService, fallback: h.knowledgebaseService.(streamProofKBs),
							armed: &armed, child: mode == "independent_child" || mode == "independent_child_late",
							childLate: mode == "independent_child_late",
						}
					} else {
						h.knowledgeService = publicationRegularDocument{
							KnowledgeService: docService, fallback: h.knowledgeService.(streamProofDocuments),
							armed: &armed, child: mode == "independent_child" || mode == "independent_child_late",
							childLate: mode == "independent_child_late",
						}
					}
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
							ID: "same-stream", Type: event.EventAgentFinalAnswer,
							Data: event.AgentFinalAnswerData{Content: content},
						})
					}
					for _, at := range []time.Duration{3 * time.Second, 6 * time.Second, 9 * time.Second} {
						time.Sleep(time.Until(start.Add(at)))
						require.NoError(t, body("verified body "))
						require.NoError(t, window.AuthorizedBody(time.Now()))
					}
					armed.Store(true)
					result := make(chan error, 1)
					go func() { result <- body("unverified tail") }()
					resultRead := false
					defer func() {
						release.Do(func() { close(control.release) })
						releaseDriver.Do(func() { close(control.driverRelease) })
						cancel()
						if !resultRead {
							select {
							case <-result:
							case <-time.After(2 * time.Second):
								t.Error("publication did not exit after fixture release")
							}
						}
					}()
					if mode == "independent_child_late" {
						select {
						case child := <-control.driverEntered:
							require.ErrorIs(t, context.Cause(child), context.Canceled)
							require.NoError(t, phase.Err())
							require.Equal(t, start.Add(9*time.Second), time.Now())
						case <-time.After(time.Second):
							t.Fatal("the real driver did not observe the independent child cancellation")
						}
						time.Sleep(time.Until(start.Add(13 * time.Second)))
						releaseDriver.Do(func() { close(control.driverRelease) })
					}
					var queryCtx context.Context
					select {
					case queryCtx = <-control.entered:
					case early := <-result:
						resultRead = true
						t.Fatalf("ordinary First did not reach Trace: %v", early)
					case <-time.After(4 * time.Second):
						t.Fatal("ordinary First did not reach Trace")
					}
					traceAt := time.Now()
					if mode == "overall" {
						require.Equal(t, start.Add(12*time.Second), traceAt)
					} else if mode == "independent_child_late" {
						require.Equal(t, start.Add(13*time.Second), traceAt)
						require.ErrorIs(t, context.Cause(queryCtx), context.Canceled)
					} else {
						require.Equal(t, start.Add(9*time.Second), traceAt)
						require.NoError(t, phase.Err(), "the real phase was still healthy when the error occurred")
					}
					if mode == "independent_child" {
						require.ErrorIs(t, context.Cause(queryCtx), context.Canceled)
						require.Zero(t, control.queries.Load(), "database/sql rejects the separately cancelled child")
					} else {
						require.EqualValues(t, 1, control.queries.Load())
						require.Equal(t, traceAt, <-control.interrupted)
					}
					time.Sleep(time.Until(start.Add(13 * time.Second)))
					require.NotNil(t, window.OverallDeadlineCause())
					require.NoError(t, parent.Err())
					release.Do(func() { close(control.release) })
					select {
					case err = <-result:
						resultRead = true
					case <-time.After(time.Second):
						t.Fatal("publication did not return after Trace release")
					}
					synctest.Wait()
					terminal := s.getFailureTerminal()
					require.NotNil(t, terminal)
					if mode == "overall" {
						require.ErrorIs(t, err, context.DeadlineExceeded)
						require.NotErrorIs(t, err, access.ErrForbidden)
						require.Equal(t, "deadline_exceeded", terminal.Code)
					} else {
						require.ErrorIs(t, err, access.ErrForbidden)
						require.Equal(t, "access_denied", terminal.Code)
					}
					require.True(t, s.proofSealed)
					require.False(t, messages.row.ExecutionContext.KnowledgeEvidenceVerified)
					for _, frame := range base.events {
						require.NotEqual(t, "unverified tail", frame.Content)
						require.NotEqual(t, types.ResponseTypeReferences, frame.Type)
					}
				})
			})
		}
	}
}

func publicationTraceServices(t *testing.T, kbRepo interfaces.KnowledgeBaseRepository,
	docRepo interfaces.KnowledgeRepository,
) (interfaces.KnowledgeBaseService, interfaces.KnowledgeService) {
	t.Helper()
	kb := service.NewKnowledgeBaseService(
		kbRepo, // repo
		nil,    // kgRepo
		nil,    // chunkRepo
		nil,    // shareRepo
		nil,    // kbShareService
		nil,    // modelService
		nil,    // modelPolicy
		nil,    // retrieveEngine
		nil,    // ownership
		nil,    // tenantRepo
		nil,    // fileSvc
		nil,    // storageResolver
		nil,    // graphEngine
		nil,    // asynqClient
		nil,    // taskInspector
		nil,    // taskPendingRepo
		nil,    // dsRepo
		nil,    // syncLogRepo
		nil,    // dsScheduler
		nil,    // audit
		nil,    // resourceCatalog
		nil,    // wikiRepo
	)
	docs, err := service.NewKnowledgeService(
		nil,     // config
		docRepo, // repo
		nil,     // documentReader
		nil,     // kbService
		nil,     // tenantRepo
		nil,     // tenantService
		nil,     // chunkService
		nil,     // chunkRepo
		nil,     // tagRepo
		nil,     // tagService
		nil,     // fileSvc
		nil,     // storageResolver
		nil,     // resourceCatalog
		nil,     // modelService
		nil,     // task
		nil,     // taskInspector
		nil,     // graphEngine
		nil,     // retrieveEngine
		nil,     // ownership
		nil,     // redisClient
		nil,     // kbShareService
		nil,     // imageResolver
		nil,     // wikiRepo
		nil,     // wikiService
		nil,     // taskPendingRepo
		nil,     // spanTracker
		nil,     // audit
	)
	require.NoError(t, err)
	return kb, docs
}
