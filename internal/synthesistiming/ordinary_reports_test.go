package synthesistiming

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOrdinaryReportsDetachBoundAndSubmitOnce(t *testing.T) {
	parent, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx, reports := BeginOrdinaryReports(parent)
	var received []ordinaryBatch
	reports.publish = func(batch ordinaryBatch) { received = append(received, batch) }
	fields := map[string]interface{}{"answer_complete": true, "elapsed_ns": int64(7), "cause": "none"}
	fields["error_object"] = errors.New("PRIVATE_ERROR")
	fields["context_object"] = ctx
	RecordOrdinaryReport(ctx, fields)
	fields["elapsed_ns"] = int64(99)
	for i := 1; i < ordinaryReportCapacity+3; i++ {
		RecordOrdinaryReport(ctx, map[string]interface{}{"elapsed_ns": int64(i)})
	}
	cancel()
	_, flush := DeferOrdinaryReports(ctx)
	flush()
	_, submitNested := DeferAsyncOrdinaryReports(ctx)
	submitNested()
	require.Empty(t, received, "the nested engine cannot flush its QA owner's reports")
	reports.SubmitOrdinaryReports()
	reports.SubmitOrdinaryReports()
	RecordOrdinaryReport(ctx, fields)
	require.Len(t, received, 1)
	require.Len(t, received[0].fields, ordinaryReportCapacity)
	require.Equal(t, uint64(3), received[0].dropped)
	require.Equal(t, int64(7), received[0].fields[0]["elapsed_ns"])
	require.NotContains(t, received[0].fields[0], "error_object")
	require.NotContains(t, received[0].fields[0], "context_object")
	require.Empty(t, reports.batch.fields, "submission releases the request-local snapshots")
	freshCtx, fresh := BeginOrdinaryReports(ctx)
	RecordOrdinaryReport(freshCtx, map[string]interface{}{"elapsed_ns": int64(1)})
	require.Len(t, fresh.take().fields, 1, "a later QA never reuses a closed owner")
}

func TestOrdinaryDispatcherBlockedSinkRemainsBoundedAndReclaims(t *testing.T) {
	entered, release, exited := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var once sync.Once
	var received []ordinaryBatch
	d := &ordinaryDispatcher{queue: make(chan ordinaryBatch, 1)}
	d.log = func(batch ordinaryBatch) {
		if len(received) == 0 {
			close(entered)
			<-release
		}
		received = append(received, batch)
	}
	go func() { defer close(exited); d.run() }()
	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			close(d.queue)
			once.Do(func() { close(release) })
			<-exited
		})
	}
	defer stop()
	batch := ordinaryBatch{fields: []map[string]interface{}{{"elapsed_ns": int64(1)}}}
	d.submit(batch)
	<-entered
	d.submit(batch) // The only queued batch.
	for i := 0; i < 3; i++ {
		d.submit(batch) // Must return without waiting for the blocked sink.
	}
	require.Len(t, d.queue, 1)
	require.Equal(t, uint64(3), d.dropped.Load())
	stop()
	require.Len(t, received, 2)
	require.Equal(t, uint64(3), received[1].dropped, "overflow is explicit when delivery resumes")
}
