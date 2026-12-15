package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/recycle"
	"github.com/Tencent/WeKnora/internal/common/wikilock"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/alicebob/miniredis/v2"
	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestWikiAssetRepairDefaultOffSanitizesAndSerializes(t *testing.T) {
	db, svc, _ := wikiPublishedSourceRefreshFixture(t, true)
	db, err := types.EnableAssetLifecycleGuards(db)
	require.NoError(t, err)
	svc.wikiService.(*wikiPageService).repo = repository.NewWikiPageRepository(db)
	svc.knowledgeSvc.(*knowledgeService).config.PersonalMCP.Enabled = false
	require.NoError(t, db.AutoMigrate(&types.TaskPendingOp{}))
	ctx := types.WithExecutionTenant(context.Background(), 1)
	var source types.Knowledge
	require.NoError(t, db.First(&source, "id=?", "public-two-doc").Error)
	_, err = recycle.New(db).Trash(ctx, recycle.TrashCommand{
		TenantID: 1, KBID: "public-two", ActorID: "A", OperationID: "default-off-trash",
		Items: []recycle.Selection{{ID: source.ID, UpdatedAt: source.UpdatedAt}},
	})
	require.NoError(t, err)
	proof, err := svc.personalWikiProofContext(ctx, "public-two", "other-current")
	require.NoError(t, err)
	var ops []WikiPendingOp
	var ids []int64
	var originals [][]byte
	for _, op := range []WikiPendingOp{
		{
			Op: "ingest", KnowledgeID: "other-current", DocTitle: "HISTORICAL_PRIVATE_TITLE",
			DocSummary: "HISTORICAL_PRIVATE_BODY", PageSlugs: []string{"private/old"}, FolderIDs: []string{"secret"},
		},
		{Op: "retract", KnowledgeID: source.ID, DocSummary: "TRASHED_PRIVATE_BODY"},
	} {
		raw, marshalErr := json.Marshal(op)
		require.NoError(t, marshalErr)
		row := types.TaskPendingOp{
			TenantID: 1, TaskType: "wiki:ingest", Scope: "knowledge_base",
			ScopeID: "public-two", Op: op.Op, DedupKey: op.KnowledgeID, Payload: raw,
		}
		require.NoError(t, db.Create(&row).Error)
		op.dbID = row.ID
		ops, ids, originals = append(ops, op), append(ids, row.ID), append(originals, raw)
	}
	kept, keptIDs, err := svc.selectWikiPending(proof, "public-two", ops, ids, nil)
	require.NoError(t, err)
	require.Equal(t, ids[:1], keptIDs)
	require.Len(t, kept, 1)
	require.Empty(t, kept[0].DocTitle)
	require.Empty(t, kept[0].DocSummary)
	require.Empty(t, kept[0].PageSlugs)
	require.Empty(t, kept[0].FolderIDs)
	for i, id := range ids {
		var retained types.TaskPendingOp
		require.NoError(t, db.First(&retained, "id=?", id).Error)
		require.JSONEq(t, string(originals[i]), string(retained.Payload))
		if i == 1 {
			require.Equal(t, "wiki_regeneration_archive", retained.Scope)
		}
	}
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	svc.redisClient = client
	raw, err := json.Marshal(WikiIngestPayload{TenantID: 1, KnowledgeBaseID: "public-two"})
	require.NoError(t, err)
	require.NoError(t, wikilock.With(ctx, client, "public-two", func(context.Context) error {
		err := svc.withGenerationLease(ctx, asynq.NewTask(wikiTaskType, raw),
			func(context.Context, *asynq.Task) error { t.Fatal("entered busy held KB generation"); return nil })
		require.ErrorIs(t, err, ErrWikiIngestConcurrent)
		return nil
	}))
	recorder := &followUpEnqueuerRecorder{failFrom: -1}
	svc.task = recorder
	svc.pendingRepo = &wikiPendingRepoForFollowUpTest{pending: 1000}
	require.True(t, svc.scheduleFollowUp(ctx, WikiIngestPayload{TenantID: 1, KnowledgeBaseID: "public-two"},
		time.Second, 5, 32, false))
	require.Equal(t, 1, recorder.count())
}
