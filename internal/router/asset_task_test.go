package router

import (
	"context"
	"errors"
	"testing"

	"github.com/Tencent/WeKnora/internal/middleware/asynqdl"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
)

type assetTaskTestRepository struct {
	interfaces.KnowledgeRepository
	admit       func(context.Context, uint64, string, string, int64) (context.Context, bool, error)
	destructive func() error
}

func (r *assetTaskTestRepository) AssetTaskContext(
	ctx context.Context, tenant uint64, id, chunk string, version int64,
) (context.Context, bool, error) {
	return r.admit(ctx, tenant, id, chunk, version)
}

func (r *assetTaskTestRepository) CheckAssetDestructiveTask(context.Context, uint64, string, []string) error {
	return r.destructive()
}

type assetTaskTestService struct {
	interfaces.KnowledgeService
	repo interfaces.KnowledgeRepository
}

func (s assetTaskTestService) GetRepository() interfaces.KnowledgeRepository { return s.repo }

func TestAssetWorkerFenceRejectsStaleWithoutRetrying(t *testing.T) {
	for _, denial := range []error{types.ErrAssetNotVisible, types.ErrAssetTaskSuperseded} {
		t.Run(denial.Error(), func(t *testing.T) {
			repo := &assetTaskTestRepository{admit: func(
				ctx context.Context, tenant uint64, id, chunk string, version int64,
			) (context.Context, bool, error) {
				require.EqualValues(t, 7, tenant)
				require.Equal(t, "doc", id)
				require.Empty(t, chunk)
				require.EqualValues(t, 3, version)
				return ctx, false, denial
			}}
			calls := 0
			handler := withAssetTaskFence(assetTaskTestService{repo: repo}, func(context.Context, *asynq.Task) error {
				calls++
				return nil
			})
			task := asynq.NewTask(types.TypeDocumentProcess,
				[]byte(`{"tenant_id":7,"knowledge_id":"doc","lifecycle_version":3}`))
			require.NoError(t, handler(context.Background(), task))
			require.Zero(t, calls)
		})
	}
}

func TestAssetWorkerFencePassesSnapshotAndRetriesDatabaseFailure(t *testing.T) {
	databaseFailure := errors.New("synthetic database unavailable")
	repo := &assetTaskTestRepository{}
	repo.admit = func(ctx context.Context, _ uint64, id, _ string, version int64) (context.Context, bool, error) {
		return types.WithAssetTaskFence(ctx, id, version), true, nil
	}
	calls := 0
	handler := withAssetTaskFence(assetTaskTestService{repo: repo}, func(ctx context.Context, _ *asynq.Task) error {
		id, version, ok := types.AssetTaskFence(ctx)
		require.True(t, ok)
		require.Equal(t, "doc", id)
		require.EqualValues(t, 3, version)
		calls++
		return nil
	})
	task := asynq.NewTask(types.TypeDocumentProcess,
		[]byte(`{"tenant_id":7,"knowledge_id":"doc","lifecycle_version":3}`))
	require.NoError(t, handler(context.Background(), task))
	require.Equal(t, 1, calls)
	repo.admit = func(ctx context.Context, _ uint64, _, _ string, _ int64) (context.Context, bool, error) {
		return ctx, false, databaseFailure
	}
	require.ErrorIs(t, handler(context.Background(), task), databaseFailure)
	require.Equal(t, 1, calls)
}

func TestAssetWorkerBlocksLegacyDestructionBeforeHandler(t *testing.T) {
	repo := &assetTaskTestRepository{destructive: func() error { return types.ErrAssetTaskSuperseded }}
	handler := withAssetTaskFence(assetTaskTestService{repo: repo}, func(context.Context, *asynq.Task) error {
		t.Fatal("legacy destruction reached handler")
		return nil
	})
	for _, kind := range []string{types.TypeKnowledgeListDelete, types.TypeKBDelete} {
		require.NoError(t, handler(context.Background(), asynq.NewTask(kind,
			[]byte(`{"tenant_id":7,"knowledge_ids":["doc"],"knowledge_base_id":"kb"}`))))
	}
}

func TestAssetWorkerMidHandlerSupersededSkipsFailureCallback(t *testing.T) {
	failures := []error{
		types.ErrAssetNotVisible, types.ErrAssetTaskSuperseded, errors.New("provider unavailable"),
	}
	for _, failure := range failures {
		t.Run(failure.Error(), func(t *testing.T) {
			admit := func(ctx context.Context, _ uint64, id, _ string, version int64) (context.Context, bool, error) {
				return types.WithAssetTaskFence(ctx, id, version), true, nil
			}
			repo := &assetTaskTestRepository{admit: admit}
			calls, callbacks := 0, 0
			handler := withAssetTaskFence(assetTaskTestService{repo: repo}, func(context.Context, *asynq.Task) error {
				calls++
				return errors.Join(errors.New("write rejected"), failure)
			})
			onFailure := func(context.Context, *asynq.Task, error) { callbacks++ }
			wrapped := asynqdl.MiddlewareWithCallback(nil, onFailure)(asynq.HandlerFunc(handler))
			err := wrapped.ProcessTask(context.Background(), asynq.NewTask(types.TypeDocumentProcess,
				[]byte(`{"tenant_id":7,"knowledge_id":"doc","lifecycle_version":3}`)))
			require.Equal(t, 1, calls)
			if errors.Is(failure, types.ErrAssetNotVisible) || errors.Is(failure, types.ErrAssetTaskSuperseded) {
				require.NoError(t, err)
				require.Zero(t, callbacks)
			} else {
				require.ErrorIs(t, err, failure)
				require.Equal(t, 1, callbacks)
			}
		})
	}
}
