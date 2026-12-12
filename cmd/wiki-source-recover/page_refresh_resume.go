package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/hibiken/asynq"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func inspectArchivedPageRefresh(info *asynq.TaskInfo, tenant uint64, kb, source string) (sourceTrigger, error) {
	var payload sourceTrigger
	if info == nil || info.State != asynq.TaskStateArchived || info.Type != types.TypeWikiPageRefresh ||
		info.MaxRetry != 0 || info.LastErr != repository.ErrWikiMCPInputsChanged.Error() ||
		json.Unmarshal(info.Payload, &payload) != nil || payload.TenantID != tenant ||
		payload.KnowledgeBaseID != kb || payload.KnowledgeID != source ||
		payload.RecoveryPlanID == "" || !payload.PageRefreshOnly {
		return payload, errors.New("page resume requires its exact pre-model snapshot-failure archive")
	}
	return payload, nil
}

func rejectLivePageRefresh(inspector *asynq.Inspector, plan string) error {
	lists := []func(string, ...asynq.ListOption) ([]*asynq.TaskInfo, error){
		inspector.ListActiveTasks, inspector.ListPendingTasks, inspector.ListScheduledTasks, inspector.ListRetryTasks,
	}
	for _, list := range lists {
		for page := 1; ; page++ {
			if page > 50 {
				return errors.New("page delivery inventory exceeds its inspection budget")
			}
			tasks, err := list(types.QueueWiki, asynq.Page(page), asynq.PageSize(100))
			if err != nil {
				return errors.New("cannot verify page delivery inventory")
			}
			for _, task := range tasks {
				if task.Type != types.TypeWikiPageRefresh {
					continue
				}
				var payload sourceTrigger
				if json.Unmarshal(task.Payload, &payload) != nil || payload.RecoveryPlanID == plan {
					return errors.New("page delivery already live or cannot be inspected")
				}
			}
			if len(tasks) < 100 {
				break
			}
		}
	}
	return nil
}

func resumeSinglePageRefresh(ctx context.Context, db *gorm.DB, tenant uint64,
	kb, source, page, taskID, expected, dir string, apply bool,
) error {
	result, err := prepareSinglePageRefreshResume(ctx, db, tenant, kb, source, page, taskID, expected, dir, apply)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(result)
}

func prepareSinglePageRefreshResume(ctx context.Context, db *gorm.DB, tenant uint64,
	kb, source, page, taskID, expected, dir string, apply bool,
) (map[string]any, error) {
	redisDB, err := strconv.Atoi(os.Getenv("REDIS_DB"))
	if err != nil && os.Getenv("REDIS_DB") != "" {
		return nil, errors.New("invalid Redis database")
	}
	inspector := asynq.NewInspector(asynq.RedisClientOpt{
		Addr: os.Getenv("REDIS_ADDR"), Password: os.Getenv("REDIS_PASSWORD"),
		Username: os.Getenv("REDIS_USERNAME"), DB: redisDB, DialTimeout: 5 * time.Second,
		ReadTimeout: 3 * time.Second, WriteTimeout: 3 * time.Second,
	})
	defer func() { _ = inspector.Close() }()
	var result map[string]any
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		info, err := inspector.GetTaskInfo(types.QueueWiki, taskID)
		if err != nil || info.ID != taskID {
			return errors.New("cannot inspect the exact page archive")
		}
		payload, err := inspectArchivedPageRefresh(info, tenant, kb, source)
		if err != nil {
			return err
		}
		if apply {
			// The plan lock also fences physical admission. The operation lock
			// prevents claiming until RunTask completes; neither row is changed.
			var plan types.TaskPendingOp
			if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).Where(
				"tenant_id=? AND scope='wiki_source_recovery_plan' AND scope_id=? AND "+
					"dedup_key=? AND op='planned' AND claimed_at IS NULL",
				tenant, kb, payload.RecoveryPlanID).Take(&plan).Error; err != nil {
				return err
			}
			var stored repository.WikiSourceRecoveryPlan
			if json.Unmarshal(plan.Payload, &stored) != nil {
				return errors.New("page plan cannot be decoded")
			}
			var operation types.TaskPendingOp
			if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).
				Where("id=? AND tenant_id=? AND claimed_at IS NULL", stored.OperationID, tenant).
				Take(&operation).Error; err != nil {
				return err
			}
		}
		preview, err := repository.InspectWikiSinglePageRefreshResume(
			ctx, tx, tenant, kb, source, page, payload.RecoveryPlanID)
		if err != nil {
			return err
		}
		if err := rejectLivePageRefresh(inspector, payload.RecoveryPlanID); err != nil {
			return err
		}
		snapshot := digest([]any{"wiki-page-archive-resume-v1", preview.Snapshot, info})
		result = map[string]any{
			"preview": preview, "snapshot": snapshot, "task_id": taskID, "archived_task_sha256": digest(info),
			"apply": false, "new_plan": false, "new_operation": false, "budget_changed": false,
		}
		if !apply {
			return nil
		}
		if expected != snapshot || !filepath.IsAbs(dir) {
			return errors.New("reviewed page resume snapshot and absolute receipt directory required")
		}
		if err := writePrivate(dir, payload.RecoveryPlanID+"-page-resume-intent.json", result); err != nil {
			return err
		}
		current, err := inspector.GetTaskInfo(types.QueueWiki, taskID)
		if err != nil || digest(current) != digest(info) {
			return errors.New("page archive changed before resume")
		}
		if err := inspector.RunTask(types.QueueWiki, taskID); err != nil {
			return errors.New("page resume acknowledgement unavailable; inspect the exact task before retrying")
		}
		result["apply"] = true
		return nil
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: !apply})
	if err != nil {
		return nil, err
	}
	if apply {
		if err := writePrivate(dir, result["preview"].(*repository.WikiSinglePageRefreshPreview).Plan.PlanID+
			"-page-resume-receipt.json", result); err != nil {
			return nil, err
		}
	}
	return result, nil
}
