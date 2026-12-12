package main

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/database"
	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestWikiSinglePageRefreshCommandPostgresRedis(t *testing.T) {
	addr := os.Getenv("WIKI_CHECKPOINT_REDIS_ADDR")
	if addr == "" || os.Getenv("WIKI_HISTORY_POSTGRES_DSN") == "" {
		t.Skip("requires isolated PostgreSQL and Redis")
	}
	require.True(t, strings.HasPrefix(addr, "127.0.0.1:"))
	u, err := url.Parse(os.Getenv("WIKI_HISTORY_POSTGRES_DSN"))
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1", u.Hostname())
	require.Equal(t, "/physical_call_test", u.Path)
	admin, err := gorm.Open(postgres.Open(u.String()), &gorm.Config{Logger: logger.Discard})
	require.NoError(t, err)
	pool, err := admin.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	name := "wiki_page_operator_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	require.NoError(t, admin.Exec("CREATE DATABASE "+name).Error)
	t.Cleanup(func() { require.NoError(t, admin.Exec("DROP DATABASE "+name+" WITH (FORCE)").Error) })
	u.Path = "/" + name
	root, err := filepath.Abs("../..")
	require.NoError(t, err)
	t.Chdir(root)
	require.NoError(t, database.RunMigrations(u.String()))
	db, err := gorm.Open(postgres.Open(u.String()), &gorm.Config{Logger: logger.Discard})
	require.NoError(t, err)
	conn, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	f := fixture.Seed(t, db)
	f.PreparePublished(t)
	t.Setenv("WIKI_REGEN_POSTGRES_DSN", u.String())
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "true")
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION_KBS", "public-two")
	t.Setenv("KNOWHUB_WIKI_PAGE_RECOVERY", "1")
	t.Setenv("KNOWHUB_WIKI_PHYSICAL_CALLS", "1")
	t.Setenv("REDIS_ADDR", addr)
	t.Setenv("REDIS_DB", "14")
	t.Setenv("REDIS_PASSWORD", "")
	t.Setenv("REDIS_USERNAME", "")
	repo := repository.NewWikiPageRepository(db)
	work, err := repository.BeginWikiMCPGeneration(fixture.Web("A", 1), repo, "public-two")
	require.NoError(t, err)
	page := &types.WikiPage{
		ID: uuid.NewString(), TenantID: 1, KnowledgeBaseID: "public-two", Slug: "concept/operator-refresh",
		Title: "Synthetic subject", Content: "Old unproved synthetic body", PageType: "concept", Status: "published",
		Version: 1, SourceRefs: types.StringArray{"public-two-doc"}, LastEditSource: types.WikiEditSourcePipeline,
	}
	require.NoError(t, repo.Create(work, page))
	require.NoError(t, db.Where("page_id=?", page.ID).Delete(&repository.WikiMCPProvenance{}).Error)
	preview, err := repository.PrepareWikiSinglePageRefresh(context.Background(), db, 1, "public-two",
		"public-two-doc", page.ID, 1, "", false)
	require.NoError(t, err)
	var before types.Knowledge
	require.NoError(t, db.First(&before, "id=?", "public-two-doc").Error)
	options := asynq.RedisClientOpt{Addr: addr, DB: 14}
	inspector := asynq.NewInspector(options)
	t.Cleanup(func() { require.NoError(t, inspector.Close()) })
	id := "wiki-page-refresh-" + preview.Snapshot
	t.Cleanup(func() { require.NoError(t, inspector.DeleteTask(types.QueueWiki, id)) })
	dir := filepath.Join(t.TempDir(), "private-receipts")
	require.NoError(t, runSinglePageRefresh(1, "public-two", "public-two-doc", page.ID,
		1, preview.Snapshot, dir, true))
	info, err := inspector.GetTaskInfo(types.QueueWiki, id)
	require.NoError(t, err)
	require.Equal(t, types.TypeWikiPageRefresh, info.Type)
	require.Zero(t, info.MaxRetry)
	var trigger sourceTrigger
	require.NoError(t, json.Unmarshal(info.Payload, &trigger))
	require.True(t, trigger.PageRefreshOnly)
	require.Equal(t, preview.Snapshot, trigger.RecoveryPlanID)
	require.Equal(t, "public-two-doc", trigger.KnowledgeID)
	var op types.TaskPendingOp
	require.NoError(t, db.Where("scope='knowledge_base' AND scope_id=? AND dedup_key=?",
		"public-two", "public-two-doc").Take(&op).Error)
	var payload struct {
		DerivedRefreshOnly bool `json:"derived_refresh_only"`
	}
	require.NoError(t, json.Unmarshal(op.Payload, &payload))
	require.True(t, payload.DerivedRefreshOnly)
	// A fresh Redis client still observes the original durable trigger.
	restarted := asynq.NewInspector(options)
	again, err := restarted.GetTaskInfo(types.QueueWiki, id)
	require.NoError(t, err)
	require.Equal(t, info.Payload, again.Payload)
	require.NoError(t, restarted.Close())
	require.Error(t, runSinglePageRefresh(1, "public-two", "public-two-doc", page.ID,
		1, preview.Snapshot, t.TempDir(), true), "duplicate apply cannot create another delivery")
	var after types.Knowledge
	require.NoError(t, db.First(&after, "id=?", before.ID).Error)
	require.Equal(t, before, after)
	exerciseSinglePageArchiveResume(t, db, inspector, options, info, page, before)
}
