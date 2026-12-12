package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/hibiken/asynq"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// This supplemental page delivery owns no parse slot and never recreates a
// consumed source operation. Its new operation and cap commit atomically.
func runSinglePageRefresh(
	tenant uint64, kb, source, page string, callBudget int, expected, dir string, apply bool, archived ...string,
) error {
	if apply && (os.Getenv("KNOWHUB_WIKI_PAGE_RECOVERY") != "1" ||
		os.Getenv("KNOWHUB_WIKI_PHYSICAL_CALLS") != "1") {
		return errors.New("single-page apply requires the existing durable checkpoint and physical-call controls")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	db, err := gorm.Open(postgres.Open(os.Getenv("WIKI_REGEN_POSTGRES_DSN")), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		return errors.New("cannot open page refresh database")
	}
	pool, err := db.DB()
	if err != nil {
		return err
	}
	defer func() { _ = pool.Close() }()
	pool.SetMaxOpenConns(1)
	if len(archived) > 1 {
		return errors.New("only one exact page delivery may resume")
	}
	if len(archived) == 1 && archived[0] != "" {
		if callBudget != 1 {
			return errors.New("page resume retains its existing one-call cap")
		}
		return resumeSinglePageRefresh(ctx, db, tenant, kb, source, page, archived[0], expected, dir, apply)
	}
	preview, err := repository.PrepareWikiSinglePageRefresh(ctx, db, tenant, kb, source, page, callBudget, "", false)
	if err != nil {
		return err
	}
	if !apply {
		return json.NewEncoder(os.Stdout).Encode(preview)
	}
	if expected != preview.Snapshot || !filepath.IsAbs(dir) {
		return errors.New("reviewed snapshot and absolute private receipt directory required")
	}
	redisDB, err := strconv.Atoi(os.Getenv("REDIS_DB"))
	if err != nil && os.Getenv("REDIS_DB") != "" {
		return errors.New("invalid Redis database")
	}
	options := asynq.RedisClientOpt{
		Addr: os.Getenv("REDIS_ADDR"), Password: os.Getenv("REDIS_PASSWORD"),
		Username: os.Getenv("REDIS_USERNAME"), DB: redisDB, DialTimeout: 5 * time.Second,
		ReadTimeout: 3 * time.Second, WriteTimeout: 3 * time.Second,
	}
	inspector := asynq.NewInspector(options)
	defer func() { _ = inspector.Close() }()
	id := "wiki-page-refresh-" + preview.Snapshot
	if _, err = inspector.GetTaskInfo(types.QueueWiki, id); err == nil {
		return errors.New("page trigger already exists; do not repeat admission")
	}
	if !errors.Is(err, asynq.ErrTaskNotFound) && !errors.Is(err, asynq.ErrQueueNotFound) {
		return errors.New("page trigger inspection unavailable; no plan admitted")
	}
	// Capture metadata only. The existing atomic page replacement keeps the
	// old body in revision history; no full-database backup or body SQL read.
	if err = writePrivate(dir, id+"-intent.json", preview); err != nil {
		return err
	}
	admitted, err := repository.PrepareWikiSinglePageRefresh(ctx, db, tenant, kb, source, page,
		callBudget, expected, true)
	if err != nil {
		return err
	}
	if admitted.Plan == nil {
		return errors.New("page plan admission absent")
	}
	payload, err := json.Marshal(sourceTrigger{
		TenantID: tenant, KnowledgeBaseID: kb, KnowledgeID: source,
		RecoveryPlanID: admitted.Plan.PlanID, PageRefreshOnly: true, Language: "zh-CN",
	})
	if err != nil {
		return err
	}
	client := asynq.NewClient(options)
	defer func() { _ = client.Close() }()
	_, err = client.EnqueueContext(ctx, asynq.NewTask(types.TypeWikiPageRefresh, payload), asynq.Queue(types.QueueWiki),
		asynq.TaskID(id), asynq.MaxRetry(0), asynq.Timeout(60*time.Minute))
	if err != nil {
		return errors.New("enqueue acknowledgement unavailable; inspect admitted SQL plan and exact task ID")
	}
	if err = writePrivate(dir, id+"-receipt.json", admitted); err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(admitted)
}
