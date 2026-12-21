package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestWikiConcreteRetiredFinalizePostgres(t *testing.T) {
	if os.Getenv("WIKI_SELECTION_NATIVE_TEST") != "true" || os.Getenv("FEISHU_LEGACY_TEST_DSN") == "" {
		if os.Getenv("REQUIRE_WIKI_ON_DEMAND_POSTGRES") == "1" {
			t.Fatal("concrete retirement requires isolated PostgreSQL")
		}
		t.Skip("isolated PostgreSQL not configured")
	}
	for _, scenario := range []string{
		"source_deleted", "source_deleted_ordinary", "source_absent", "target_deleted",
		"source_storage", "source_held", "target_held",
		"source_unverified", "target_unverified", "cross_tenant", "source_drift", "slug_restored",
	} {
		t.Run(scenario, func(t *testing.T) {
			t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "true")
			f := prepareWikiSelectionFixture(t)
			db, err := types.EnableAssetLifecycleGuards(types.EnableLegacyReadGuards(f.DB))
			require.NoError(t, err)
			ctx := types.WithExecutionTenant(context.Background(), 1)
			repo := repository.NewWikiPageRepository(db)
			pending := repository.NewTaskPendingOpsRepository(db)
			model := &retiredFinalizeModel{}
			storageFailure := errors.New("synthetic retirement metadata storage failure")
			kb := &onDemandTestKBService{durableFinalizeKB: durableFinalizeKB{model: "model"}, tenantID: 1}
			pages := &wikiPageService{repo: repo, kbService: kb}
			svc := &wikiIngestService{
				wikiService: pages, kbService: kb, pendingRepo: pending,
				modelService: &durableFinalizeModels{model: model}, task: &wikiGuardTaskQueue{},
				knowledgeSvc: &knowledgeService{
					repo:   repository.NewKnowledgeRepository(db),
					config: &config.Config{PersonalMCP: &config.PersonalMCPConfig{Enabled: true}},
				},
			}
			if scenario == "source_deleted_ordinary" {
				svc.knowledgeSvc.(*knowledgeService).config.PersonalMCP.Enabled = false
			}
			begin := func() context.Context {
				work, _, beginErr := repository.BeginWikiDocumentRefreshGeneration(ctx, repo, "public-two")
				require.NoError(t, beginErr)
				return work
			}
			work := begin()
			for _, name := range []string{"target", "source"} {
				body := "Current target body"
				if name == "source" {
					body = "Current source [[concept/target|target]]."
				}
				_, err := pages.CreatePage(work, &types.WikiPage{
					ID: "retirement-" + name, TenantID: 1, KnowledgeBaseID: "public-two",
					Slug: "concept/" + name, Title: name, Content: body, PageType: types.WikiPageTypeConcept,
					Status: types.WikiPageStatusPublished, SourceRefs: types.StringArray{"public-two-doc"},
				})
				require.NoError(t, err)
			}
			payload, _ := json.Marshal(wikiFinalizeRow{Slug: "concept/source"})
			row := &types.TaskPendingOp{
				TenantID: 1, TaskType: wikiFinalizeTaskType, Scope: wikiTaskScope, ScopeID: "public-two",
				Op: wikiFinalizeOpSlug, DedupKey: scenario, Payload: payload, EnqueuedAt: time.Now(),
			}
			require.NoError(t, pending.Enqueue(ctx, row))
			switch scenario {
			case "source_deleted",
				"source_deleted_ordinary",
				"source_absent",
				"source_storage",
				"cross_tenant",
				"source_drift",
				"slug_restored":
				require.NoError(t, pages.DeletePage(work, "public-two", "concept/source"))
				if scenario == "source_absent" {
					require.NoError(t, db.Exec("DELETE FROM wiki_pages WHERE id='retirement-source'").Error)
				}
				if scenario == "source_storage" {
					require.NoError(
						t,
						db.Callback().Row().Before("gorm:row").Register("test:retirement_storage", func(tx *gorm.DB) {
							if strings.Contains(
								tx.Statement.SQL.String(),
								"SELECT id,tenant_id,version,deleted_at FROM wiki_pages",
							) {
								_ = tx.AddError(storageFailure)
							}
						}),
					)
				}
			case "target_deleted":
				require.NoError(t, pages.DeletePage(work, "public-two", "concept/target"))
			case "source_unverified", "target_unverified":
				name := "source"
				if scenario == "target_unverified" {
					name = "target"
				}
				require.NoError(t, db.Exec("UPDATE wiki_pages SET content='unverified fixture' WHERE id=?",
					"retirement-"+name).Error)
			case "source_held", "target_held":
				name := "source"
				if scenario == "target_held" {
					name = "target"
					require.NoError(t, repo.(wikiBacklinkStore).
						UpdateBacklink(work, "public-two", "concept/target", "concept/source", false))
				}
				require.NoError(t, db.Exec(`INSERT INTO knowledge_asset_wiki_holds
 (tenant_id,page_id,trash_record_id,knowledge_id,page_version,created_at)
 VALUES(1,?,'retirement-hold','public-two-doc',1,?)`, "retirement-"+name, time.Now()).Error)
			}
			heldState := func() string {
				sqlDB, sqlErr := db.DB()
				require.NoError(t, sqlErr)
				var state string
				require.NoError(t, sqlDB.QueryRowContext(ctx, `SELECT jsonb_build_object(
 'pages',(SELECT jsonb_agg(to_jsonb(p) ORDER BY id) FROM wiki_pages p
 WHERE tenant_id=1 AND knowledge_base_id='public-two' AND id IN ('retirement-source','retirement-target')),
 'seals',(SELECT jsonb_agg(to_jsonb(s) ORDER BY page_id) FROM wiki_mcp_provenance s
 WHERE tenant_id=1 AND knowledge_base_id='public-two' AND page_id IN ('retirement-source','retirement-target')),
 'holds',(SELECT jsonb_agg(to_jsonb(h) ORDER BY page_id,trash_record_id) FROM knowledge_asset_wiki_holds h
 WHERE tenant_id=1 AND page_id='retirement-target'),
 'lane',(SELECT jsonb_agg(to_jsonb(o) ORDER BY id) FROM task_pending_ops o
 WHERE tenant_id=1 AND scope='knowledge_base' AND scope_id='public-two' AND task_type='wiki:finalize')
 )::text`).Scan(&state))
				return state
			}
			beforeHeld := ""
			if scenario == "target_held" {
				beforeHeld = heldState()
				var linked bool
				require.NoError(t, db.Raw(`SELECT jsonb_exists(in_links::jsonb,'concept/source') FROM wiki_pages
 WHERE tenant_id=1 AND knowledge_base_id='public-two' AND id='retirement-target'`).Scan(&linked).Error)
				require.False(t, linked, "held target starts with a real missing backlink")
			}
			if scenario == "cross_tenant" || scenario == "source_drift" || scenario == "slug_restored" {
				work = repository.WithWikiBacklinkRetirements(begin(), "public-two")
				switch scenario {
				case "cross_tenant":
					work = types.WithExecutionTenant(work, 99)
					require.ErrorIs(t, pages.reconcileAffectedBacklinks(work, "public-two", []string{"concept/source"}),
						types.ErrLegacySourceRestricted)
				case "source_drift":
					require.NoError(
						t,
						db.Exec("UPDATE knowledges SET title='changed source' WHERE id='public-two-doc'").Error,
					)
					require.ErrorIs(t, pages.reconcileAffectedBacklinks(work, "public-two", []string{"concept/source"}),
						repository.ErrWikiMCPInputsChanged)
				case "slug_restored":
					require.NoError(t, pages.reconcileAffectedBacklinks(work, "public-two", []string{"concept/source"}))
					var ids []int64
					require.NoError(t, db.Model(&types.TaskPendingOp{}).
						Where("scope=? AND scope_id=?", wikiTaskScope, "public-two").
						Where("task_type=?", wikiFinalizeTaskType).
						Pluck("id", &ids).Error)
					sqlDB, sqlErr := db.DB()
					require.NoError(t, sqlErr)
					restore, sqlErr := sqlDB.BeginTx(ctx, nil)
					require.NoError(t, sqlErr)
					defer func() { _ = restore.Rollback() }()
					_, sqlErr = restore.ExecContext(ctx,
						"UPDATE wiki_pages SET deleted_at=NULL WHERE id='retirement-source'")
					require.NoError(t, sqlErr)
					epochAttempt := make(chan struct{})
					var observed sync.Once
					require.NoError(
						t,
						db.Callback().Query().Before("gorm:query").Register("test:retired_epoch", func(tx *gorm.DB) {
							if tx.Statement.Table == "wiki_mcp_kb_epochs" {
								observed.Do(func() { close(epochAttempt) })
							}
						}),
					)
					result := make(chan error, 1)
					go func() {
						handled, settleErr := repository.SettleWikiRetiredFinalize(work, repo, "public-two", ids)
						if !handled && settleErr == nil {
							settleErr = repository.ErrWikiMCPUnverified
						}
						result <- settleErr
					}()
					select {
					case <-epochAttempt:
					case <-time.After(10 * time.Second):
						t.Fatal("settlement did not reach the retirement epoch fence")
					}
					require.NoError(t, restore.Commit())
					settleErr := <-result
					require.ErrorIs(t, settleErr, repository.ErrWikiMCPInputsChanged)
				}
			} else {
				trigger, _ := json.Marshal(WikiIngestPayload{TenantID: 1, KnowledgeBaseID: "public-two"})
				finalizeErr := svc.ProcessWikiFinalize(ctx, asynq.NewTask(types.TypeWikiFinalize, trigger))
				switch scenario {
				case "source_storage":
					require.ErrorIs(t, finalizeErr, storageFailure)
				case "source_held", "source_unverified":
					require.ErrorIs(t, finalizeErr, repository.ErrWikiPageNotFound)
				case "target_held":
					require.ErrorIs(t, finalizeErr, gorm.ErrRecordNotFound)
					require.Equal(t, beforeHeld, heldState(), "refusal preserves pages, seals, hold and complete lane")
					page, readErr := repo.GetBySlug(begin(), "public-two", "concept/target")
					require.Nil(t, page)
					require.ErrorIs(t, readErr, repository.ErrWikiPageNotFound)
				case "target_unverified":
					require.ErrorIs(t, finalizeErr, gorm.ErrRecordNotFound)
				default:
					require.NoError(t, finalizeErr)
				}
			}
			remaining, err := pending.PendingCount(ctx, wikiFinalizeTaskType, wikiTaskScope, "public-two")
			require.NoError(t, err)
			if scenario == "source_deleted" || scenario == "source_deleted_ordinary" ||
				scenario == "source_absent" || scenario == "target_deleted" {
				require.Zero(t, remaining)
				var deleted int64
				require.NoError(t, db.Raw("SELECT count(*) FROM wiki_pages WHERE id IN "+
					"('retirement-source','retirement-target') AND deleted_at IS NOT NULL").Scan(&deleted).Error)
				if scenario == "source_absent" {
					require.Zero(t, deleted)
					var present int64
					require.NoError(
						t,
						db.Raw("SELECT count(*) FROM wiki_pages WHERE id='retirement-source'").Scan(&present).Error,
					)
					require.Zero(t, present, "finalize cannot recreate a physically absent page")
				} else {
					require.EqualValues(t, 1, deleted, "finalize must not resurrect a deleted page")
				}
				if scenario == "target_deleted" {
					page, readErr := repo.GetBySlug(begin(), "public-two", "concept/source")
					require.NoError(t, readErr)
					require.Empty(t, page.OutLinks, "ordinary dead-link cleanup must converge")
				}
			} else {
				require.EqualValues(t, 1, remaining, "refusal must retain the original finalize row")
			}
			require.LessOrEqual(
				t,
				model.calls,
				1,
				"only the existing index step may generate; retirement adds no model call",
			)
		})
	}
}
