package service

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/alicebob/miniredis/v2"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
)

// A transport-only state recorder. Real Prepare/accounting and retry invariants
// are exercised separately by TestReparseKnowledgeEntryDurableCleanup.
type reparseAckStore struct {
	interfaces.ReparseCleanupRepository
	state       string
	transitions []string
}

func (s *reparseAckStore) TransitionReparseDispatch(
	_ context.Context,
	_ *types.KnowledgeReparseCleanup,
	from,
	to string,
) error {
	if s.state != from {
		return types.ErrReparseCleanupReview
	}
	s.transitions = append(s.transitions, from+"->"+to)
	s.state = to
	return nil
}

func TestReparseDispatchSDKExplicitOptionsEquivalent(t *testing.T) {
	for _, placement := range []string{"embedded", "explicit"} {
		t.Run(placement, func(t *testing.T) {
			server := miniredis.RunT(t)
			opt := asynq.RedisClientOpt{Addr: server.Addr()}
			client := asynq.NewClient(opt)
			t.Cleanup(func() { require.NoError(t, client.Close()) })
			inspector := asynq.NewInspector(opt)
			t.Cleanup(func() { require.NoError(t, inspector.Close()) })
			run := &types.KnowledgeReparseCleanup{
				ID: "synthetic-cleanup", State: "accounted", DispatchState: "ready", ExecutionState: "unclaimed",
				TaskID: "synthetic-stable-id", TaskQueue: "synthetic-reparse",
				TaskPayload: []byte(`{"knowledge_id":"synthetic-doc","attempt":2}`),
			}
			if placement == "embedded" {
				// Reproduce the old SDK call exactly: real Asynq honors task opts.
				info, err := client.Enqueue(asynq.NewTask(types.TypeDocumentProcess, run.TaskPayload,
					documentProcessTaskOptions(
						nil, asynq.TaskID(run.TaskID), asynq.Queue(run.TaskQueue), asynq.MaxRetry(0),
					)...))
				require.NoError(t, err)
				require.True(t, matchesReparseDispatch(run, info))
				require.Zero(t, info.MaxRetry)
			} else {
				// Exercise the actual revised producer with a real SDK client.
				store := &reparseAckStore{state: "ready"}
				s := &knowledgeService{task: client}
				require.NoError(t, s.sendReparseIntent(context.Background(), store, run))
				require.Equal(t, []string{"ready->sending", "sending->queued"}, store.transitions)
				require.Equal(t, "queued", store.state)
			}
			// An independent SDK read must confirm all four frozen fields.
			persisted, err := inspector.GetTaskInfo(run.TaskQueue, run.TaskID)
			require.NoError(t, err)
			require.True(t, matchesReparseDispatch(run, persisted))
			require.Zero(t, persisted.MaxRetry)
			require.Equal(t, asynq.TaskStatePending, persisted.State)
		})
	}
}

func TestReparseDispatchRequiresEveryExactAckField(t *testing.T) {
	run := &types.KnowledgeReparseCleanup{
		TaskID: "synthetic-id", TaskQueue: "synthetic-queue",
		TaskPayload: []byte(`{"synthetic":true}`),
	}
	good := asynq.TaskInfo{
		ID: run.TaskID, Queue: run.TaskQueue, Type: types.TypeDocumentProcess,
		Payload: append([]byte(nil), run.TaskPayload...),
	}
	require.True(t, matchesReparseDispatch(run, &good))
	require.False(t, matchesReparseDispatch(run, nil))
	for _, field := range []string{"id", "queue", "type", "payload"} {
		t.Run(field, func(t *testing.T) {
			bad := good
			switch field {
			case "id":
				bad.ID = "synthetic-other-id"
			case "queue":
				bad.Queue = "synthetic-other-queue"
			case "type":
				bad.Type = "synthetic-other-type"
			case "payload":
				bad.Payload = append(append([]byte(nil), good.Payload...), ' ')
			}
			require.False(t, matchesReparseDispatch(run, &bad))
		})
	}
}

type reparseAckRepository struct {
	interfaces.KnowledgeRepository
	interfaces.ReparseCleanupRepository
}

type reparseAckNoInspector struct{ interfaces.TaskInspector }

func TestReparseDispatchRefusesNonExactInspectorBeforePrepare(t *testing.T) {
	s := &knowledgeService{
		repo:          reparseAckRepository{},
		task:          &reparseEntryQueue{tasks: make(map[[2]string]*asynq.TaskInfo)},
		taskInspector: reparseAckNoInspector{},
	}
	// Nil embedded repository methods panic if readiness/Prepare is reached.
	_, err := s.reparseDurableOrdinary(
		context.Background(), &types.Knowledge{ID: "synthetic-doc"}, &types.KnowledgeBase{ID: "synthetic-kb"}, nil,
	)
	require.ErrorIs(t, err, types.ErrReparseCleanupReview)
}
