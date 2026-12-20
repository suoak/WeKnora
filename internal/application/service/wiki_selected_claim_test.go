package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
)

func TestWikiSelectedClaimRetainsNativeOwnershipAndAbortCleanup(t *testing.T) {
	f := fixture.New(t)
	f.PreparePublished(t)
	ctx := types.WithExecutionTenant(context.Background(), 1)
	repo := repository.NewTaskPendingOpsRepository(f.DB)
	s := &wikiIngestService{pendingRepo: repo}
	var rows []*types.TaskPendingOp
	for _, id := range []string{"selected", "other"} {
		raw, err := json.Marshal(WikiPendingOp{KnowledgeID: id, Op: WikiOpIngest, Attempt: 7})
		require.NoError(t, err)
		row := &types.TaskPendingOp{
			TenantID: 1, TaskType: wikiTaskType, Scope: wikiTaskScope,
			ScopeID: "public-two", DedupKey: id, Op: WikiOpIngest, Payload: raw, FailCount: 2,
		}
		require.NoError(t, repo.Enqueue(ctx, row))
		rows = append(rows, row)
	}
	lifecycle := &wikiClaimLifecycle{}
	parent, cancel := context.WithCancel(context.WithValue(ctx, wikiClaimLifecycleKey{}, lifecycle))
	ops, ids, claims, err := s.claimSelectedWikiWithOwnership(parent, "public-two", "selected")
	require.NoError(t, err)
	require.Len(t, ops, 1)
	require.Equal(t, "selected", ops[0].KnowledgeID)
	require.Equal(t, []int64{rows[0].ID}, ids)
	require.Contains(t, claims, rows[0].ID)
	require.NotContains(t, claims, rows[1].ID)
	// The ordinary shutdown lifecycle can release the selected claim even
	// after cancellation, without clearing progress or changing the failure budget.
	cancel()
	lifecycle.finish()
	for _, row := range rows {
		var stored types.TaskPendingOp
		require.NoError(t, f.DB.First(&stored, row.ID).Error)
		require.Nil(t, stored.ClaimedAt)
		require.Equal(t, row.FailCount, stored.FailCount)
		require.JSONEq(t, string(row.Payload), string(stored.Payload))
	}
}

func TestWikiSelectedFollowUpsReturnToKnowledgeBaseScope(t *testing.T) {
	for name, schedule := range map[string]func(*wikiIngestService, context.Context, WikiIngestPayload){
		"capped":         (*wikiIngestService).scheduleCappedRetry,
		"finalize":       (*wikiIngestService).scheduleFinalize,
		"finalize-retry": (*wikiIngestService).scheduleFinalizeRetry,
		"stale": func(s *wikiIngestService, c context.Context, p WikiIngestPayload) {
			s.scheduleStaleClaimRecheck(c, p)
		},
		"follow-up": func(s *wikiIngestService, c context.Context, p WikiIngestPayload) {
			s.scheduleFollowUp(c, p, wikiFollowUpDelay, 10, 1, false)
		},
		"follow-up-recheck": func(s *wikiIngestService, c context.Context, p WikiIngestPayload) {
			s.scheduleFollowUpRecheck(c, p)
		},
		"conflict-follow-up": func(s *wikiIngestService, c context.Context, p WikiIngestPayload) {
			s.scheduleConflictFollowUp(c, p, time.Minute)
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, queue := newFollowUpTestService(t, 3)
			payload := WikiIngestPayload{
				TracingContext: types.TracingContext{
					LangfuseTraceID:     "trace-1",
					LangfuseTraceparent: "00-0123456789abcdef0123456789abcdef-0123456789abcdef-01",
				},
				AssetTaskContext: types.AssetTaskContext{
					LifecycleVersion: 9,
					DispatchKey:      "stale-dispatch",
					Resources: map[string]types.AssetTaskResource{
						"selected": {TenantID: 1, KBID: "kb", Version: 9},
					},
				},
				TenantID:        1,
				KnowledgeBaseID: "kb",
				KnowledgeID:     "selected",
				Language:        "zh-CN",
			}
			ctx := types.WithAssetTaskFence(types.WithLegacyReadScope(context.Background()), "selected", 9)
			schedule(s, ctx, payload)
			require.NotEmpty(t, queue.tasks)
			for _, task := range queue.tasks {
				var raw map[string]any
				require.NoError(t, json.Unmarshal(task.Payload(), &raw))
				_, hasKnowledgeID := raw["knowledge_id"]
				_, hasLifecycleVersion := raw["lifecycle_version"]
				_, hasAssetResources := raw["asset_resources"]
				_, hasDispatchKey := raw["asset_dispatch_key"]
				require.False(t, hasKnowledgeID)
				require.False(t, hasLifecycleVersion)
				require.False(t, hasAssetResources)
				require.False(t, hasDispatchKey)

				var next WikiIngestPayload
				require.NoError(t, json.Unmarshal(task.Payload(), &next))
				require.Empty(t, next.KnowledgeID)
				require.Empty(t, next.RecoveryPlanID)
				require.False(t, next.PageRefreshOnly)
				require.Zero(t, next.LifecycleVersion)
				require.Nil(t, next.Resources)
				require.Empty(t, next.DispatchKey)
				require.Equal(t, payload.TenantID, next.TenantID)
				require.Equal(t, payload.KnowledgeBaseID, next.KnowledgeBaseID)
				require.Equal(t, payload.Language, next.Language)
				require.Equal(t, payload.TracingContext, next.TracingContext)
			}
			require.Equal(t, "selected", payload.KnowledgeID, "the caller's identity stays immutable")
			require.EqualValues(t, 9, payload.LifecycleVersion)
			require.Len(t, payload.Resources, 1)
		})
	}
}

func TestWikiSelectedRecoveryRetryRetainsSingleDocumentScope(t *testing.T) {
	for _, pageRefreshOnly := range []bool{false, true} {
		name := map[bool]string{false: "ingest", true: "page-refresh"}[pageRefreshOnly]
		t.Run(name, func(t *testing.T) {
			s, queue := newFollowUpTestService(t, 1)
			payload := WikiIngestPayload{
				TracingContext: types.TracingContext{LangfuseTraceID: "trace-recovery"},
				AssetTaskContext: types.AssetTaskContext{
					LifecycleVersion: 9,
					Resources: map[string]types.AssetTaskResource{
						"selected": {TenantID: 1, KBID: "kb", Version: 9},
					},
				},
				TenantID:        1,
				KnowledgeBaseID: "kb",
				KnowledgeID:     "selected",
				RecoveryPlanID:  "plan-1",
				PageRefreshOnly: pageRefreshOnly,
				Language:        "en-US",
			}
			s.scheduleCappedRetry(types.WithAssetTaskFence(context.Background(), "selected", 9), payload)
			require.Len(t, queue.tasks, 1)
			expectedType := types.TypeWikiIngest
			if pageRefreshOnly {
				expectedType = types.TypeWikiPageRefresh
			}
			require.Equal(t, expectedType, queue.tasks[0].Type())
			var next WikiIngestPayload
			require.NoError(t, json.Unmarshal(queue.tasks[0].Payload(), &next))
			require.Equal(t, "plan-1", next.RecoveryPlanID)
			require.Equal(t, "selected", next.KnowledgeID)
			require.Equal(t, pageRefreshOnly, next.PageRefreshOnly)
			require.EqualValues(t, 9, next.LifecycleVersion)
			require.Equal(t, payload.Resources, next.Resources)
			require.Equal(t, payload.TenantID, next.TenantID)
			require.Equal(t, payload.KnowledgeBaseID, next.KnowledgeBaseID)
			require.Equal(t, payload.Language, next.Language)
			require.Equal(t, payload.TracingContext, next.TracingContext)
		})
	}
}

func TestWikiRecoveryAndPageRefreshExcludedFromCoalescedFollowUps(t *testing.T) {
	variants := []struct {
		name            string
		recoveryPlanID  string
		pageRefreshOnly bool
	}{
		{name: "recovery-plan", recoveryPlanID: "plan-1"},
		{name: "page-refresh-only", pageRefreshOnly: true},
		{name: "recovery-and-page-refresh", recoveryPlanID: "plan-1", pageRefreshOnly: true},
	}
	schedulers := map[string]func(*wikiIngestService, context.Context, WikiIngestPayload){
		"finalize": (*wikiIngestService).scheduleFinalize,
		"rearm-finalize": func(s *wikiIngestService, c context.Context, p WikiIngestPayload) {
			_ = s.rearmFinalize(c, p)
		},
		"finalize-retry": (*wikiIngestService).scheduleFinalizeRetry,
		"stale": func(s *wikiIngestService, c context.Context, p WikiIngestPayload) {
			require.False(t, s.scheduleStaleClaimRecheck(c, p))
		},
		"follow-up": func(s *wikiIngestService, c context.Context, p WikiIngestPayload) {
			require.False(t, s.scheduleFollowUp(c, p, wikiFollowUpDelay, 10, 1, false))
		},
		"follow-up-recheck": func(s *wikiIngestService, c context.Context, p WikiIngestPayload) {
			require.False(t, s.scheduleFollowUpRecheck(c, p))
		},
		"conflict-follow-up": func(s *wikiIngestService, c context.Context, p WikiIngestPayload) {
			require.False(t, s.scheduleConflictFollowUp(c, p, time.Minute))
		},
	}
	for name, schedule := range schedulers {
		for _, v := range variants {
			t.Run(name+"/"+v.name, func(t *testing.T) {
				s, queue := newFollowUpTestService(t, 3)
				payload := WikiIngestPayload{
					TenantID:        1,
					KnowledgeBaseID: "kb",
					KnowledgeID:     "selected",
					RecoveryPlanID:  v.recoveryPlanID,
					PageRefreshOnly: v.pageRefreshOnly,
				}
				schedule(s, context.Background(), payload)
				require.Empty(t, queue.tasks)
			})
		}
	}

	// Bare PageRefreshOnly without RecoveryPlanID must not downgrade into KB backlog.
	s, queue := newFollowUpTestService(t, 3)
	s.scheduleCappedRetry(context.Background(), WikiIngestPayload{
		TenantID:        1,
		KnowledgeBaseID: "kb",
		KnowledgeID:     "selected",
		PageRefreshOnly: true,
	})
	require.Empty(t, queue.tasks)
}

func TestWikiSelectedIdentityIsValidatedBeforeServices(t *testing.T) {
	for _, id := range []string{" padded ", strings.Repeat("x", 65)} {
		raw, err := json.Marshal(WikiIngestPayload{KnowledgeID: id})
		require.NoError(t, err)
		err = (&wikiIngestService{}).ProcessWikiIngest(context.Background(), asynq.NewTask(types.TypeWikiIngest, raw))
		require.Error(t, err)
	}
}
