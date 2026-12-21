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
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
)

// This test deliberately crosses the real process/SQL/Redis CLI boundary.
// Ordinary worker tests cannot prove the reviewed recovery entry point works.
func TestWikiBoundedSourceCLIBlockedIngestFinalizePostgres(t *testing.T) {
	if os.Getenv("WIKI_SELECTION_NATIVE_TEST") != "true" || os.Getenv("FEISHU_LEGACY_TEST_DSN") == "" || os.Getenv("REDIS_ADDR") == "" {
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
			db := types.EnableLegacyReadGuards(f.DB)
			require.Equal(t, "postgres", db.Name())
			kb, first, second, outside := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
			t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", kb)
			var anchor types.KnowledgeBase
			require.NoError(t, db.Where("id='public-two'").Take(&anchor).Error)
			anchor.ID = kb
			require.NoError(t, db.Create(&anchor).Error)
			for _, id := range []string{first, second, outside} {
				addWikiSelectionDocument(t, db, id, "web", "finalizing", "enabled")
				require.NoError(t, db.Model(&types.Knowledge{}).Where("id=?", id).Updates(map[string]any{
					"knowledge_base_id": kb, "pending_subtasks_count": 1, "summary_status": types.SummaryStatusCompleted,
				}).Error)
				require.NoError(t, db.Model(&types.Chunk{}).Where("knowledge_id=?", id).Updates(map[string]any{
					"knowledge_base_id": kb, "content": "Verified current operational document explaining Unsealed Collision rules, requirements and procedures in sufficient detail for Wiki extraction.",
				}).Error)
			}
			now := time.Now().UTC()
			require.NoError(t, db.Exec(`INSERT INTO wiki_pages(id,tenant_id,knowledge_base_id,slug,title,page_type,status,
 content,summary,aliases,page_metadata,source_refs,version,last_edit_source,created_at,updated_at)
 SELECT ? || g,1,?,'concept/bulk-' || g,'Bulk ' || g,'concept','published',
 'UNREVIEWED_BULK_SECRET','old','[]'::json,'{}'::json,CAST(? AS json),1,'pipeline',?,?
 FROM generate_series(1,?) g`, kb, kb, fmt.Sprintf(`["%s"]`, outside), now, now, shape.active-2).Error)
			for i, entry := range []struct{ id, slug, kind, source string }{{"collision", "concept/unsealed-collision", "concept", first}, {"index", "index", "index", second}} {
				require.NoError(t, db.Exec(`INSERT INTO wiki_pages(id,tenant_id,knowledge_base_id,slug,title,page_type,status,
 content,summary,aliases,page_metadata,source_refs,version,last_edit_source,created_at,updated_at)
 VALUES(?,1,?,?,?,?,'published','UNREVIEWED_OLD_SECRET','old','["OLD_ALIAS_SECRET"]'::json,
 '{"old":"OLD_METADATA_SECRET"}'::json,CAST(? AS json),1,'pipeline',?,?)`,
					kb+entry.id, kb, entry.slug, fmt.Sprint("Old ", i), entry.kind, fmt.Sprintf(`["%s"]`, entry.source), now, now).Error)
			}
			if shape.deleted > 0 {
				require.NoError(t, db.Exec(`INSERT INTO wiki_pages(id,tenant_id,knowledge_base_id,slug,title,page_type,status,
 content,summary,source_refs,version,last_edit_source,created_at,updated_at,deleted_at)
 SELECT ? || '-deleted-' || g,1,?,'isolated/deleted-' || g,'Deleted','concept','published',
 'SOFT_DELETED_SECRET','old','[]'::json,1,'pipeline',?,?,? FROM generate_series(1,?) g`,
					kb, kb, now, now, now, shape.deleted).Error)
			}
			ctx := types.WithExecutionTenant(context.Background(), 1)
			repo := repository.NewWikiPageRepository(db)
			pending := repository.NewTaskPendingOpsRepository(db)
			ops := map[string]types.TaskPendingOp{}
			for _, id := range []string{first, second, outside} {
				payload, _ := json.Marshal(WikiPendingOp{Op: WikiOpIngest, KnowledgeID: id, Attempt: 1, Language: "zh-CN"})
				op := types.TaskPendingOp{TenantID: 1, TaskType: wikiTaskType, Scope: wikiTaskScope, ScopeID: kb, Op: WikiOpIngest,
					DedupKey: id, Payload: payload, EnqueuedAt: now, FailCount: 2}
				require.NoError(t, db.Create(&op).Error)
				ops[id] = op
			}
			require.NoError(t, repository.WriteWikiProcessingBlock(ctx, repo, 1, kb, "verified_regeneration_required"))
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
			raw, _ := json.Marshal(map[string]any{"tenant": 1, "kb": kb, "count": 2, "docs": []map[string]string{{"id": first}, {"id": second}}})
			require.NoError(t, os.WriteFile(manifest, raw, 0600))
			dsn := db.Dialector.(*postgres.Dialector).Config.DSN
			invoke := func(id string, extra ...string) ([]byte, error) {
				args := []string{"-scope", "source", "-tenant", "1", "-kb", kb, "-source", id, "-attempt", "1",
					"-source-manifest", manifest, "-max-model-calls", "16"}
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
			model := &onDemandTestChatModel{forbidden: []string{"UNREVIEWED_BULK_SECRET", "UNREVIEWED_OLD_SECRET", "OLD_ALIAS_SECRET", "OLD_METADATA_SECRET", "SOFT_DELETED_SECRET"}}
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, readErr := io.ReadAll(r.Body)
				if readErr != nil {
					http.Error(w, readErr.Error(), 500)
					return
				}
				var request []json.RawMessage
				var messages []chat.Message
				if json.Unmarshal(raw, &request) != nil || len(request) == 0 || json.Unmarshal(request[0], &messages) != nil {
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
			knowledgeRepo := repository.NewKnowledgeRepository(db)
			kbSvc := &onDemandTestKBService{durableFinalizeKB: durableFinalizeKB{model: recorded.GetModelID()}, tenantID: 1}
			svc.wikiService = &wikiPageService{repo: repo, kbService: kbSvc}
			svc.kbService = kbSvc
			svc.knowledgeRepo = knowledgeRepo
			svc.knowledgeSvc = &knowledgeService{repo: knowledgeRepo, config: &config.Config{PersonalMCP: &config.PersonalMCPConfig{Enabled: true}}}
			svc.modelService = &durableFinalizeModels{model: recorded}
			svc.pendingRepo = pending
			svc.task = &wikiGuardTaskQueue{}
			svc.deadLetterRepo = repository.NewTaskDeadLetterRepository(db)
			ordinary, _ := json.Marshal(WikiIngestPayload{TenantID: 1, KnowledgeBaseID: kb})
			require.ErrorIs(t, svc.ProcessWikiIngest(ctx, asynq.NewTask(types.TypeWikiIngest, ordinary)), asynq.SkipRetry)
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
				trigger, _ := json.Marshal(WikiIngestPayload{TenantID: 1, KnowledgeBaseID: kb, KnowledgeID: id, RecoveryPlanID: staged.Plan.PlanID, Language: "zh-CN"})
				require.NoError(t, svc.ProcessWikiIngest(ctx, asynq.NewTask(types.TypeWikiIngest, trigger)))
				var doc types.Knowledge
				require.NoError(t, db.Where("id=?", id).Take(&doc).Error)
				require.Equal(t, types.ParseStatusCompleted, doc.ParseStatus)
				require.Zero(t, doc.PendingSubtasksCount)
				remaining, countErr := pending.PendingCount(ctx, wikiFinalizeTaskType, repository.WikiBoundedSourceFinalizeScope, staged.Plan.PlanID)
				require.NoError(t, countErr)
				require.Zero(t, remaining)
				var calls int64
				require.NoError(t, db.Table("physical_model_calls").Where("metadata->>'recovery_plan_id'=?", staged.Plan.PlanID).Count(&calls).Error)
				require.Positive(t, calls)
				require.LessOrEqual(t, calls, int64(16))
				current, readErr := repository.ReadWikiProcessingBlock(ctx, repo, kb)
				require.NoError(t, readErr)
				require.Equal(t, block, current, "source plan must never clear or rotate the KB block")
			}
			var untouched types.TaskPendingOp
			require.NoError(t, db.Where("id=?", ops[outside].ID).Take(&untouched).Error)
			require.Equal(t, repository.WikiSourceRecoveryOperationDigest(ops[outside]), repository.WikiSourceRecoveryOperationDigest(untouched))
			require.Nil(t, untouched.ClaimedAt)
			var active, deleted int64
			require.NoError(t, db.Table("wiki_pages").Where("knowledge_base_id=? AND deleted_at IS NULL", kb).Count(&active).Error)
			require.GreaterOrEqual(t, active, int64(shape.active))
			require.NoError(t, db.Table("wiki_pages").Where("knowledge_base_id=? AND deleted_at IS NOT NULL", kb).Count(&deleted).Error)
			require.EqualValues(t, shape.deleted, deleted)
			require.Empty(t, model.forbiddenHits)
		})
	}
}
