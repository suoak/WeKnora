package service

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/answerwindow"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

type interruptedNativeKBRead struct{ returned chan time.Time }

func (r interruptedNativeKBRead) GetKnowledgeBaseByID(context.Context, string) (*types.KnowledgeBase, error) {
	r.returned <- time.Now()
	return nil, context.DeadlineExceeded
}

type nativeReadLogBarrier struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (*nativeReadLogBarrier) Levels() []logrus.Level { return []logrus.Level{logrus.ErrorLevel} }
func (h *nativeReadLogBarrier) Fire(entry *logrus.Entry) error {
	if entry.Data["knowledge_base_id"] == "log-boundary-kb" {
		h.once.Do(func() { close(h.entered) })
		<-h.release
	}
	return nil
}

func TestNativeKBReadInterruptionPrecedesSynchronousErrorLog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hook := &nativeReadLogBarrier{entered: make(chan struct{}), release: make(chan struct{})}
		app := logger.GetLogger(context.Background()).Logger
		oldHooks, oldLevel := app.Hooks, app.GetLevel()
		hooks := make(logrus.LevelHooks)
		for level, list := range oldHooks {
			hooks[level] = append([]logrus.Hook(nil), list...)
		}
		app.ReplaceHooks(hooks)
		app.AddHook(hook)
		app.SetLevel(logrus.ErrorLevel)
		defer func() { app.ReplaceHooks(oldHooks); app.SetLevel(oldLevel) }()
		var release sync.Once
		defer release.Do(func() { close(hook.release) })
		start := time.Now()
		parent := context.Background()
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
		require.NoError(t, phase.Err())
		read := interruptedNativeKBRead{returned: make(chan time.Time, 1)}
		result := make(chan error, 1)
		go func() { _, err := nativeKBGetByIDOnly(phase, read, "log-boundary-kb"); result <- err }()
		select {
		case <-hook.entered:
		case <-time.After(time.Second):
			t.Fatal("real service error log did not enter")
		}
		returned := <-read.returned
		require.Equal(t, start.Add(9*time.Second), returned)
		time.Sleep(4 * time.Second)
		release.Do(func() { close(hook.release) })
		var err error
		select {
		case err = <-result:
		case <-time.After(time.Second):
			t.Fatal("service did not return after log release")
		}
		synctest.Wait()
		require.ErrorIs(t, err, context.DeadlineExceeded)
		observed, cause := access.StreamReadInterruptionCause(err)
		require.ErrorIs(t, cause, context.DeadlineExceeded)
		require.Equal(t, returned, observed, "the raw read interruption preceded logging and the 12s hard boundary")
		require.Error(t, phase.Err(), "the real server hard timer expired during the synchronous log")
		require.NoError(t, parent.Err())
		marked := event.BindOverallPublicationReadDeadline(work, cause, observed)
		require.False(t, event.IsOverallPublicationReadDeadline(work, marked),
			"the earlier SQL timeout cannot acquire the later overall cancellation")
	})
}
