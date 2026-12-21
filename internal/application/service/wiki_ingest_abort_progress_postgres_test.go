package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// A real incomplete HTTP result and a failed handoff establish the historical
// paid-but-unsettled operation without editing its budget, claim or checkpoint.
// The following ordinary delivery encounters Busy, then the same postprocess
// deadline that previously prevented failure settlement and queue progress.
func TestWikiIngestAbortProgressPostgres(t *testing.T) {
	if os.Getenv("WIKI_SELECTION_NATIVE_TEST") != "true" || os.Getenv("REDIS_ADDR") == "" {
		if os.Getenv("REQUIRE_WIKI_ABORT_PROGRESS_POSTGRES") == "1" {
			t.Fatal("ordinary abort regression requires isolated PostgreSQL and Redis")
		}
		t.Skip("isolated PostgreSQL and Redis not configured")
	}
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "true")
	t.Setenv("KNOWHUB_WIKI_PHYSICAL_CALLS", "1")
	t.Setenv("KNOWHUB_WIKI_PAGE_RECOVERY", "1")
	f := prepareWikiSelectionFixture(t)
	db := types.EnableLegacyReadGuards(f.DB)
	require.Equal(t, "postgres", db.Name())
	ctx := types.WithExecutionTenant(context.Background(), 1)
	for _, id := range []string{"abort-paid", "abort-next"} {
		addWikiSelectionDocument(t, db, id, "web", "finalizing", "enabled")
		require.NoError(t, db.Model(&types.Knowledge{}).Where("id=?", id).Updates(map[string]any{
			"pending_subtasks_count": 1, "summary_status": types.SummaryStatusCompleted,
		}).Error)
		require.NoError(t, db.Model(&types.Chunk{}).Where("knowledge_id=?", id).Update("content",
			"Verified operational policy explaining Unsealed Collision rules, responsibilities and procedures "+
				"in sufficient detail for complete Wiki extraction and citation verification.").Error)
	}
	var unknown, healthy atomic.Bool
	unknown.Store(true)
	var paidRequests atomic.Int64
	model := &onDemandTestChatModel{}
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "synthetic request unreadable", http.StatusBadRequest)
			return
		}
		var request []json.RawMessage
		var messages []chat.Message
		if json.Unmarshal(raw, &request) != nil || len(request) == 0 ||
			json.Unmarshal(request[0], &messages) != nil {
			http.Error(w, "synthetic request invalid", http.StatusBadRequest)
			return
		}
		response, err := model.Chat(r.Context(), messages, nil)
		if err != nil {
			http.Error(w, "synthetic model failure", http.StatusInternalServerError)
			return
		}
		if healthy.Load() {
			response.Content = strings.ReplaceAll(response.Content, "unsealed-collision", "healthy-progress")
			response.Content = strings.ReplaceAll(response.Content, "Unsealed Collision", "Healthy Progress")
		} else if strings.HasPrefix(response.Content, "# Unsealed Collision") {
			paidRequests.Add(1)
			if unknown.Load() {
				w.Header().Set("Content-Length", "1024")
				_, _ = io.WriteString(w, `{"content":"incomplete`)
				return
			}
		}
		_ = json.NewEncoder(w).Encode(response)
	}))
	defer provider.Close()
	svc, recorded := checkpointTestComposition(db, provider)
	metadata := svc.modelService.(*checkpointModelMetadata)
	svc.modelService = &boundedSourceTestModels{checkpointModelMetadata: metadata, chatModel: recorded}
	kbSvc := &wikiGuardKBService{kb: &types.KnowledgeBase{
		ID: "public-two", TenantID: 1, SummaryModelID: recorded.GetModelID(),
		IndexingStrategy: types.IndexingStrategy{WikiEnabled: true},
		WikiConfig:       &types.WikiConfig{IngestBatchSize: 1},
	}}
	svc.kbService = kbSvc
	svc.wikiService.(*wikiPageService).kbService = kbSvc
	svc.knowledgeRepo = repository.NewKnowledgeRepository(db)
	svc.knowledgeSvc = &knowledgeService{
		repo: svc.knowledgeRepo, config: &config.Config{PersonalMCP: &config.PersonalMCPConfig{Enabled: true}},
	}
	svc.pendingRepo = repository.NewTaskPendingOpsRepository(db)
	svc.deadLetterRepo = repository.NewTaskDeadLetterRepository(db)
	svc.task = &wikiGuardTaskQueue{}
	client := redis.NewClient(&redis.Options{Addr: os.Getenv("REDIS_ADDR"), DB: 14})
	require.NoError(t, client.Ping(ctx).Err())
	t.Cleanup(func() { _ = client.Close() })
	svc.redisClient = client
	enqueue := func(id string) types.TaskPendingOp {
		raw, err := json.Marshal(WikiPendingOp{Op: WikiOpIngest, KnowledgeID: id, Attempt: 1})
		require.NoError(t, err)
		op := types.TaskPendingOp{
			TenantID: 1, TaskType: wikiTaskType, Scope: wikiTaskScope, ScopeID: "public-two",
			Op: WikiOpIngest, DedupKey: id, Payload: raw, EnqueuedAt: time.Now().UTC(),
		}
		require.NoError(t, db.Create(&op).Error)
		return op
	}
	first := enqueue("abort-paid")
	payload, err := json.Marshal(WikiIngestPayload{TenantID: 1, KnowledgeBaseID: "public-two"})
	require.NoError(t, err)
	task := asynq.NewTask(types.TypeWikiIngest, payload)
	require.NoError(t, db.Exec(`CREATE FUNCTION reject_abort_handoff() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN IF NEW.task_type='wiki:finalize' THEN RAISE EXCEPTION 'synthetic handoff unavailable';
 END IF; RETURN NEW; END $$;
 CREATE TRIGGER reject_abort_handoff BEFORE INSERT OR UPDATE ON task_pending_ops
 FOR EACH ROW EXECUTE FUNCTION reject_abort_handoff()`).Error)
	require.ErrorContains(t, svc.ProcessWikiIngest(ctx, task), "synthetic handoff unavailable")
	require.NoError(t, db.Exec("DROP TRIGGER reject_abort_handoff ON task_pending_ops").Error)
	require.EqualValues(t, 1, paidRequests.Load())
	var saved types.TaskPendingOp
	require.NoError(t, db.First(&saved, first.ID).Error)
	require.Zero(t, saved.FailCount)
	require.Nil(t, saved.ClaimedAt)
	var unresolved struct {
		State, LastErrorClass string
		ResultSHA256          *string
	}
	require.NoError(t, db.Table("wiki_generation_checkpoints").
		Where("page_slug=? AND state=?", "concept/unsealed-collision", "generating").Take(&unresolved).Error)
	require.Equal(t, "generation_result_unresolved", unresolved.LastErrorClass)
	require.Nil(t, unresolved.ResultSHA256)
	unknown.Store(false)
	second := enqueue("abort-next")
	var postQueries atomic.Int64
	var postCause error = context.DeadlineExceeded
	const callback = "test:abort_postprocess_deadline"
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register(callback, func(tx *gorm.DB) {
		if _, ok := tx.Statement.Context.Value(wikiPostErrorsKey{}).(*wikiPostErrors); ok {
			postQueries.Add(1)
			// Fail only the independent postprocess budget, not the worker or
			// its claim ownership. Finalize handoff uses the original context.
			if postCause == context.DeadlineExceeded {
				expired, cancel := context.WithDeadline(tx.Statement.Context, time.Now().Add(-time.Second))
				defer cancel()
				tx.AddError(expired.Err())
			} else {
				tx.AddError(postCause)
			}
		}
	}))
	t.Cleanup(func() { _ = db.Callback().Query().Remove(callback) })
	// On a42f this returns first_add_postprocess deadline_exceeded, releases
	// fail0, and never reaches the assertions below. Busy must not replay HTTP.
	require.NoError(t, svc.ProcessWikiIngest(ctx, task),
		"historical Busy must settle before redundant ownership read")
	require.Positive(t, postQueries.Load())
	require.EqualValues(t, 1, paidRequests.Load(), "historical paid result must not be replayed")
	require.NoError(t, db.First(&saved, first.ID).Error)
	require.Equal(t, 1, saved.FailCount)
	require.Nil(t, saved.ClaimedAt)
	require.JSONEq(t, string(first.Payload), string(saved.Payload))
	var untouched types.TaskPendingOp
	require.NoError(t, db.First(&untouched, second.ID).Error)
	require.Zero(t, untouched.FailCount)
	require.Nil(t, untouched.ClaimedAt)
	healthy.Store(true)
	// A source whose Reduce succeeded is deliberately NOT exempted by a
	// publication failure. These ownership errors must still abort, preserving
	// its original operation and slot rather than spending a business retry.
	for _, cause := range []error{
		context.DeadlineExceeded, context.Canceled, &pgconn.PgError{Code: "08006"},
	} {
		postCause = cause
		var ownership *wikiOwnershipReadError
		require.ErrorAs(t, svc.ProcessWikiIngest(ctx, task), &ownership)
		require.ErrorIs(t, ownership.Cause(), cause)
		untouched = types.TaskPendingOp{}
		require.NoError(t, db.First(&untouched, second.ID).Error)
		require.Zero(t, untouched.FailCount)
		require.Nil(t, untouched.ClaimedAt)
		require.JSONEq(t, string(second.Payload), string(untouched.Payload))
	}
	require.NoError(t, db.Callback().Query().Remove(callback))
	require.NoError(t, svc.ProcessWikiIngest(ctx, task))
	var doc types.Knowledge
	require.NoError(t, db.First(&doc, "id=?", "abort-next").Error)
	require.Equal(t, types.ParseStatusCompleted, doc.ParseStatus)
	require.Zero(t, doc.PendingSubtasksCount)
	require.NoError(t, svc.ProcessWikiFinalize(ctx, asynq.NewTask(types.TypeWikiFinalize, payload)))
	lane, err := svc.pendingRepo.PendingCount(ctx, wikiFinalizeTaskType, wikiTaskScope, "public-two")
	require.NoError(t, err)
	require.Zero(t, lane)
	page, err := svc.wikiService.GetPageBySlug(ctx, "public-two", "concept/healthy-progress")
	require.NoError(t, err)
	require.Contains(t, []string(page.SourceRefs), "abort-next")
	require.Contains(t, []string(page.InLinks), "summary/abort-next")
	summary, err := svc.wikiService.GetPageBySlug(ctx, "public-two", "summary/abort-next")
	require.NoError(t, err)
	require.Contains(t, []string(summary.OutLinks), page.Slug)
	var sealCount int64
	require.NoError(t, db.Model(&repository.WikiMCPProvenance{}).Where("page_id=?", page.ID).
		Count(&sealCount).Error)
	require.EqualValues(t, 1, sealCount)
	hits, err := svc.wikiService.(*wikiPageService).repo.SearchPages(ctx, "public-two", "Healthy Progress", 10)
	require.NoError(t, err)
	var found bool
	for _, hit := range hits {
		found = found || hit.ID == page.ID
	}
	require.True(t, found, "the naturally completed source must be searchable")
	doc = types.Knowledge{}
	require.NoError(t, db.First(&doc, "id=?", "abort-paid").Error)
	require.Equal(t, types.ParseStatusFinalizing, doc.ParseStatus)
	require.Equal(t, 1, doc.PendingSubtasksCount)
	require.NoError(t, db.First(&saved, first.ID).Error)
	require.Equal(t, 1, saved.FailCount)
	require.Nil(t, saved.ClaimedAt)
	require.EqualValues(t, 1, paidRequests.Load())
}
