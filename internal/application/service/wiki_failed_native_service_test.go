package service

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/testutil/syncdb"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestFailedWikiNativeServiceAbortRestart(t *testing.T) {
	for _, dialect := range []string{"sqlite", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			db := syncdb.Open(t, dialect)
			require.NoError(t, repository.InitializeWikiSourceGuardTransactions(db))
			pool, err := db.DB()
			require.NoError(t, err)
			pool.SetMaxOpenConns(1)
			pool.SetMaxIdleConns(1)
			require.NoError(t, db.AutoMigrate(&types.TaskPendingOp{}, &types.TaskDeadLetter{}))
			require.NoError(t, db.Exec(`CREATE TABLE knowledges (id TEXT PRIMARY KEY,tenant_id BIGINT,knowledge_base_id TEXT,parse_status TEXT,pending_subtasks_count INTEGER,error_message TEXT,processed_at TIMESTAMP,updated_at TIMESTAMP,deleted_at TIMESTAMP)`).Error)
			require.NoError(t, db.Exec(`CREATE TABLE knowledge_processing_spans (knowledge_id TEXT,attempt INTEGER)`).Error)
			require.NoError(t, db.Exec(`INSERT INTO knowledges (id,tenant_id,knowledge_base_id,parse_status,pending_subtasks_count) VALUES ('doc-1',1,'kb-1','finalizing',1)`).Error)
			require.NoError(t, db.Exec(`INSERT INTO knowledge_processing_spans (knowledge_id,attempt) VALUES ('doc-1',1)`).Error)
			p := repository.NewTaskPendingOpsRepository(db)
			op := &types.TaskPendingOp{TenantID: 1, TaskType: wikiTaskType, Scope: wikiTaskScope, ScopeID: "kb-1", Op: WikiOpIngest, DedupKey: "doc-1", Payload: []byte(`{"knowledge_id":"doc-1","attempt":1}`), FailCount: wikiMaxFailRetries}
			require.NoError(t, p.Enqueue(context.Background(), op))
			payload := WikiIngestPayload{TenantID: 1, KnowledgeBaseID: "kb-1", KnowledgeID: "doc-1"}
			claim := func() (context.Context, map[int64]time.Time) {
				rows, err := p.ClaimBatch(context.Background(), wikiTaskType, wikiTaskScope, "kb-1", 1, time.Now().Add(-time.Hour))
				require.NoError(t, err)
				require.Len(t, rows, 1)
				require.NotNil(t, rows[0].ClaimedAt)
				owner := map[int64]time.Time{rows[0].ID: *rows[0].ClaimedAt}
				bounded, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				t.Cleanup(cancel)
				return types.WithWikiClaimOwner(bounded, 1, "kb-1", owner), owner
			}
			ctx, claims := claim()
			injected := errors.New("terminal delete unavailable")
			require.NoError(t, db.Callback().Delete().Before("gorm:delete").Register("native:delete", func(tx *gorm.DB) {
				if tx.Statement.Table == "task_pending_ops" {
					tx.AddError(injected)
				}
			}))
			makeService := func() *wikiIngestService {
				knowledge := repository.NewKnowledgeRepository(db)
				return &wikiIngestService{pendingRepo: repository.NewTaskPendingOpsRepository(db), deadLetterRepo: repository.NewTaskDeadLetterRepository(db), knowledgeRepo: knowledge, knowledgeSvc: &knowledgeService{repo: knowledge}}
			}
			ops := []WikiPendingOp{{Op: WikiOpIngest, KnowledgeID: "doc-1", Attempt: 1, dbID: op.ID}}
			// Exercise the real service settlement, then the real detached CAS cleanup
			// used by ProcessWikiIngest's claimsSettled=false defer on returned errors.
			require.ErrorIs(t, makeService().requeueFailedOps(ctx, payload, ops), injected)
			var saved types.TaskPendingOp
			require.NoError(t, db.First(&saved, op.ID).Error)
			require.Equal(t, wikiMaxFailRetries, saved.FailCount, "failed settlement consumed retry budget before commit")
			require.NotNil(t, saved.ClaimedAt)
			var letters int64
			require.NoError(t, db.Model(&types.TaskDeadLetter{}).Count(&letters).Error)
			require.Zero(t, letters)
			canceled, cancel := context.WithCancel(ctx)
			cancel()
			released, err := releaseAbortedWikiClaims(canceled, p.(wikiOwnedClaimReleaser), payload, claims)
			require.NoError(t, err)
			require.EqualValues(t, 1, released)
			require.NoError(t, db.Callback().Delete().Remove("native:delete"))
			ctx, _ = claim()
			// Rebuild every repository and service object; nil wikiService remains valid.
			require.NoError(t, makeService().requeueFailedOps(ctx, payload, ops))
			var pending int64
			require.NoError(t, db.Model(&types.TaskPendingOp{}).Count(&pending).Error)
			require.Zero(t, pending)
			var dl types.TaskDeadLetter
			require.NoError(t, db.First(&dl).Error)
			require.Equal(t, wikiMaxFailRetries+1, dl.FailCount)
			require.False(t, dl.FailedAt.IsZero())
			var result struct {
				PendingSubtasksCount int
				ParseStatus          string
			}
			require.NoError(t, db.Table("knowledges").Where("id='doc-1'").Take(&result).Error)
			require.Zero(t, result.PendingSubtasksCount)
			require.Equal(t, "completed", result.ParseStatus)
			require.ErrorIs(t, makeService().requeueFailedOps(ctx, payload, ops), types.ErrWikiClaimChanged)
			require.Zero(t, pool.Stats().WaitCount, "non-nil native knowledge service must reuse the held transaction")
		})
	}
}

func TestFailedWikiNativeServiceLegacyEmptyPayloadAndNilServices(t *testing.T) {
	db := syncdb.Open(t, "sqlite")
	require.NoError(t, repository.InitializeWikiSourceGuardTransactions(db))
	require.NoError(t, db.AutoMigrate(&types.TaskPendingOp{}, &types.TaskDeadLetter{}))
	p := repository.NewTaskPendingOpsRepository(db)
	op := &types.TaskPendingOp{TenantID: 1, TaskType: wikiTaskType, Scope: wikiTaskScope, ScopeID: "kb-1", Op: WikiOpIngest, DedupKey: "doc-1", FailCount: wikiMaxFailRetries}
	require.NoError(t, p.Enqueue(context.Background(), op))
	s := &wikiIngestService{pendingRepo: p, deadLetterRepo: repository.NewTaskDeadLetterRepository(db)}
	require.NoError(t, s.requeueFailedOps(context.Background(), WikiIngestPayload{TenantID: 1, KnowledgeBaseID: "kb-1"}, []WikiPendingOp{{Op: WikiOpIngest, KnowledgeID: "doc-1", dbID: op.ID}}))
	var dl types.TaskDeadLetter
	require.NoError(t, db.First(&dl).Error)
	require.Equal(t, "doc-1", dl.RelatedID)
	require.Equal(t, wikiMaxFailRetries+1, dl.FailCount)
}

func TestFailedWikiNativeServiceRefreshRetractAndRecovery(t *testing.T) {
	for _, kind := range []string{"refresh", "retract", "recovery_missing_owner"} {
		t.Run(kind, func(t *testing.T) {
			db := syncdb.Open(t, "sqlite")
			require.NoError(t, repository.InitializeWikiSourceGuardTransactions(db))
			require.NoError(t, db.AutoMigrate(&types.TaskPendingOp{}, &types.TaskDeadLetter{}))
			require.NoError(t, db.Exec(`CREATE TABLE knowledges (id TEXT PRIMARY KEY,tenant_id BIGINT,knowledge_base_id TEXT,parse_status TEXT,pending_subtasks_count INT)`).Error)
			require.NoError(t, db.Exec(`INSERT INTO knowledges VALUES ('doc-1',1,'kb-1','finalizing',1)`).Error)
			opKind := WikiOpIngest
			if kind == "retract" {
				opKind = WikiOpRetract
			}
			p := repository.NewTaskPendingOpsRepository(db)
			op := &types.TaskPendingOp{TenantID: 1, TaskType: wikiTaskType, Scope: wikiTaskScope, ScopeID: "kb-1", Op: opKind, DedupKey: "doc-1", Payload: []byte(`{"knowledge_id":"doc-1","attempt":1}`), FailCount: wikiMaxFailRetries}
			require.NoError(t, p.Enqueue(context.Background(), op))
			s := &wikiIngestService{pendingRepo: p, deadLetterRepo: repository.NewTaskDeadLetterRepository(db), knowledgeRepo: repository.NewKnowledgeRepository(db)}
			payload := WikiIngestPayload{TenantID: 1, KnowledgeBaseID: "kb-1"}
			if kind == "recovery_missing_owner" {
				payload.RecoveryPlanID = "plan-1"
			}
			err := s.requeueFailedOps(context.Background(), payload, []WikiPendingOp{{Op: opKind, KnowledgeID: "doc-1", Attempt: 1, DerivedRefreshOnly: kind == "refresh", dbID: op.ID}})
			var letters int64
			require.NoError(t, db.Model(&types.TaskDeadLetter{}).Count(&letters).Error)
			if kind == "recovery_missing_owner" {
				require.ErrorIs(t, err, types.ErrWikiClaimChanged)
				require.Zero(t, letters)
			} else {
				require.NoError(t, err)
				require.EqualValues(t, 1, letters)
			}
			var result struct {
				PendingSubtasksCount int
				ParseStatus          string
			}
			require.NoError(t, db.Table("knowledges").Take(&result).Error)
			require.Equal(t, 1, result.PendingSubtasksCount)
			require.Equal(t, "finalizing", result.ParseStatus)
		})
	}
}

func TestFailedWikiNativeServiceSelectedSourceGuard(t *testing.T) {
	for _, dialect := range []string{"sqlite", "postgres"} {
		for _, outcome := range []string{"allow", "revoked"} {
			t.Run(dialect+"/"+outcome, func(t *testing.T) {
				// This fixture explicitly exercises the selected-source path. Keep
				// activation local to this subtest and this exact synthetic KB.
				t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "true")
				t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_ACTIVE_FILE", "")
				if dialect == "postgres" {
					t.Setenv("WIKI_SELECTION_NATIVE_TEST", "true")
				} else {
					t.Setenv("WIKI_SELECTION_NATIVE_TEST", "false")
				}
				f := prepareWikiSelectionFixture(t)
				db := f.DB
				require.NoError(t, repository.InitializeWikiSourceGuardTransactions(db))
				logSelectedGuardStage(t, "startup", nil)
				require.True(t, repository.WikiDocumentSelectionForKB("public-two"))
				require.False(t, repository.WikiDocumentSelectionForKB("unlisted-kb"))
				require.NoError(t, db.AutoMigrate(&types.TaskDeadLetter{}))
				addWikiSelectionDocument(t, db, "settlement-source", "web", "finalizing", "enabled")
				require.NoError(t, db.Model(&types.Knowledge{}).Where("id=?", "settlement-source").UpdateColumn("pending_subtasks_count", 1).Error)
				ctx, _, err := repository.BeginWikiDocumentGeneration(types.WithExecutionTenant(context.Background(), 1), repository.NewWikiPageRepository(db), "public-two")
				require.NoError(t, err)
				eligible, selected := repository.WikiSelectedDocument(ctx, "settlement-source")
				require.True(t, selected)
				require.True(t, eligible)
				logSelectedGuardStage(t, "selection", nil)
				pending := repository.NewTaskPendingOpsRepository(db)
				op := &types.TaskPendingOp{TenantID: 1, TaskType: wikiTaskType, Scope: wikiTaskScope, ScopeID: "public-two", Op: WikiOpIngest, DedupKey: "settlement-source", Payload: []byte(`{"knowledge_id":"settlement-source"}`), FailCount: wikiMaxFailRetries}
				require.NoError(t, pending.Enqueue(context.Background(), op))
				knowledge := repository.NewKnowledgeRepository(db)
				s := &wikiIngestService{pendingRepo: pending, deadLetterRepo: repository.NewTaskDeadLetterRepository(db), knowledgeRepo: knowledge, knowledgeSvc: &knowledgeService{repo: knowledge}}
				pool, err := db.DB()
				require.NoError(t, err)
				pool.SetMaxOpenConns(1)
				pool.SetMaxIdleConns(1)
				// This private fixture has no concurrent users. Install the read
				// observation before requests; it never changes query or authority.
				var liveSourceReads atomic.Int64
				const readProbe = "test:selected_guard:live_read"
				require.NoError(t, db.Callback().Query().After("gorm:query").Register(readProbe, func(tx *gorm.DB) {
					if tx.Statement != nil && tx.Statement.Table == "knowledges" && tx.Error == nil {
						liveSourceReads.Add(1)
					}
				}))
				t.Cleanup(func() { require.NoError(t, db.Callback().Query().Remove(readProbe)) })
				authorityCtx, cancelAuthority := context.WithTimeout(ctx, 3*time.Second)
				defer cancelAuthority()
				if outcome == "revoked" {
					_, beforeErr := s.generationKnowledge(authorityCtx, "settlement-source")
					logSelectedGuardStage(t, "source_before_revoke", beforeErr)
					require.NoError(t, beforeErr, "same generation context must read before revocation")
					require.True(t, repository.WikiDocumentSelectionForKB("public-two"))
					require.NoError(t, db.WithContext(authorityCtx).Model(&types.Knowledge{}).Where("id=?", "settlement-source").UpdateColumn("enable_status", "disabled").Error)
				}
				var beforeOp types.TaskPendingOp
				require.NoError(t, db.First(&beforeOp, op.ID).Error)
				var beforeSource struct {
					PendingSubtasksCount int
					ParseStatus          string
					EnableStatus         string
				}
				require.NoError(t, db.Table("knowledges").Select("pending_subtasks_count,parse_status,enable_status").Where("id=?", "settlement-source").Take(&beforeSource).Error)
				liveSourceReads.Store(0)
				_, authorityErr := s.generationKnowledge(authorityCtx, "settlement-source")
				logSelectedGuardStage(t, "source_authority", authorityErr)
				if outcome == "allow" {
					require.NoError(t, authorityErr)
				} else {
					require.Error(t, authorityErr)
					require.ErrorIs(t, authorityErr, repository.ErrWikiMCPUnverified)
					require.True(t, repository.WikiDocumentSelectionForKB("public-two"))
					require.Greater(t, liveSourceReads.Load(), int64(0), "revoked read must reach a live source query")
					require.NotErrorIs(t, authorityErr, repository.ErrWikiCheckpointUnavailable)
					require.NotErrorIs(t, authorityErr, context.DeadlineExceeded)
				}
				cancelAuthority()
				bounded, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				liveSourceReads.Store(0)
				err = s.requeueFailedOps(bounded, WikiIngestPayload{TenantID: 1, KnowledgeBaseID: "public-two"}, []WikiPendingOp{{Op: WikiOpIngest, KnowledgeID: "settlement-source", dbID: op.ID}})
				logSelectedGuardStage(t, "settlement", err)
				var dl int64
				require.NoError(t, db.Model(&types.TaskDeadLetter{}).Count(&dl).Error)
				if outcome == "allow" {
					require.NoError(t, err)
					require.EqualValues(t, 1, dl)
				} else {
					require.Error(t, err)
					require.ErrorIs(t, err, repository.ErrWikiMCPUnverified)
					require.True(t, repository.WikiDocumentSelectionForKB("public-two"))
					require.Greater(t, liveSourceReads.Load(), int64(0), "revoked settlement must reach a live source query")
					require.NotErrorIs(t, err, context.DeadlineExceeded)
					require.NotErrorIs(t, err, repository.ErrWikiCheckpointUnavailable)
					require.Zero(t, dl)
					var saved types.TaskPendingOp
					require.NoError(t, db.First(&saved, op.ID).Error)
					require.Equal(t, wikiMaxFailRetries, saved.FailCount)
					require.Equal(t, beforeOp, saved, "rejected settlement must preserve the entire owned op")
					afterSource := beforeSource
					require.NoError(t, db.Table("knowledges").Select("pending_subtasks_count,parse_status,enable_status").Where("id=?", "settlement-source").Take(&afterSource).Error)
					require.Equal(t, beforeSource, afterSource, "rejection must not release a slot or change source state")
				}
				require.Zero(t, pool.Stats().WaitCount, "native generation permission checks must stay on the transaction connection")
			})
		}
	}
}

func logSelectedGuardStage(t *testing.T, stage string, err error) {
	t.Helper()
	code := "OK"
	switch {
	case err == nil:
	case errors.Is(err, repository.ErrWikiMCPUnverified):
		code = "SOURCE_UNVERIFIED"
	case errors.Is(err, repository.ErrWikiMCPInputsChanged):
		code = "SOURCE_CHANGED"
	case errors.Is(err, types.ErrLegacySourceRestricted):
		code = "SOURCE_RESTRICTED"
	case errors.Is(err, repository.ErrWikiCheckpointUnavailable):
		code = "CHECKPOINT_UNAVAILABLE"
	case errors.Is(err, context.DeadlineExceeded):
		code = "DEADLINE"
	default:
		code = "OTHER_FAILURE"
	}
	t.Logf("wiki_guard_stage=%s code=%s", stage, code)
}
