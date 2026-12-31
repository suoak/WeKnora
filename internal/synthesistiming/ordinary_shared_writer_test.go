package synthesistiming

import (
	"context"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/common"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

type ordinaryLogBarrier struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *ordinaryLogBarrier) block() {
	b.once.Do(func() { close(b.entered); <-b.release })
}

type ordinaryBlockedWriter struct{ barrier *ordinaryLogBarrier }

func (w ordinaryBlockedWriter) Write(data []byte) (int, error) {
	if strings.Contains(string(data), "action=ordinary_window_timing ") {
		w.barrier.block()
	}
	return len(data), nil
}

type ordinaryBlockedFormatter struct {
	logrus.Formatter
	barrier *ordinaryLogBarrier
}

func (f ordinaryBlockedFormatter) Format(entry *logrus.Entry) ([]byte, error) {
	if strings.Contains(entry.Message, "action=ordinary_window_timing ") {
		f.barrier.block()
	}
	return f.Formatter.Format(entry)
}

func ordinarySharedWriterBusinessLog(finished chan struct{}) {
	defer close(finished)
	common.PipelineInfo(context.Background(), "QA", "ordinary_writer_probe", nil)
}

// This is a characterization of the remaining shared-logger limitation, not
// evidence that an asynchronous queue isolates Formatter/Writer locks. Unlike
// the earlier hook-only tests, this reaches the exact globally locked sink.
func TestOrdinarySharedSinkCanBlockAnotherSynchronousLog(t *testing.T) {
	for _, kind := range []string{"writer", "formatter"} {
		t.Run(kind, func(t *testing.T) {
			app := logger.GetLogger(context.Background()).Logger
			oldOut, oldFormatter, oldLevel := app.Out, app.Formatter, app.GetLevel()
			barrier := &ordinaryLogBarrier{entered: make(chan struct{}), release: make(chan struct{})}
			var releaseOnce sync.Once
			app.SetLevel(logrus.InfoLevel)
			logger.SetOutput(ordinaryBlockedWriter{barrier})
			if kind == "formatter" {
				app.SetFormatter(ordinaryBlockedFormatter{Formatter: oldFormatter, barrier: barrier})
			}
			d := &ordinaryDispatcher{queue: make(chan ordinaryBatch, 1), log: logOrdinaryBatch}
			workerExited, businessExited := make(chan struct{}), make(chan struct{})
			go func() { defer close(workerExited); d.run() }()
			businessStarted := false
			defer func() {
				releaseOnce.Do(func() { close(barrier.release) })
				close(d.queue)
				select {
				case <-workerExited:
				case <-time.After(5 * time.Second):
					t.Error("diagnostic worker did not reclaim after sink release")
				}
				if businessStarted {
					select {
					case <-businessExited:
					case <-time.After(5 * time.Second):
						t.Error("synchronous business log did not return after sink release")
					}
				}
				logger.SetOutput(oldOut)
				app.SetFormatter(oldFormatter)
				app.SetLevel(oldLevel)
			}()
			d.submit(ordinaryBatch{fields: []map[string]interface{}{{"answer_complete": true}}})
			select {
			case <-barrier.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("diagnostic report did not enter its controlled sink")
			}
			businessStarted = true
			go ordinarySharedWriterBusinessLog(businessExited)
			deadline, tick := time.NewTimer(5*time.Second), time.NewTicker(time.Millisecond)
			defer deadline.Stop()
			defer tick.Stop()
			blocked := false
		observe:
			for {
				buffer := make([]byte, 128*1024)
				n := runtime.Stack(buffer, true)
				for _, stack := range strings.Split(string(buffer[:n]), "\n\n") {
					if strings.Contains(stack, "ordinarySharedWriterBusinessLog") &&
						strings.Contains(stack, "logrus") && strings.Contains(stack, "Mutex") {
						blocked = true
						break observe
					}
				}
				select {
				case <-businessExited:
					break observe
				case <-deadline.C:
					break observe
				case <-tick.C:
				}
			}
			require.True(t, blocked,
				"the other log's stack must actually wait for the shared mutex, not just miss a scheduling slot")
			releaseOnce.Do(func() { close(barrier.release) })
			select {
			case <-businessExited:
			case <-time.After(5 * time.Second):
				t.Fatal("other log remained blocked after the controlled sink was released")
			}
		})
	}
}
