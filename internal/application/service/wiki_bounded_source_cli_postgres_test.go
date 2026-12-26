package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/agent"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/models/physicalcall"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
)

type boundedSourceTestModels struct {
	*checkpointModelMetadata
	chatModel chat.Chat
}

type boundedSourcePhaseTransport struct{ next http.RoundTripper }

func (tr boundedSourcePhaseTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	phase, _ := types.LLMCallMetadataFromContext(req.Context())
	metadata, _ := physicalcall.MetadataFromContext(req.Context())
	clone.Header.Set("X-Synthetic-Phase", phase)
	clone.Header.Set("X-Synthetic-Request-Hash", metadata.PromptHash)
	return tr.next.RoundTrip(clone)
}

func (m *boundedSourceTestModels) GetChatModel(context.Context, string) (chat.Chat, error) {
	return m.chatModel, nil
}

// This test deliberately crosses the real process/SQL/Redis CLI boundary.
// Ordinary worker tests cannot prove the reviewed recovery entry point works.
func TestWikiBoundedSourceCLIBlockedIngestFinalizePostgres(t *testing.T) {
	if os.Getenv("WIKI_SELECTION_NATIVE_TEST") != "true" || os.Getenv("FEISHU_LEGACY_TEST_DSN") == "" ||
		os.Getenv("REDIS_ADDR") == "" {
		if os.Getenv("REQUIRE_WIKI_BOUNDED_SOURCE_POSTGRES") == "1" {
			t.Fatal("bounded source CLI regression requires isolated PostgreSQL and Redis")
		}
		t.Skip("isolated PostgreSQL/Redis not configured")
	}
	for _, shape := range []struct {
		name            string
		active, deleted int
	}{{"company", 20033, 0}, {"eweb", 5949, 15000}} {
		t.Run(shape.name, func(t *testing.T) {
			t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "true")
			t.Setenv("KNOWHUB_WIKI_BLOCK_DEPENDENCY_RECOVERY", "1")
			t.Setenv("KNOWHUB_WIKI_PAGE_RECOVERY", "1")
			t.Setenv("KNOWHUB_WIKI_PHYSICAL_CALLS", "1")
			f := prepareWikiSelectionFixture(t)
			db, guardErr := types.EnableAssetLifecycleGuards(types.EnableLegacyReadGuards(f.DB))
			require.NoError(t, guardErr)
			require.Equal(t, "postgres", db.Name())
			var migration struct {
				Version uint
				Dirty   bool
			}
			require.NoError(t, db.Table("schema_migrations").Take(&migration).Error)
			require.EqualValues(t, 3076, migration.Version)
			require.False(t, migration.Dirty)
			kb, first, second, outside := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
			prefix := kb[:8]
			t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", kb)
			var anchor types.KnowledgeBase
			require.NoError(t, db.Where("id='public-two'").Take(&anchor).Error)
			anchor.ID = kb
			require.NoError(t, db.Create(&anchor).Error)
			addTarget := func(id string) {
				var doc types.Knowledge
				require.NoError(t, db.Where("id='public-two-doc'").Take(&doc).Error)
				doc.ID, doc.KnowledgeBaseID, doc.Channel = id, kb, "web"
				doc.ParseStatus, doc.EnableStatus = "finalizing", "enabled"
				doc.PendingSubtasksCount, doc.SummaryStatus = 1, types.SummaryStatusCompleted
				require.NoError(t, db.Create(&doc).Error)
				require.NoError(t, db.Create(&types.Chunk{
					ID:              uuid.NewString(),
					TenantID:        1,
					KnowledgeBaseID: kb,
					KnowledgeID:     id,
					Content: "Verified current operational document explaining Unsealed Collision rules, " +
						"requirements and procedures in sufficient detail for Wiki extraction.",
					ChunkType:   "text",
					IsEnabled:   true,
					IndexStatus: "ready",
				}).Error)
				seedBoundedPipelineSpans(t, db, id, 1)
			}
			for _, id := range []string{first, second, outside} {
				addTarget(id)
			}
			now := time.Now().UTC()
			require.NoError(
				t,
				db.Exec(`INSERT INTO wiki_pages(id,tenant_id,knowledge_base_id,slug,title,page_type,status,
 content,summary,aliases,page_metadata,source_refs,version,last_edit_source,created_at,updated_at)
 SELECT ? || g,1,?,'concept/bulk-' || g,'Bulk ' || g,'concept','published',
 'UNREVIEWED_BULK_SECRET','old','[]'::json,'{}'::json,CAST(? AS json),1,'pipeline',?,?
 FROM generate_series(1,?) g`, prefix, kb, fmt.Sprintf(`["%s"]`, outside), now, now, shape.active-2).Error,
			)
			entries := []struct{ id, slug, kind, source string }{
				{"collision", "concept/unsealed-collision", "concept", first},
				{"index", "index", "index", second},
			}
			for i, entry := range entries {
				require.NoError(
					t,
					db.Exec(
						`INSERT INTO wiki_pages(id,tenant_id,knowledge_base_id,slug,title,page_type,status,
 content,summary,aliases,page_metadata,source_refs,version,last_edit_source,created_at,updated_at)
 VALUES(?,1,?,?,?,?,'published','UNREVIEWED_OLD_SECRET','old','["OLD_ALIAS_SECRET"]'::json,
 '{"old":"OLD_METADATA_SECRET"}'::json,CAST(? AS json),1,'pipeline',?,?)`,
						prefix+entry.id,
						kb,
						entry.slug,
						fmt.Sprint("Old ", i),
						entry.kind,
						fmt.Sprintf(`["%s"]`, entry.source),
						now,
						now,
					).Error,
				)
			}
			if shape.deleted > 0 {
				require.NoError(
					t,
					db.Exec(`INSERT INTO wiki_pages(id,tenant_id,knowledge_base_id,slug,title,page_type,status,
 content,summary,source_refs,version,last_edit_source,created_at,updated_at,deleted_at)
 SELECT ? || '-deleted-' || g,1,?,'isolated/deleted-' || g,'Deleted','concept','published',
 'SOFT_DELETED_SECRET','old','[]'::json,1,'pipeline',?,?,? FROM generate_series(1,?) g`,
						prefix, kb, now, now, now, shape.deleted).Error,
				)
			}
			ctx := types.WithExecutionTenant(context.Background(), 1)
			repo := repository.NewWikiPageRepository(db)
			pending := repository.NewTaskPendingOpsRepository(db)
			ops := map[string]types.TaskPendingOp{}
			for _, id := range []string{first, second, outside} {
				payload, _ := json.Marshal(
					WikiPendingOp{Op: WikiOpIngest, KnowledgeID: id, Attempt: 1, Language: "zh-CN"},
				)
				op := types.TaskPendingOp{
					TenantID: 1, TaskType: wikiTaskType, Scope: wikiTaskScope, ScopeID: kb, Op: WikiOpIngest,
					DedupKey: id, Payload: payload, EnqueuedAt: now, FailCount: 2,
				}
				require.NoError(t, db.Create(&op).Error)
				require.NoError(t, db.Where("id=?", op.ID).Take(&op).Error)
				ops[id] = op
			}
			regularFinalize := types.TaskPendingOp{
				TenantID: 1, TaskType: wikiFinalizeTaskType, Scope: wikiTaskScope, ScopeID: kb,
				Op: wikiFinalizeOpSlug, DedupKey: "concept/untouched",
				Payload: json.RawMessage(`{"slug":"concept/untouched"}`),
			}
			require.NoError(t, db.Create(&regularFinalize).Error)
			require.NoError(t, repository.WriteWikiProcessingBlock(ctx, repo, 1, kb, "verified_regeneration_required"))
			expireBlock := func() {
				var row types.TaskPendingOp
				require.NoError(t, db.Where("scope='wiki_processing_state' AND scope_id=? AND task_type='wiki:state'",
					kb).Take(&row).Error)
				var metadata repository.WikiProcessingBlock
				require.NoError(t, json.Unmarshal(row.Payload, &metadata))
				metadata.RetryAfter = time.Now().UTC().Add(-time.Minute)
				raw, err := json.Marshal(metadata)
				require.NoError(t, err)
				require.NoError(t, db.Model(&types.TaskPendingOp{}).Where("id=?", row.ID).
					Update("payload", json.RawMessage(raw)).Error)
			}
			expireBlock()
			block, err := repository.ReadWikiProcessingBlock(ctx, repo, kb)
			require.NoError(t, err)
			require.NotEmpty(t, block.DependencyFingerprint)
			// Prove the unchanged fingerprint really blocks an ordinary worker.
			unchanged, err := repository.WikiProcessingBlockUnchanged(ctx, repo, kb, block)
			require.NoError(t, err)
			require.True(t, unchanged)

			binary := filepath.Join(t.TempDir(), "wiki-source-recover")
			build := exec.Command("go", "build", "-o", binary, "./cmd/wiki-source-recover")
			output, err := build.CombinedOutput()
			require.NoError(t, err, string(output))
			manifest := filepath.Join(t.TempDir(), "fixed-source-manifest.json")
			raw, _ := json.Marshal(
				map[string]any{
					"tenant": 1,
					"kb":     kb,
					"count":  2,
					"docs":   []map[string]string{{"id": first}, {"id": second}},
				},
			)
			require.NoError(t, os.WriteFile(manifest, raw, 0o600))
			dsn := db.Dialector.(*postgres.Dialector).DSN
			invoke := func(id string, extra ...string) ([]byte, error) {
				args := []string{
					"-scope", "source", "-tenant", "1", "-kb", kb, "-source", id, "-attempt", "1",
					"-source-manifest", manifest, "-max-model-calls", "16",
				}
				cmd := exec.Command(binary, append(args, extra...)...)
				cmd.Env = append(os.Environ(), "WIKI_REGEN_POSTGRES_DSN="+dsn, "REDIS_DB=14")
				return cmd.CombinedOutput()
			}
			_, err = invoke(outside)
			require.Error(t, err, "non-allowlisted pending must be refused by the actual CLI")
			var staged struct {
				Snapshot string                            `json:"snapshot"`
				Plan     repository.WikiSourceRecoveryPlan `json:"plan"`
			}
			for _, extra := range [][]string{{"-tenant", "2"}, {"-kb", uuid.NewString()}, {"-attempt", "2"}} {
				_, err = invoke(first, extra...)
				require.Error(t, err)
			}
			readPreview := func() {
				output, err = invoke(first)
				require.NoError(t, err, string(output))
				require.NoError(t, json.Unmarshal(output, &staged))
			}
			rejectChangedApply := func() {
				output, err = invoke(
					first,
					"-apply",
					"-snapshot",
					staged.Snapshot,
					"-output-dir",
					filepath.Join(t.TempDir(), "rejected"),
				)
				require.Error(t, err, string(output))
				var plans int64
				require.NoError(
					t,
					db.Model(&types.TaskPendingOp{}).
						Where("scope='wiki_source_recovery_plan' AND scope_id=?", kb).
						Count(&plans).
						Error,
				)
				require.Zero(t, plans, "stale apply must roll back all admission effects")
			}
			readPreview()
			require.NoError(
				t,
				db.Model(&types.TaskPendingOp{}).
					Where("id=?", ops[first].ID).
					Update("claimed_at", time.Now().UTC()).
					Error,
			)
			rejectChangedApply()
			require.NoError(
				t,
				db.Model(&types.TaskPendingOp{}).Where("id=?", ops[first].ID).Update("claimed_at", nil).Error,
			)
			readPreview()
			require.NoError(
				t,
				db.Model(&types.Knowledge{}).Where("id=?", first).Update("enable_status", "disabled").Error,
			)
			rejectChangedApply()
			require.NoError(
				t,
				db.Model(&types.Knowledge{}).Where("id=?", first).Update("enable_status", "enabled").Error,
			)
			readPreview()
			require.NoError(
				t,
				db.Model(&types.Knowledge{}).
					Where("id=?", first).
					Update("updated_at", time.Now().Add(time.Second)).
					Error,
			)
			rejectChangedApply()
			readPreview()
			require.NoError(t, repository.WriteWikiProcessingBlock(ctx, repo, 1, kb, "verified_regeneration_required"))
			rejectChangedApply()
			expireBlock()
			block, err = repository.ReadWikiProcessingBlock(ctx, repo, kb)
			require.NoError(t, err)
			model := &onDemandTestChatModel{
				forbidden: []string{
					"UNREVIEWED_BULK_SECRET",
					"UNREVIEWED_OLD_SECRET",
					"OLD_ALIAS_SECRET",
					"OLD_METADATA_SECRET",
					"SOFT_DELETED_SECRET",
				},
			}
			var providerCalls atomic.Int64
			var providerHashes sync.Map
			var truncatePhase atomic.Value
			truncatePhase.Store("")
			parallelArrived := make(chan string, 2)
			parallelUnknown, parallelKnown := make(chan struct{}), make(chan struct{})
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				providerCalls.Add(1)
				phase := r.Header.Get("X-Synthetic-Phase")
				providerHashes.Store(r.Header.Get("X-Synthetic-Request-Hash"), phase)
				if phase == "parallel-unknown" || phase == "parallel-known" {
					parallelArrived <- phase
					release := parallelKnown
					if phase == "parallel-unknown" {
						release = parallelUnknown
					}
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
					if phase == "parallel-unknown" {
						w.Header().Set("Content-Length", "1024")
						_, _ = io.WriteString(w, `{"content":"incomplete`)
						return
					}
				}
				if phase := truncatePhase.Load().(string); phase != "" && r.Header.Get("X-Synthetic-Phase") == phase {
					w.Header().Set("Content-Length", "1024")
					_, _ = io.WriteString(w, `{"content":"incomplete`)
					return
				}
				raw, readErr := io.ReadAll(r.Body)
				if readErr != nil {
					http.Error(w, readErr.Error(), 500)
					return
				}
				var request []json.RawMessage
				var messages []chat.Message
				if json.Unmarshal(raw, &request) != nil || len(request) == 0 ||
					json.Unmarshal(request[0], &messages) != nil {
					http.Error(w, "invalid request", 400)
					return
				}
				response, callErr := model.Chat(r.Context(), messages, nil)
				if callErr != nil {
					http.Error(w, callErr.Error(), 500)
					return
				}
				_ = json.NewEncoder(w).Encode(response)
			}))
			defer provider.Close()
			svc, recorded := checkpointTestComposition(db, provider)
			providerModel := recorded.(*legacyGuardedChat).inner.(*usageRecordingChat).inner.(*checkpointProviderChat)
			providerModel.client.Transport = boundedSourcePhaseTransport{next: providerModel.client.Transport}
			knowledgeRepo := repository.NewKnowledgeRepository(db)
			kbSvc := &onDemandTestKBService{
				durableFinalizeKB: durableFinalizeKB{model: recorded.GetModelID()},
				tenantID:          1,
			}
			svc.wikiService = &wikiPageService{repo: repo, kbService: kbSvc}
			svc.kbService = kbSvc
			svc.knowledgeRepo = knowledgeRepo
			svc.knowledgeSvc = &knowledgeService{
				repo:   knowledgeRepo,
				config: &config.Config{PersonalMCP: &config.PersonalMCPConfig{Enabled: true}},
			}
			metadata, ok := svc.modelService.(*checkpointModelMetadata)
			require.True(t, ok)
			svc.modelService = &boundedSourceTestModels{checkpointModelMetadata: metadata, chatModel: recorded}
			svc.pendingRepo = pending
			svc.task = &wikiGuardTaskQueue{}
			svc.deadLetterRepo = repository.NewTaskDeadLetterRepository(db)
			client := redis.NewClient(&redis.Options{Addr: os.Getenv("REDIS_ADDR"), DB: 14})
			require.NoError(t, client.Ping(ctx).Err())
			t.Cleanup(func() { _ = client.Close() })
			svc.redisClient = client
			ordinary, _ := json.Marshal(WikiIngestPayload{TenantID: 1, KnowledgeBaseID: kb})
			require.ErrorIs(
				t,
				svc.ProcessWikiIngest(ctx, asynq.NewTask(types.TypeWikiIngest, ordinary)),
				asynq.SkipRetry,
			)
			for _, id := range []string{first, second} {
				output, err = invoke(id)
				require.NoError(t, err, string(output))
				require.NoError(t, json.Unmarshal(output, &staged))
				require.Equal(t, ops[id].ID, staged.Plan.OperationID)
				require.Equal(t, "source-v1", staged.Plan.BoundedSource.Scope)
				backup := filepath.Join(t.TempDir(), "private")
				args := []string{"-apply", "-snapshot", staged.Snapshot, "-output-dir", backup}
				output, err = invoke(id, args...)
				require.NoError(t, err, string(output))
				output, err = invoke(id, args...)
				require.NoError(t, err, string(output))
				var receipt struct {
					TaskID string `json:"task_id"`
				}
				require.NoError(t, json.Unmarshal(output, &receipt))
				inspector := asynq.NewInspector(asynq.RedisClientOpt{Addr: os.Getenv("REDIS_ADDR"), DB: 14})
				t.Cleanup(func() { _ = inspector.DeleteTask(types.QueueWiki, receipt.TaskID); _ = inspector.Close() })
				queued, queueErr := inspector.GetTaskInfo(types.QueueWiki, receipt.TaskID)
				require.NoError(t, queueErr)
				require.Equal(t, types.TypeWikiIngest, queued.Type)
				require.Zero(t, queued.MaxRetry)
				trigger := queued.Payload
				if id == first {
					if svc.redisClient != nil {
						require.NoError(t, svc.redisClient.Set(ctx, "wiki:finalize:active:"+kb, "1", time.Minute).Err())
					} else {
						svc.liteFinalizeLocks.Store(kb, struct{}{})
					}
					failedErr := svc.ProcessWikiIngest(ctx, asynq.NewTask(queued.Type, trigger))
					if svc.redisClient != nil {
						require.NoError(t, svc.redisClient.Del(ctx, "wiki:finalize:active:"+kb).Err())
					} else {
						svc.liteFinalizeLocks.Delete(kb)
					}
					require.ErrorIs(t, failedErr, errWikiBoundedFinalizeBusy)
					var retained types.Knowledge
					require.NoError(t, db.Where("id=?", id).Take(&retained).Error)
					require.Equal(t, types.ParseStatusFinalizing, retained.ParseStatus)
					require.Equal(t, 1, retained.PendingSubtasksCount)
					var originalOp types.TaskPendingOp
					require.NoError(t, db.Where("id=?", ops[id].ID).Take(&originalOp).Error)
					require.Nil(t, originalOp.ClaimedAt)
					lane, countErr := pending.PendingCount(
						ctx,
						wikiFinalizeTaskType,
						repository.WikiBoundedSourceFinalizeScope,
						staged.Plan.PlanID,
					)
					require.NoError(t, countErr)
					require.Positive(t, lane)
					// Check the lite lock branch with a real, plan-bound SQL claim;
					// actual model/checkpoint work remains on the Redis composition.
					claimer, ok := pending.(interfaces.TaskPendingOpsWikiRecoveryClaimer)
					require.True(t, ok)
					claimed, claimErr := claimer.ClaimWikiSourceRecovery(ctx, kb, id, staged.Plan.PlanID,
						time.Now().Add(-time.Hour))
					require.NoError(t, claimErr)
					require.Len(t, claimed, 1)
					require.NotNil(t, claimed[0].ClaimedAt)
					liteCtx := types.WithWikiClaimOwner(ctx, 1, kb,
						map[int64]time.Time{claimed[0].ID: *claimed[0].ClaimedAt})
					liteCtx, claimErr = repository.BindWikiBoundedSourceRecovery(
						liteCtx, repo, 1, kb, id, staged.Plan.PlanID)
					require.NoError(t, claimErr)
					svc.redisClient = nil
					svc.liteFinalizeLocks.Store(kb, struct{}{})
					liteErr := svc.ProcessWikiFinalize(liteCtx, asynq.NewTask(types.TypeWikiFinalize, trigger))
					svc.liteFinalizeLocks.Delete(kb)
					svc.redisClient = client
					require.ErrorIs(t, liteErr, errWikiBoundedFinalizeBusy)
					require.NoError(t, pending.ReleaseByIDs(liteCtx, []int64{claimed[0].ID}))
					require.ErrorIs(t,
						svc.ProcessWikiFinalize(ctx, asynq.NewTask(types.TypeWikiFinalize, ordinary)), asynq.SkipRetry)
					afterOrdinary, countErr := pending.PendingCount(ctx, wikiFinalizeTaskType,
						repository.WikiBoundedSourceFinalizeScope, staged.Plan.PlanID)
					require.NoError(t, countErr)
					require.Equal(t, lane, afterOrdinary, "ordinary finalize cannot consume the plan lane")
					require.NoError(t, inspector.ArchiveTask(types.QueueWiki, receipt.TaskID))
					originalPlan := staged.Plan
					rearmArgs := []string{"-rearm-archived-task", receipt.TaskID}
					output, err = invoke(id, rearmArgs...)
					require.NoError(t, err, string(output))
					var rearmPreview struct {
						Snapshot string                            `json:"snapshot"`
						Plan     repository.WikiSourceRecoveryPlan `json:"plan"`
					}
					require.NoError(t, json.Unmarshal(output, &rearmPreview))
					require.Equal(t, originalPlan, rearmPreview.Plan, "rearm cannot mint a stage or budget")
					_, budgetErr := invoke(id, "-rearm-archived-task", receipt.TaskID, "-max-model-calls", "15")
					require.Error(t, budgetErr)
					originalManifest, readErr := os.ReadFile(manifest)
					require.NoError(t, readErr)
					tampered, _ := json.Marshal(map[string]any{
						"tenant": 1, "kb": kb, "count": 1,
						"docs": []map[string]string{{"id": id}},
					})
					require.NoError(t, os.WriteFile(manifest, tampered, 0o600))
					_, manifestErr := invoke(id, "-rearm-archived-task", receipt.TaskID)
					require.Error(t, manifestErr)
					require.NoError(t, os.WriteFile(manifest, originalManifest, 0o600))
					results := make(chan error, 2)
					privateDirs := []string{
						filepath.Join(t.TempDir(), "rearm-a"),
						filepath.Join(t.TempDir(), "rearm-b"),
					}
					for _, private := range privateDirs {
						go func(dir string) {
							args := append(
								append([]string{}, rearmArgs...),
								"-apply",
								"-snapshot",
								rearmPreview.Snapshot,
								"-output-dir",
								dir,
							)
							_, e := invoke(id, args...)
							results <- e
						}(private)
					}
					wins := 0
					for range 2 {
						if <-results == nil {
							wins++
						}
					}
					require.Equal(t, 1, wins, "only one concurrent reviewed rearm may succeed")
					queued, queueErr = inspector.GetTaskInfo(types.QueueWiki, receipt.TaskID)
					require.NoError(t, queueErr)
					require.Equal(t, asynq.TaskStatePending, queued.State)
				}
				require.NoError(t, svc.ProcessWikiIngest(ctx, asynq.NewTask(types.TypeWikiIngest, trigger)))
				require.NoError(
					t,
					svc.ProcessWikiIngest(ctx, asynq.NewTask(types.TypeWikiIngest, trigger)),
					"duplicate delivery must consume no new work",
				)
				output, err = invoke(id, args...)
				require.NoError(t, err, string(output))
				require.Contains(t, string(output), `"already_completed":true`)
				var doc types.Knowledge
				require.NoError(t, db.Where("id=?", id).Take(&doc).Error)
				require.Equal(t, types.ParseStatusCompleted, doc.ParseStatus)
				require.Zero(t, doc.PendingSubtasksCount)
				summaryPage, readErr := repo.GetBySlug(ctx, kb, "summary/"+id)
				require.NoError(t, readErr)
				require.Equal(t, types.WikiPageStatusPublished, summaryPage.Status)
				require.Contains(t, []string(summaryPage.OutLinks), "concept/unsealed-collision")
				var summarySeal repository.WikiMCPProvenance
				require.NoError(
					t,
					db.Where("page_id=? AND tenant_id=1 AND knowledge_base_id=?", summaryPage.ID, kb).
						Take(&summarySeal).
						Error,
				)
				indexPage, readErr := repo.GetBySlug(ctx, kb, "index")
				require.NoError(t, readErr)
				require.Equal(t, types.WikiPageStatusPublished, indexPage.Status)
				var indexSeal repository.WikiMCPProvenance
				require.NoError(
					t,
					db.Where("page_id=? AND tenant_id=1 AND knowledge_base_id=?", indexPage.ID, kb).
						Take(&indexSeal).
						Error,
				)
				hits, searchErr := repo.Search(ctx, kb, "Unsealed Collision", 20)
				require.NoError(t, searchErr)
				require.NotEmpty(t, hits, "real scoped repository search must find the generated publication")
				remaining, countErr := pending.PendingCount(
					ctx,
					wikiFinalizeTaskType,
					repository.WikiBoundedSourceFinalizeScope,
					staged.Plan.PlanID,
				)
				require.NoError(t, countErr)
				require.Zero(t, remaining)
				var calls int64
				require.NoError(
					t,
					db.Table("physical_model_calls").
						Where("metadata->>'recovery_plan_id'=?", staged.Plan.PlanID).
						Count(&calls).
						Error,
				)
				require.Positive(t, calls)
				require.LessOrEqual(t, calls, int64(16))
				var taxonomyCalls int64
				require.NoError(t, db.Table("physical_model_calls").
					Where("metadata->>'recovery_plan_id'=? AND metadata->>'map_stage_receipt_key'<>''",
						staged.Plan.PlanID).
					Where("metadata->>'prompt_version'=?", physicalDigest(agent.WikiTaxonomyPlanPrompt)).
					Count(&taxonomyCalls).Error)
				require.EqualValues(t, 1, taxonomyCalls, "archive retry must reuse the persisted taxonomy answer")
				current, readErr := repository.ReadWikiProcessingBlock(ctx, repo, kb)
				require.NoError(t, readErr)
				require.Equal(t, block, current, "source plan must never clear or rotate the KB block")
			}
			var untouched types.TaskPendingOp
			stillUnchanged, probeErr := repository.WikiProcessingBlockUnchanged(ctx, repo, kb, block)
			require.NoError(t, probeErr)
			require.True(t, stillUnchanged, "approved Wiki work preserves the original source fingerprint")
			addTarget(uuid.NewString())
			afterDrift, probeErr := repository.WikiProcessingBlockUnchanged(ctx, repo, kb, block)
			require.NoError(t, probeErr)
			require.False(t, afterDrift, "new unrelated source data changes the real fingerprint")
			require.ErrorIs(t,
				svc.ProcessWikiIngest(ctx, asynq.NewTask(types.TypeWikiIngest, ordinary)), asynq.SkipRetry)
			wakeQueue := &wikiGuardTaskQueue{}
			housekeeping := &HousekeepingService{db: db, task: wakeQueue}
			housekeeping.rearmExpiredWikiBlocks(ctx)
			require.Empty(t, wakeQueue.tasks, "reviewed source progress cannot rearm the ordinary backlog")
			require.ErrorIs(t,
				repository.WriteWikiProcessingBlock(ctx, repo, 1, kb, ""), repository.ErrWikiSourceReviewFence)
			retainedBlock, readErr := repository.ReadWikiProcessingBlock(ctx, repo, kb)
			require.NoError(t, readErr)
			require.Equal(t, block, retainedBlock, "generic resolution cannot clear a source quarantine")
			require.NoError(t, db.Where("id=?", ops[outside].ID).Take(&untouched).Error)
			require.Equal(
				t,
				repository.WikiSourceRecoveryOperationDigest(ops[outside]),
				repository.WikiSourceRecoveryOperationDigest(untouched),
			)
			require.Nil(t, untouched.ClaimedAt)
			var retainedFinalize types.TaskPendingOp
			require.NoError(t, db.Where("id=?", regularFinalize.ID).Take(&retainedFinalize).Error)
			require.JSONEq(t, string(regularFinalize.Payload), string(retainedFinalize.Payload))
			require.Equal(t, wikiTaskScope, retainedFinalize.Scope)
			var active, deleted int64
			require.NoError(
				t,
				db.Table("wiki_pages").Where("knowledge_base_id=? AND deleted_at IS NULL", kb).Count(&active).Error,
			)
			require.GreaterOrEqual(t, active, int64(shape.active))
			require.NoError(
				t,
				db.Table("wiki_pages").
					Where("knowledge_base_id=? AND deleted_at IS NOT NULL", kb).
					Count(&deleted).
					Error,
			)
			require.EqualValues(t, shape.deleted, deleted)
			var revision types.WikiPageRevision
			require.NoError(t, db.Where("page_id=? AND version=1", prefix+"collision").Take(&revision).Error)
			require.Equal(t, "UNREVIEWED_OLD_SECRET", revision.Content)
			require.Contains(t, []string(revision.Aliases), "OLD_ALIAS_SECRET")
			shared, readErr := repo.GetBySlug(ctx, kb, "concept/unsealed-collision")
			require.NoError(t, readErr)
			require.Contains(t, shared.SourceKnowledgeIDs(), first)
			require.Contains(t, shared.SourceKnowledgeIDs(), second)
			var sharedSeal repository.WikiMCPProvenance
			require.NoError(t, db.Where("page_id=?", shared.ID).Take(&sharedSeal).Error)
			var sharedSources map[string]string
			require.NoError(t, json.Unmarshal([]byte(sharedSeal.SourceVersions), &sharedSources))
			require.Contains(t, sharedSources, first)
			require.Contains(t, sharedSources, second)
			require.Empty(t, model.forbiddenHits)
			// Revoke authority AFTER a real CLI apply. No mutation may reach a
			// model or claim another source, even with a real persisted plan ID.
			for _, race := range []string{
				"source", "epoch", "span-only", "claim", "op", "block", "unknown", "unknown-reduce",
				"inflight", "before-http-crash", "retired-finalize", "hold",
			} {
				negative := uuid.NewString()
				addTarget(negative)
				payload, _ := json.Marshal(WikiPendingOp{Op: WikiOpIngest, KnowledgeID: negative, Attempt: 1})
				op := types.TaskPendingOp{
					TenantID:   1,
					TaskType:   wikiTaskType,
					Scope:      wikiTaskScope,
					ScopeID:    kb,
					Op:         WikiOpIngest,
					DedupKey:   negative,
					Payload:    payload,
					FailCount:  2,
					EnqueuedAt: time.Now().UTC(),
				}
				require.NoError(t, db.Create(&op).Error)
				require.NoError(t, db.Where("id=?", op.ID).Take(&op).Error)
				retiredSlug := "concept/retired-" + negative
				var retiredCtx context.Context
				if race == "retired-finalize" {
					seedCtx, _, seedErr := repository.BeginWikiDocumentRefreshGeneration(ctx, repo, kb, negative)
					require.NoError(t, seedErr)
					// activeInputs narrows prompt inputs, not the complete authority
					// fence. This producer uses only the verified negative source.
					seedCtx, trace := repository.StartWikiInputTrace(seedCtx, negative)
					require.NotNil(t, trace)
					pages := svc.wikiService.(*wikiPageService)
					seeded, seedErr := pages.CreatePage(seedCtx, &types.WikiPage{
						ID: uuid.NewString(), TenantID: 1, KnowledgeBaseID: kb, Slug: retiredSlug, Title: "Retired",
						PageType: types.WikiPageTypeConcept, Content: "Previously published source Wiki page",
						SourceRefs: types.StringArray{negative}, Status: types.WikiPageStatusPublished,
					})
					require.NoError(t, seedErr)
					var seal repository.WikiMCPProvenance
					require.NoError(t, db.Where("page_id=?", seeded.ID).Take(&seal).Error)
					var sources map[string]string
					require.NoError(t, json.Unmarshal([]byte(seal.SourceVersions), &sources))
					require.Len(t, sources, 1, "fixture must not inherit unrelated unfinished negative cases")
					require.Len(t, sources[negative], 64)
					retiredCtx = seedCtx
				}
				raw, _ = json.Marshal(
					map[string]any{"tenant": 1, "kb": kb, "count": 1, "docs": []map[string]string{{"id": negative}}},
				)
				require.NoError(t, os.WriteFile(manifest, raw, 0o600))
				output, err = invoke(negative)
				require.NoError(t, err, string(output))
				require.NoError(t, json.Unmarshal(output, &staged))
				if race == "retired-finalize" {
					output, err = invoke(negative)
					require.NoError(t, err, string(output))
					var repeated struct{ Snapshot string }
					require.NoError(t, json.Unmarshal(output, &repeated))
					require.Equal(t, staged.Snapshot, repeated.Snapshot, "read-only previews must be stable")
				}
				output, err = invoke(
					negative,
					"-apply",
					"-snapshot",
					staged.Snapshot,
					"-output-dir",
					filepath.Join(t.TempDir(), "race-private"),
				)
				require.NoError(t, err, string(output))
				var receipt struct {
					TaskID string `json:"task_id"`
				}
				require.NoError(t, json.Unmarshal(output, &receipt))
				inspector := asynq.NewInspector(asynq.RedisClientOpt{Addr: os.Getenv("REDIS_ADDR"), DB: 14})
				t.Cleanup(func() { _ = inspector.DeleteTask(types.QueueWiki, receipt.TaskID); _ = inspector.Close() })
				queued, queueErr := inspector.GetTaskInfo(types.QueueWiki, receipt.TaskID)
				require.NoError(t, queueErr)
				switch race {
				case "source":
					require.NoError(
						t,
						db.Model(&types.Knowledge{}).Where("id=?", negative).Update("enable_status", "disabled").Error,
					)
				case "epoch":
					require.NoError(
						t,
						db.Model(&types.Knowledge{}).
							Where("id=?", negative).
							Update("updated_at", time.Now().Add(time.Second)).
							Error,
					)
				case "span-only":
					// Change only the co-source processing span tree; no knowledge
					// or chunk row (and therefore no source version/epoch) changes.
					require.NoError(t, db.Model(&types.KnowledgeProcessingSpan{}).
						Where("knowledge_id=? AND attempt=1 AND span_id='image0'", negative).
						Updates(map[string]any{
							"status": types.SpanStatusFailed,
							"output": `{"outcome":"partial_failure","ocr_status":"failed"}`,
						}).Error)
				case "claim":
					require.NoError(
						t,
						db.Model(&types.TaskPendingOp{}).
							Where("id=?", op.ID).
							Update("claimed_at", time.Now().UTC()).
							Error,
					)
				case "op":
					require.NoError(t, db.Model(&types.TaskPendingOp{}).Where("id=?", op.ID).
						Update("fail_count", op.FailCount+1).Error)
				case "block":
					require.NoError(
						t,
						repository.WriteWikiProcessingBlock(ctx, repo, 1, kb, "verified_regeneration_required"),
					)
				case "hold":
					require.NoError(t, db.Exec(`INSERT INTO knowledge_asset_wiki_holds
 (tenant_id,page_id,trash_record_id,knowledge_id,page_version,created_at) VALUES(1,?,?,?,?,?)`,
						prefix+"2", uuid.NewString(), negative, 1, time.Now().UTC()).Error)
				}
				beforeProviderCalls := providerCalls.Load()
				beforeBlock, readErr := repository.ReadWikiProcessingBlock(ctx, repo, kb)
				require.NoError(t, readErr)
				beforeLane, readErr := pending.PendingCount(ctx, wikiFinalizeTaskType,
					repository.WikiBoundedSourceFinalizeScope, staged.Plan.PlanID)
				require.NoError(t, readErr)
				if race == "inflight" || race == "before-http-crash" || race == "retired-finalize" {
					claimer := pending.(interfaces.TaskPendingOpsWikiRecoveryClaimer)
					claimed, claimErr := claimer.ClaimWikiSourceRecovery(ctx, kb, negative, staged.Plan.PlanID,
						time.Now().Add(-time.Hour))
					require.NoError(t, claimErr)
					require.Len(t, claimed, 1)
					fresh := types.WithWikiClaimOwner(ctx, 1, kb,
						map[int64]time.Time{claimed[0].ID: *claimed[0].ClaimedAt})
					fresh, claimErr = repository.BindWikiBoundedSourceRecovery(
						fresh, repo, 1, kb, negative, staged.Plan.PlanID)
					require.NoError(t, claimErr)
					if race == "retired-finalize" {
						fresh = physicalcall.WithSourceRecovery(
							fresh,
							staged.Plan.PlanID,
							negative,
							staged.Plan.SourceVersion,
						)
						encoded, _ := json.Marshal(wikiFinalizeRow{Slug: retiredSlug})
						require.NoError(
							t,
							repository.EnqueueWikiBoundedSourceFinalize(fresh, repo, []*types.TaskPendingOp{{
								TenantID: 1, TaskType: wikiFinalizeTaskType, Op: wikiFinalizeOpSlug,
								Payload: encoded, EnqueuedAt: time.Now().UTC(),
							}}),
						)
						// A real independently authorized deletion after durable enqueue
						// must not wedge this reviewed plan's finalize lane.
						require.NoError(t, svc.wikiService.(*wikiPageService).DeletePage(retiredCtx, kb, retiredSlug))
						require.NoError(
							t,
							svc.ProcessWikiFinalize(fresh, asynq.NewTask(types.TypeWikiFinalize, queued.Payload)),
						)
						lane, laneErr := pending.PendingCount(ctx, wikiFinalizeTaskType,
							repository.WikiBoundedSourceFinalizeScope, staged.Plan.PlanID)
						require.NoError(t, laneErr)
						require.Zero(t, lane)
						require.LessOrEqual(t, providerCalls.Load()-beforeProviderCalls, int64(1),
							"retirement adds no call beyond the existing index step")
						var active int64
						require.NoError(t, db.Raw("SELECT count(*) FROM wiki_pages WHERE knowledge_base_id=? "+
							"AND slug=? AND deleted_at IS NULL", kb, retiredSlug).Scan(&active).Error)
						require.Zero(t, active)
						require.NoError(t, pending.ReleaseByIDs(fresh, []int64{claimed[0].ID}))
						var retained types.TaskPendingOp
						require.NoError(t, db.Where("id=?", op.ID).Take(&retained).Error)
						require.Equal(t, repository.WikiSourceRecoveryOperationDigest(op),
							repository.WikiSourceRecoveryOperationDigest(retained))
						var doc types.Knowledge
						require.NoError(t, db.Where("id=?", negative).Take(&doc).Error)
						require.Equal(t, types.ParseStatusFinalizing, doc.ParseStatus)
						require.Equal(t, 1, doc.PendingSubtasksCount)
						afterBlock, blockErr := repository.ReadWikiProcessingBlock(ctx, repo, kb)
						require.NoError(t, blockErr)
						require.Equal(t, beforeBlock, afterBlock)
						continue
					}
					if race == "before-http-crash" {
						metadata := physicalcall.Metadata{
							TenantID:              1,
							KnowledgeBaseID:       kb,
							ModelID:               recorded.GetModelID(),
							LogicalOperationID:    "admitted",
							RecoveryPlanID:        staged.Plan.PlanID,
							RecoveryKnowledgeID:   negative,
							RecoverySourceVersion: staged.Plan.SourceVersion,
						}
						// Crash after durable Start but before any HTTP: never invent
						// a Finish or treat the old lease as current in-flight work.
						require.NoError(t, repository.NewPhysicalModelRecorder(db).Start(fresh, physicalcall.Started{
							PhysicalCallID: strings.ReplaceAll(uuid.NewString(), "-", ""),
							Metadata:       metadata,
							StartedAt:      time.Now().UTC(),
						}))
						require.NoError(t, pending.ReleaseByIDs(fresh, []int64{claimed[0].ID}))
						claimed, claimErr = claimer.ClaimWikiSourceRecovery(ctx, kb, negative, staged.Plan.PlanID,
							time.Now().Add(-time.Hour))
						require.NoError(t, claimErr)
						require.Len(t, claimed, 1)
						fresh = types.WithWikiClaimOwner(ctx, 1, kb,
							map[int64]time.Time{claimed[0].ID: *claimed[0].ClaimedAt})
						fresh, claimErr = repository.BindWikiBoundedSourceRecovery(
							fresh, repo, 1, kb, negative, staged.Plan.PlanID)
						require.NoError(t, claimErr)
						metadata.LogicalOperationID, metadata.PromptHash = "another-stage", physicalDigest(
							"new-request",
						)
						require.ErrorIs(t, repository.NewPhysicalModelRecorder(db).Start(fresh, physicalcall.Started{
							PhysicalCallID: uuid.NewString(), Metadata: metadata, StartedAt: time.Now().UTC(),
						}), physicalcall.ErrOutcomeUnknown)
						require.NoError(t, pending.ReleaseByIDs(fresh, []int64{claimed[0].ID}))
						require.Equal(t, beforeProviderCalls, providerCalls.Load())
						require.NoError(t, inspector.ArchiveTask(types.QueueWiki, receipt.TaskID))
						output, err = invoke(negative, "-rearm-archived-task", receipt.TaskID)
						require.Error(t, err, string(output))
						var retained, unfinished int64
						require.NoError(t, db.Model(&types.TaskPendingOp{}).Where("id=? AND claimed_at IS NULL", op.ID).
							Count(&retained).Error)
						require.EqualValues(t, 1, retained)
						require.NoError(t, db.Table("physical_model_calls").
							Where("metadata->>'recovery_plan_id'=?", staged.Plan.PlanID).
							Where("response_received_at IS NULL").
							Count(&unfinished).Error)
						require.EqualValues(t, 1, unfinished)
						continue
					}
					work, cancel := context.WithTimeout(fresh, 10*time.Second)
					defer cancel()
					work = physicalcall.WithSourceRecovery(
						work,
						staged.Plan.PlanID,
						negative,
						staged.Plan.SourceVersion,
					)
					model := recorded.(*legacyGuardedChat).inner.(*usageRecordingChat)
					run := func(phase string, base context.Context) error {
						callCtx := types.WithLLMCallMetadata(base, phase, physicalDigest(phase))
						callCtx = physicalcall.WithScope(callCtx, nil, physicalcall.Metadata{
							TenantID:              1,
							KnowledgeBaseID:       kb,
							LogicalOperationID:    phase,
							DocumentIDs:           []string{negative},
							RecoveryPlanID:        staged.Plan.PlanID,
							RecoveryKnowledgeID:   negative,
							RecoverySourceVersion: staged.Plan.SourceVersion,
							PromptVersion:         physicalDigest(phase),
						})
						_, callErr := model.Chat(
							callCtx,
							[]chat.Message{{Role: "user", Content: "synthetic " + phase}},
							nil,
						)
						return callErr
					}
					unknownDone, knownDone := make(chan error, 1), make(chan error, 1)
					go func() { unknownDone <- run("parallel-unknown", work) }()
					go func() { knownDone <- run("parallel-known", work) }()
					for range 2 {
						select {
						case <-parallelArrived:
						case <-work.Done():
							t.Fatal("both current-claim admissions must reach the synthetic endpoint")
						}
					}
					close(parallelUnknown)
					require.ErrorIs(t, <-unknownDone, physicalcall.ErrOutcomeUnknown)
					require.ErrorIs(t, run("parallel-unknown", work), physicalcall.ErrOutcomeUnknown)
					require.ErrorIs(t, run("never-started", work), physicalcall.ErrOutcomeUnknown)
					// A replacement scope has no in-memory flag; PG must refuse it.
					restarted := physicalcall.WithSourceRecovery(
						fresh,
						staged.Plan.PlanID,
						negative,
						staged.Plan.SourceVersion,
					)
					require.ErrorIs(t, run("fresh-context", restarted), physicalcall.ErrOutcomeUnknown)
					close(parallelKnown)
					require.NoError(t, <-knownDone, "previously admitted known result remains real")
					require.Equal(
						t,
						beforeProviderCalls+2,
						providerCalls.Load(),
						"only the two pre-observation admissions ran",
					)
					var complete, incomplete int64
					outcomes := map[string]*int64{"http_success": &complete, "response_incomplete": &incomplete}
					for outcome, count := range outcomes {
						require.NoError(t, db.Table("physical_model_calls").
							Where("metadata->>'recovery_plan_id'=? AND outcome=?", staged.Plan.PlanID, outcome).
							Count(count).Error)
					}
					require.EqualValues(t, 1, complete)
					require.EqualValues(t, 1, incomplete)
					require.NoError(t, pending.ReleaseByIDs(fresh, []int64{claimed[0].ID}))
					require.NoError(t, inspector.ArchiveTask(types.QueueWiki, receipt.TaskID))
					output, err = invoke(negative, "-rearm-archived-task", receipt.TaskID)
					require.Error(t, err, string(output))
					var retained types.TaskPendingOp
					require.NoError(t, db.Where("id=?", op.ID).Take(&retained).Error)
					require.Equal(t, repository.WikiSourceRecoveryOperationDigest(op),
						repository.WikiSourceRecoveryOperationDigest(retained))
					var doc types.Knowledge
					require.NoError(t, db.Where("id=?", negative).Take(&doc).Error)
					require.Equal(t, types.ParseStatusFinalizing, doc.ParseStatus)
					require.Equal(t, 1, doc.PendingSubtasksCount)
					afterBlock, readErr := repository.ReadWikiProcessingBlock(ctx, repo, kb)
					require.NoError(t, readErr)
					require.Equal(t, beforeBlock, afterBlock)
					afterLane, readErr := pending.PendingCount(ctx, wikiFinalizeTaskType,
						repository.WikiBoundedSourceFinalizeScope, staged.Plan.PlanID)
					require.NoError(t, readErr)
					require.Equal(t, beforeLane, afterLane)
					continue
				}
				unknown := race == "unknown" || race == "unknown-reduce"
				switch race {
				case "unknown":
					truncatePhase.Store("wiki_taxonomy_plan")
				case "unknown-reduce":
					truncatePhase.Store("wiki_page_modify")
				}
				var before types.TaskPendingOp
				require.NoError(t, db.Where("id=?", op.ID).Take(&before).Error)
				processErr := svc.ProcessWikiIngest(ctx, asynq.NewTask(queued.Type, queued.Payload))
				require.Error(t, processErr, race)
				truncatePhase.Store("")
				if unknown {
					var evidence []struct {
						PhysicalCallID, RequestHash, PromptVersion, Outcome string
						RequestStartedAt, ResponseReceivedAt                time.Time
					}
					require.NoError(t, db.Raw(`SELECT physical_call_id,metadata->>'prompt_hash' request_hash,
 metadata->>'prompt_version' prompt_version,outcome,request_started_at,response_received_at
 FROM physical_model_calls WHERE tenant_id=1 AND metadata->>'recovery_plan_id'=?
 ORDER BY request_started_at`, staged.Plan.PlanID).Scan(&evidence).Error)
					for _, item := range evidence {
						phase, sent := providerHashes.Load(item.RequestHash)
						require.True(t, sent, "physical request hash must reconcile with actual synthetic HTTP")
						t.Logf("synthetic case=%s phase=%s physical evidence=%+v", race, phase, item)
					}
					require.ErrorIs(t, processErr, physicalcall.ErrOutcomeUnknown)
					var unknownCalls int64
					require.NoError(t, db.Table("physical_model_calls").
						Where("metadata->>'recovery_plan_id'=? AND outcome='response_incomplete'", staged.Plan.PlanID).
						Count(&unknownCalls).Error)
					require.EqualValues(t, 1, unknownCalls, "the first unknown stops subsequent stages/slugs")
					// The taxonomy case has no preceding new paid Map request;
					// Reduce also pays for its known taxonomy stage before the fault.
					expected := beforeProviderCalls + 1
					if race == "unknown-reduce" {
						expected++
					}
					require.Equal(t, expected, providerCalls.Load(), "unknown HTTP cannot be sent again")
					require.NoError(t, inspector.ArchiveTask(types.QueueWiki, receipt.TaskID))
					output, err = invoke(negative, "-rearm-archived-task", receipt.TaskID)
					require.Error(t, err, string(output))
					require.Error(t, svc.ProcessWikiIngest(ctx, asynq.NewTask(queued.Type, queued.Payload)))
					require.Equal(t, expected, providerCalls.Load(), "no automatic replay after archive")
					// A fresh delivery/context cannot use another prompt to bypass
					// the plan-wide durable refusal, even after claiming the exact op.
					claimer := pending.(interfaces.TaskPendingOpsWikiRecoveryClaimer)
					claimed, claimErr := claimer.ClaimWikiSourceRecovery(ctx, kb, negative, staged.Plan.PlanID,
						time.Now().Add(-time.Hour))
					require.NoError(t, claimErr)
					require.Len(t, claimed, 1)
					fresh := types.WithWikiClaimOwner(ctx, 1, kb,
						map[int64]time.Time{claimed[0].ID: *claimed[0].ClaimedAt})
					fresh, claimErr = repository.BindWikiBoundedSourceRecovery(
						fresh, repo, 1, kb, negative, staged.Plan.PlanID)
					require.NoError(t, claimErr)
					requestHashes := []string{evidence[len(evidence)-1].RequestHash, physicalDigest("other-request")}
					for _, requestHash := range requestHashes {
						metadata := physicalcall.Metadata{
							TenantID: 1, KnowledgeBaseID: kb, ModelID: recorded.GetModelID(),
							LogicalOperationID: "fresh-stage", PromptHash: requestHash,
							RecoveryPlanID: staged.Plan.PlanID, RecoveryKnowledgeID: negative,
							RecoverySourceVersion: staged.Plan.SourceVersion,
						}
						startErr := repository.NewPhysicalModelRecorder(db).Start(fresh, physicalcall.Started{
							PhysicalCallID: uuid.NewString(), Metadata: metadata, StartedAt: time.Now().UTC(),
						})
						require.ErrorIs(t, startErr, physicalcall.ErrOutcomeUnknown)
					}
					require.NoError(t, pending.ReleaseByIDs(fresh, []int64{claimed[0].ID}))
					afterBlock, readErr := repository.ReadWikiProcessingBlock(ctx, repo, kb)
					require.NoError(t, readErr)
					require.Equal(t, beforeBlock, afterBlock, "unknown cannot rotate the original block")
					afterLane, readErr := pending.PendingCount(ctx, wikiFinalizeTaskType,
						repository.WikiBoundedSourceFinalizeScope, staged.Plan.PlanID)
					require.NoError(t, readErr)
					require.Equal(t, beforeLane, afterLane, "unknown cannot settle or invent a finalize lane")
					var untouched types.TaskPendingOp
					require.NoError(t, db.Where("id=?", ops[outside].ID).Take(&untouched).Error)
					require.Equal(t, repository.WikiSourceRecoveryOperationDigest(ops[outside]),
						repository.WikiSourceRecoveryOperationDigest(untouched))
					require.Nil(t, untouched.ClaimedAt)
				}
				var retained types.TaskPendingOp
				require.NoError(t, db.Where("id=?", op.ID).Take(&retained).Error)
				require.Equal(
					t,
					repository.WikiSourceRecoveryOperationDigest(before),
					repository.WikiSourceRecoveryOperationDigest(retained),
				)
				if race != "claim" {
					require.Nil(t, retained.ClaimedAt)
				} else {
					require.NotNil(t, retained.ClaimedAt)
				}
				var calls int64
				require.NoError(
					t,
					db.Table("physical_model_calls").
						Where("metadata->>'recovery_plan_id'=?", staged.Plan.PlanID).
						Count(&calls).
						Error,
				)
				if unknown {
					wantCalls := int64(1)
					if race == "unknown-reduce" {
						wantCalls++
					}
					require.Equal(t, wantCalls, calls, "retain every actual admission and its budget")
					var doc types.Knowledge
					require.NoError(t, db.Where("id=?", negative).Take(&doc).Error)
					require.Equal(t, types.ParseStatusFinalizing, doc.ParseStatus)
					require.Equal(t, 1, doc.PendingSubtasksCount)
				} else {
					require.Zero(t, calls, race+" must fail before model admission")
				}
			}
			// A newly reviewed manifest cannot override a retained page/source hold.
			raw, _ = json.Marshal(
				map[string]any{"tenant": 1, "kb": kb, "count": 1, "docs": []map[string]string{{"id": outside}}},
			)
			require.NoError(t, os.WriteFile(manifest, raw, 0o600))
			require.NoError(t, db.Exec(`INSERT INTO knowledge_asset_wiki_holds
 (tenant_id,page_id,trash_record_id,knowledge_id,page_version,created_at) VALUES(1,?,?,?,?,?)`,
				prefix+"1", uuid.NewString(), outside, 1, time.Now().UTC()).Error)
			output, err = invoke(outside)
			require.Error(t, err, string(output))
			// Security/table blocks remain categorically ineligible.
			require.NoError(t, repository.WriteWikiProcessingBlock(ctx, repo, 1, kb, "strict_table_review_required"))
			output, err = invoke(outside)
			require.Error(t, err, string(output))
		})
	}
}
