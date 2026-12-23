package service

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	fixture "github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestWebDocumentStagesFixedPrivateAndExpiring(t *testing.T) {
	var events []WebDocumentSearchStageEvent
	ctx := WithWebDocumentSearchStages(context.Background(), func(event WebDocumentSearchStageEvent) {
		events = append(events, event)
	})
	_, finish := beginWebSearchStage(ctx, "private query body SQL credentials")
	finish()
	require.Empty(t, events)
	ctx, endSearch := beginWebSearchStage(ctx, "search")
	read, endRead := beginWebSearchStage(ctx, "parsed_read")
	require.Equal(t, []string{"parsed_read", "search"}, WebDocumentSearchStageLabels(read))
	endRead()
	endRead()
	require.Equal(t, []string{"search"}, WebDocumentSearchStageLabels(read))
	endSearch()
	require.Empty(t, WebDocumentSearchStageLabels(read))
	require.Len(t, events, 4)
	for _, event := range events {
		require.True(t, validWebSearchStage(event.Stage))
		require.Contains(t, []string{"begin", "end"}, event.Phase)
		require.Equal(t, "none", event.Budget)
		require.GreaterOrEqual(t, event.Duration.Nanoseconds(), int64(0))
	}
	encoded, err := json.Marshal(events)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "credentials")
	plain, stop := beginWebSearchStage(context.Background(), "search")
	stop()
	require.Empty(t, WebDocumentSearchStageLabels(plain))
}

func TestWebDocumentStagesReachProductionReadsAndFinalClocks(t *testing.T) {
	f, adapters, _ := newWebClockFixture(t)
	ended := map[string]int{}
	ctx := WithWebDocumentSearchStages(fixture.Web("A", 1), func(event WebDocumentSearchStageEvent) {
		if event.Phase == "end" {
			ended[event.Stage]++
		}
	})
	var observedSQL atomic.Int64
	const callback = "web_stage_context_test"
	require.NoError(t, f.DB.Callback().Query().After("gorm:query").Register(callback, func(tx *gorm.DB) {
		if len(WebDocumentSearchStageLabels(tx.Statement.Context)) > 0 {
			observedSQL.Add(1)
		}
	}))
	t.Cleanup(func() { _ = f.DB.Callback().Query().Remove(callback) })
	result, err := webClockService(adapters).Search(ctx, WebDocumentSearchRequest{
		Query: fixture.PublicText, Scope: "all", Limit: 50,
	})
	require.NoError(t, err)
	require.NotEmpty(t, result.Documents)
	require.Positive(t, observedSQL.Load(), "actual repository queries must retain their request-stage context")
	for _, stage := range []string{"search", "resolve", "parsed_read", "final_validation", "clocks", "hit_validation"} {
		require.Positive(t, ended[stage], "missing production stage %s", stage)
	}
}

func TestWebDocumentStagesBoundedAndConcurrentContexts(t *testing.T) {
	var events []WebDocumentSearchStageEvent
	ctx := WithWebDocumentSearchStages(context.Background(), func(event WebDocumentSearchStageEvent) {
		events = append(events, event) // Callback serialization is part of the diagnostic contract.
	})
	var workers sync.WaitGroup
	for _, name := range []string{"rank", "body"} {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for range webSearchStageEventBudget {
				current, stop := beginWebSearchStage(ctx, name)
				for _, label := range WebDocumentSearchStageLabels(current) {
					if label != name {
						t.Errorf("unrelated concurrent stage %q", label)
					}
				}
				stop()
			}
		}()
	}
	workers.Wait()
	require.Len(t, events, webSearchStageEventBudget)
	counts := map[string]int{}
	for _, event := range events {
		counts[event.Stage+":"+event.Phase]++
	}
	require.Equal(t, counts["rank:begin"], counts["rank:end"])
	require.Equal(t, counts["body:begin"], counts["body:end"])
	for _, name := range []string{"", strings.Repeat("search", 100)} {
		require.False(t, validWebSearchStage(name))
	}
}
