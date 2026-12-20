package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestAssetOrdinaryEmbeddingRepublishPreservesPersistedGeneration(t *testing.T) {
	for _, version := range []int64{0, 3} {
		parent := types.DocumentProcessPayload{
			AssetTaskContext: types.AssetTaskContext{LifecycleVersion: version},
			TenantID:         7, KnowledgeID: "doc", KnowledgeBaseID: "kb", Attempt: 2,
		}
		plan := types.OrdinaryEmbeddingPlan{
			Version: 1, Task: parent, Dimension: 3,
			SourceStamp: strings.Repeat("a", 64), ConfigStamp: strings.Repeat("b", 64),
			KBStamp: strings.Repeat("c", 64), Inputs: make([]types.OrdinaryEmbeddingInput, 1000),
		}
		persisted, err := json.Marshal(plan)
		require.NoError(t, err)
		op := &types.TaskPendingOp{
			ID: 19, TenantID: 7, Scope: types.OrdinaryEmbeddingScope,
			ScopeID: "doc", TaskType: types.TypeDocumentProcess, DedupKey: "2", Payload: persisted,
		}
		decoded, err := repository.DecodeOrdinaryEmbedding(op)
		require.NoError(t, err)
		require.Equal(t, version, decoded.Task.LifecycleVersion)
		queue := &dispatchQueue{}
		svc := &knowledgeService{task: queue}
		// Recovery has no observed version. Repeated publication preserves the
		// committed snapshot and leaves the persisted plan byte-for-byte intact.
		for range 2 {
			require.NoError(t, svc.publishOrdinaryEmbedding(context.Background(), op))
		}
		require.Equal(t, persisted, []byte(op.Payload))
		for _, task := range queue.snapshot() {
			var payload types.DocumentProcessPayload
			require.NoError(t, json.Unmarshal(task.Payload(), &payload))
			require.Equal(t, version, payload.LifecycleVersion)
			require.EqualValues(t, 19, payload.OrdinaryEmbeddingID)
		}
		before := len(queue.snapshot())
		require.ErrorIs(t, svc.publishOrdinaryEmbedding(types.WithAssetTaskFence(context.Background(), "doc", 4), op),
			types.ErrAssetTaskSuperseded)
		require.Len(t, queue.snapshot(), before)
	}
}

func TestAssetDurablePostProcessInheritsParentGeneration(t *testing.T) {
	for _, version := range []int64{0, 3} {
		parent := types.DocumentProcessPayload{
			AssetTaskContext: types.AssetTaskContext{LifecycleVersion: version},
			TenantID:         7, KnowledgeID: "doc", KnowledgeBaseID: "kb", Attempt: 2,
		}
		queue := &dispatchQueue{}
		svc := &knowledgeService{task: queue}
		contexts := []context.Context{
			context.Background(), types.WithAssetTaskFence(context.Background(), "doc", version),
		}
		for _, ctx := range contexts {
			require.NoError(t, svc.publishDurablePostProcess(ctx, &types.TaskPendingOp{}, parent))
		}
		for _, task := range queue.snapshot() {
			var post types.KnowledgePostProcessPayload
			require.NoError(t, json.Unmarshal(task.Payload(), &post))
			require.Equal(t, version, post.LifecycleVersion)
			require.Equal(t, parent.Attempt, post.Attempt)
		}
		require.ErrorIs(t, svc.publishDurablePostProcess(types.WithAssetTaskFence(context.Background(), "doc", 4),
			&types.TaskPendingOp{}, parent), types.ErrAssetTaskSuperseded)
		require.Len(t, queue.snapshot(), 2)
	}
}
