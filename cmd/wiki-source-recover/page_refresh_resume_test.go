package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/models/physicalcall"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestWikiSinglePageArchiveIdentityGuards(t *testing.T) {
	payload, err := json.Marshal(sourceTrigger{
		TenantID: 1, KnowledgeBaseID: "kb", KnowledgeID: "source", RecoveryPlanID: strings.Repeat("a", 64),
		PageRefreshOnly: true,
	})
	require.NoError(t, err)
	base := asynq.TaskInfo{
		ID: "exact-archive", Type: types.TypeWikiPageRefresh, State: asynq.TaskStateArchived,
		Payload: payload, LastErr: repository.ErrWikiMCPInputsChanged.Error(),
	}
	_, err = inspectArchivedPageRefresh(&base, 1, "kb", "source")
	require.NoError(t, err)
	for _, alter := range []func(*asynq.TaskInfo){
		func(v *asynq.TaskInfo) { v.Type = types.TypeWikiIngest },
		func(v *asynq.TaskInfo) { v.State = asynq.TaskStateActive },
		func(v *asynq.TaskInfo) { v.LastErr = "unknown provider outcome" },
		func(v *asynq.TaskInfo) { v.MaxRetry = 1 },
		func(v *asynq.TaskInfo) { v.Payload = []byte(`{}`) },
	} {
		changed := base
		alter(&changed)
		_, err := inspectArchivedPageRefresh(&changed, 1, "kb", "source")
		require.Error(t, err)
	}
	_, err = inspectArchivedPageRefresh(&base, 2, "kb", "source")
	require.Error(t, err)
	_, err = inspectArchivedPageRefresh(&base, 1, "other-kb", "source")
	require.Error(t, err)
	_, err = inspectArchivedPageRefresh(&base, 1, "kb", "another-source")
	require.Error(t, err)
}

func exerciseSinglePageArchiveResume(t *testing.T, db *gorm.DB, inspector *asynq.Inspector,
	options asynq.RedisClientOpt, original *asynq.TaskInfo, page *types.WikiPage, sourceBefore types.Knowledge,
) {
	t.Helper()
	server := asynq.NewServer(options, asynq.Config{Concurrency: 1, Queues: map[string]int{types.QueueWiki: 1}})
	mux := asynq.NewServeMux()
	mux.HandleFunc(types.TypeWikiPageRefresh, func(context.Context, *asynq.Task) error {
		return repository.ErrWikiMCPInputsChanged // exact pre-model guard; no HTTP or SQL worker mutation
	})
	require.NoError(t, server.Start(mux))
	defer server.Shutdown()
	require.Eventually(t, func() bool {
		info, err := inspector.GetTaskInfo(types.QueueWiki, original.ID)
		return err == nil && info.State == asynq.TaskStateArchived
	}, 15*time.Second, 20*time.Millisecond)
	server.Shutdown()
	inspect := func(expected, dir string, apply bool) (map[string]any, error) {
		return prepareSinglePageRefreshResume(context.Background(), db, 1, "public-two", "public-two-doc",
			page.ID, original.ID, expected, dir, apply)
	}
	preview, err := inspect("", "", false)
	require.NoError(t, err)
	reviewed := preview["snapshot"].(string)
	plan := preview["preview"].(*repository.WikiSinglePageRefreshPreview).Plan
	var before []types.TaskPendingOp
	require.NoError(t, db.Order("id").Find(&before).Error)
	_, err = inspect("incorrect-snapshot", t.TempDir(), true)
	require.Error(t, err)
	archived, err := inspector.GetTaskInfo(types.QueueWiki, original.ID)
	require.NoError(t, err)
	require.Equal(t, asynq.TaskStateArchived, archived.State)
	_, err = inspect(reviewed, t.TempDir(), true)
	require.Error(t, err, "an existing non-private directory cannot receive an intent")
	resumed, err := inspect(reviewed, filepath.Join(t.TempDir(), "private-receipts"), true)
	require.NoError(t, err)
	require.Equal(t, true, resumed["apply"])
	again, err := inspector.GetTaskInfo(types.QueueWiki, original.ID)
	require.NoError(t, err)
	require.Equal(t, asynq.TaskStatePending, again.State)
	require.Equal(t, original.Payload, again.Payload)
	require.Equal(t, original.ID, again.ID)
	require.Zero(t, again.MaxRetry)
	_, err = inspect(reviewed, t.TempDir(), true)
	require.Error(t, err, "a second apply cannot duplicate a live delivery")
	var after []types.TaskPendingOp
	require.NoError(t, db.Order("id").Find(&after).Error)
	require.Equal(t, before, after, "original operation, attempt, fail count and budget remain intact")
	var sourceAfter types.Knowledge
	require.NoError(t, db.First(&sourceAfter, "id=?", sourceBefore.ID).Error)
	require.Equal(t, sourceBefore, sourceAfter)
	var calls int64
	require.NoError(t, db.Table("physical_model_calls").Count(&calls).Error)
	require.Zero(t, calls)
	// Even a committed admission without an HTTP result prevents continuation.
	recorder := repository.NewPhysicalModelRecorder(db)
	require.NoError(t, recorder.Start(context.Background(), physicalcall.Started{
		PhysicalCallID: strings.Repeat("d", 32), StartedAt: time.Now().UTC(),
		Metadata: physicalcall.Metadata{
			TenantID: 1, KnowledgeBaseID: "public-two", ModelID: "synthetic-model", LogicalOperationID: "one-call",
			DocumentIDs: []string{"public-two-doc"}, WikiPageID: page.ID, WikiPageSlug: page.Slug,
			RecoveryPlanID: plan.PlanID, RecoveryKnowledgeID: plan.KnowledgeID,
			RecoverySourceVersion: plan.SourceVersion,
		},
	}))
	_, err = repository.InspectWikiSinglePageRefreshResume(context.Background(), db, 1, "public-two",
		"public-two-doc", page.ID, plan.PlanID)
	require.Error(t, err, "any existing physical admission forbids this pre-model continuation")
}
