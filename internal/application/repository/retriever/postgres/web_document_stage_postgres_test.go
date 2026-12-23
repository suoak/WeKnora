package postgres_test

import (
	"context"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type webStageSQLSample struct {
	count    int
	duration time.Duration
}

var webStageTablePattern = regexp.MustCompile(`(?i)\b(?:FROM|JOIN)\s+"?([a-z_]+)`)

func webStageTableCategory(statement *gorm.Statement) string {
	tables := []string{statement.Table}
	for _, match := range webStageTablePattern.FindAllStringSubmatch(statement.SQL.String(), -1) {
		tables = append(tables, strings.ToLower(match[1]))
	}
	for _, table := range tables {
		switch table {
		case "tenants":
			return "tenant"
		case "users":
			return "account"
		case "tenant_members":
			return "membership"
		case "knowledge_bases", "feishu_private_kbs", "tenant_portal_configs":
			return "kb"
		case "kb_shares", "organizations", "organization_tenant_members":
			return "share"
		case "knowledges":
			return "doc"
		case "knowledge_access_policies", "kb_publication_policies", "enterprise_space_policies":
			return "policy"
		case "document_access_epochs":
			return "epoch"
		case "document_subject_grants":
			return "subject"
		case "chunks":
			return "chunk"
		case "embeddings":
			return "embedding"
		}
	}
	return "other"
}

// Each SQL callback operation is counted once per active ancestor stage; totals
// across stages must not be summed. SQL durations include nested hook work and
// Row callbacks measure driver query opening, not subsequent Rows.Scan time.
func withWebStageEvidence(ctx context.Context, t *testing.T, db *gorm.DB) context.Context {
	t.Helper()
	var mu sync.Mutex
	samples := map[string]webStageSQLSample{}
	stages := map[string]webStageSQLSample{}
	budgets := map[string]int{}
	snapshots := map[string]int{}
	ctx = service.WithWebDocumentSearchStages(ctx, func(event service.WebDocumentSearchStageEvent) {
		mu.Lock()
		defer mu.Unlock()
		budgets[event.Stage+"/"+event.Phase+"/"+event.Budget]++
		if event.Phase == "end" {
			value := stages[event.Stage]
			value.count++
			value.duration += event.Duration
			stages[event.Stage] = value
			count := 0
			for key, sample := range samples {
				if strings.HasPrefix(key, event.Stage+"/") {
					count += sample.count
				}
			}
			snapshots[event.Stage] = count // Cumulative stage count at its most recent end boundary.
		}
	})
	ctx = withWebWireEvidence(ctx, t, db, service.WebDocumentSearchStageLabels)
	const callback = "web_stage_sql_evidence"
	const startKey = "web_stage_sql_evidence_start"
	before := func(tx *gorm.DB) { tx.Statement.Settings.Store(startKey, time.Now()) }
	after := func(tx *gorm.DB) {
		started, exists := tx.Statement.Settings.LoadAndDelete(startKey)
		if !exists {
			return
		}
		elapsed := time.Since(started.(time.Time))
		category := webStageTableCategory(tx.Statement)
		labels := service.WebDocumentSearchStageLabels(tx.Statement.Context)
		if len(labels) == 0 {
			labels = []string{"unscoped"}
		}
		mu.Lock()
		defer mu.Unlock()
		for _, stage := range labels {
			key := stage + "/" + category
			value := samples[key]
			value.count++
			value.duration += elapsed
			samples[key] = value
		}
	}
	require.NoError(t, db.Callback().Query().Before("*").Register(callback+"_begin", before))
	require.NoError(t, db.Callback().Row().Before("*").Register(callback+"_begin", before))
	require.NoError(t, db.Callback().Query().After("*").Register(callback+"_end", after))
	require.NoError(t, db.Callback().Row().After("*").Register(callback+"_end", after))
	t.Cleanup(func() {
		for _, suffix := range []string{"_begin", "_end"} {
			_ = db.Callback().Query().Remove(callback + suffix)
			_ = db.Callback().Row().Remove(callback + suffix)
		}
		mu.Lock()
		defer mu.Unlock()
		require.NotEmpty(t, samples, "the real GORM Query/Row callbacks must observe SQL operations")
		keys := make([]string, 0, len(samples))
		for key := range samples {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			value := samples[key]
			t.Logf(
				"synthetic SQL inclusive stage/category=%s callbacks=%d duration=%s",
				key,
				value.count,
				value.duration,
			)
		}
		keys = keys[:0]
		for key := range stages {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			value := stages[key]
			t.Logf("synthetic stage inclusive stage=%s operations=%d duration=%s callbacks_at_end=%d",
				key, value.count, value.duration, snapshots[key])
		}
		keys = keys[:0]
		for key := range budgets {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			t.Logf("synthetic stage budget stage/phase/bucket=%s events=%d", key, budgets[key])
		}
	})
	return ctx
}

func TestWebStageSQLCategoryNeverReturnsDynamicTable(t *testing.T) {
	statement := &gorm.Statement{Table: "secret_identifier"}
	statement.SQL.WriteString("SELECT secret_body FROM arbitrary_secret_table")
	require.Equal(t, "other", webStageTableCategory(statement))
	statement.SQL.Reset()
	statement.SQL.WriteString("SELECT secret_body FROM chunks WHERE id='secret_identifier'")
	require.Equal(t, "chunk", webStageTableCategory(statement))
}

func TestWebStageSQLCountersObserveActualCallbacks(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	ctx := withWebStageEvidence(context.Background(), t, db)
	var result int
	require.NoError(t, db.WithContext(ctx).Raw("SELECT 1").Row().Scan(&result))
	require.Equal(t, 1, result)
	var count int64
	require.NoError(t, db.WithContext(ctx).Table("sqlite_master").Count(&count).Error)
}
