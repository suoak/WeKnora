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
	admit func(context.Context, uint64, string, string, int64) (context.Context, bool, error)
	batch func(
		context.Context, uint64, string, []string, []string, types.AssetTaskContext,
	) (context.Context, []string, []string, error)
	destructive func() error
}

func (r *assetTaskTestRepository) AssetTaskContext(
	ctx context.Context, tenant uint64, id, chunk string, version int64,
) (context.Context, bool, error) {
	return r.admit(ctx, tenant, id, chunk, version)
}

func (r *assetTaskTestRepository) AssetBatchTaskContext(
	ctx context.Context, tenant uint64, kb string, ids, chunks []string, proof types.AssetTaskContext,
) (context.Context, []string, []string, error) {
	return r.batch(ctx, tenant, kb, ids, chunks, proof)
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

func TestAssetWorkerFenceCoalescedKBvsScopedBatch(t *testing.T) {
	for _, kind := range []string{types.TypeWikiIngest, types.TypeWikiFinalize} {
		t.Run(kind, func(t *testing.T) {
			// Stale Resources on a KB-only trigger hijack admission into batch mode;
			// if that stale resource was trashed, the entire KB follow-up is dropped.
			staleRepo := &assetTaskTestRepository{
				admit: func(context.Context, uint64, string, string, int64) (context.Context, bool, error) {
					t.Fatal("stale Resources bypassed AssetBatchTaskContext")
					return nil, false, nil
				},
				batch: func(
					ctx context.Context, _ uint64, kb string, ids, _ []string, proof types.AssetTaskContext,
				) (context.Context, []string, []string, error) {
					require.Equal(t, "kb", kb)
					require.Nil(t, ids)
					require.Contains(t, proof.Resources, "trashed")
					return ctx, nil, nil, nil
				},
			}
			calls := 0
			staleHandler := withAssetTaskFence(assetTaskTestService{repo: staleRepo},
				func(context.Context, *asynq.Task) error {
					calls++
					return nil
				})
			stalePayload := []byte(`{"tenant_id":7,"knowledge_base_id":"kb","lifecycle_version":3,` +
				`"asset_resources":{"trashed":{"tenant_id":7,"kb_id":"kb","version":3}}}`)
			require.NoError(t, staleHandler(context.Background(), asynq.NewTask(kind, stalePayload)))
			require.Zero(t, calls)

			// A normalized KB-coalesced trigger (empty KnowledgeID and AssetTaskContext)
			// bypasses stale resource proofs so the worker dynamically proves live rows.
			type kbScopeKey struct{}
			kbRepo := &assetTaskTestRepository{
				admit: func(
					ctx context.Context, tenant uint64, id, chunk string, version int64,
				) (context.Context, bool, error) {
					require.EqualValues(t, 7, tenant)
					require.Empty(t, id)
					require.Empty(t, chunk)
					require.Zero(t, version)
					return context.WithValue(types.WithLegacyReadScope(ctx), kbScopeKey{}, true), true, nil
				},
				batch: func(
					context.Context, uint64, string, []string, []string, types.AssetTaskContext,
				) (context.Context, []string, []string, error) {
					t.Fatal("normalized KB trigger entered AssetBatchTaskContext")
					return nil, nil, nil, nil
				},
			}
			kbHandler := withAssetTaskFence(assetTaskTestService{repo: kbRepo},
				func(ctx context.Context, _ *asynq.Task) error {
					marked, _ := ctx.Value(kbScopeKey{}).(bool)
					require.True(t, marked)
					_, _, fenced := types.AssetTaskFence(ctx)
					require.False(t, fenced)
					_, hasRes := types.AssetTaskResources(ctx)
					require.False(t, hasRes)
					calls++
					return nil
				})
			require.NoError(t, kbHandler(context.Background(), asynq.NewTask(kind,
				[]byte(`{"tenant_id":7,"knowledge_base_id":"kb"}`))))
			require.Equal(t, 1, calls)
		})
	}

	// Single-document recovery triggers carrying exact Resources remain fenced.
	exactRepo := &assetTaskTestRepository{
		admit: func(context.Context, uint64, string, string, int64) (context.Context, bool, error) {
			t.Fatal("exact Resources skipped AssetBatchTaskContext")
			return nil, false, nil
		},
		batch: func(
			ctx context.Context, tenant uint64, kb string, ids, _ []string, proof types.AssetTaskContext,
		) (context.Context, []string, []string, error) {
			require.EqualValues(t, 7, tenant)
			require.Equal(t, "kb", kb)
			require.Equal(t, []string{"doc"}, ids)
			require.Contains(t, proof.Resources, "doc")
			ctx = types.WithAssetTaskFence(ctx, "doc", 5)
			return ctx, []string{"doc"}, nil, nil
		},
	}
	exactCalls := 0
	exactHandler := withAssetTaskFence(assetTaskTestService{repo: exactRepo},
		func(ctx context.Context, _ *asynq.Task) error {
			id, version, ok := types.AssetTaskFence(ctx)
			require.True(t, ok)
			require.Equal(t, "doc", id)
			require.EqualValues(t, 5, version)
			exactCalls++
			return nil
		})
	exactPayload := []byte(`{"tenant_id":7,"knowledge_base_id":"kb","knowledge_id":"doc",` +
		`"recovery_plan_id":"plan-1","lifecycle_version":5,` +
		`"asset_resources":{"doc":{"tenant_id":7,"kb_id":"kb","version":5}}}`)
	require.NoError(t, exactHandler(context.Background(), asynq.NewTask(types.TypeWikiIngest, exactPayload)))
	require.Equal(t, 1, exactCalls)
}
