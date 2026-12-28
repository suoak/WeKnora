package repository

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Exercise the JSONB projection and compare alias handling to locked admission.
// The mixed-case leaf is a regression oracle for the candidate's SQL projection.
func TestReparseWorkCheckPostgresProjection(t *testing.T) {
	db := reparseCleanupPG(t)
	for _, test := range []struct {
		name, aliasKey, normal string
	}{
		{name: "canonical", normal: "fail_zero"},
		{name: "canonical_alias", aliasKey: "knowledge_id", normal: "review"},
		{name: "mixed_case_alias", aliasKey: "Knowledge_ID", normal: "review"},
	} {
		t.Run(test.name, func(t *testing.T) {
			r, k, ctx := newReparseRaceFixture(t, db)
			k.PendingSubtasksCount = 1
			require.NoError(t, db.Model(&types.Knowledge{}).
				Where("id=? AND tenant_id=?", k.ID, k.TenantID).Update("pending_subtasks_count", 1).Error)

			insert := func(key, dedup string) {
				t.Helper()
				payload, err := json.Marshal(map[string]any{
					key: k.ID, "attempt": 1, "op": "ingest", "body": "synthetic-body-canary",
				})
				require.NoError(t, err)
				require.NoError(t, db.Create(&types.TaskPendingOp{
					TenantID: k.TenantID, TaskType: types.TypeWikiIngest, Scope: types.TaskScopeKnowledgeBase,
					ScopeID: k.KnowledgeBaseID, DedupKey: dedup, Op: "ingest", Payload: payload,
				}).Error)
			}
			insert("knowledge_id", k.ID)
			if test.aliasKey != "" {
				insert(test.aliasKey, "synthetic-alias")
			}

			pendingRows := func() []types.TaskPendingOp {
				t.Helper()
				var rows []types.TaskPendingOp
				require.NoError(t, db.Where("tenant_id=? AND scope_id=?", k.TenantID, k.KnowledgeBaseID).
					Order("id").Find(&rows).Error)
				return rows
			}
			before := pendingRows()
			wantRows := 1
			if test.aliasKey != "" {
				wantRows++
			}
			require.Len(t, before, wantRows)

			var actual *types.ReparseWorkCheck
			trace := &reparseCheckSQL{Interface: logger.Default}
			err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
				var err error
				reader := &knowledgeRepository{db: tx.Session(&gorm.Session{Logger: trace})}
				actual, err = reader.CheckReparseWork(ctx, k)
				return err
			}, &sql.TxOptions{ReadOnly: true})
			require.NoError(t, err)
			require.NotEmpty(t, trace.queries)
			for _, query := range trace.queries {
				require.True(t, strings.HasPrefix(strings.ToUpper(strings.TrimSpace(query)), "SELECT"))
				require.NotContains(t, query, "synthetic-body-canary")
			}
			require.Equal(t, before, pendingRows())
			if test.aliasKey != "" {
				_, err := r.PrepareReparseCleanup(ctx, k, 1, strings.Repeat("a", 64))
				require.ErrorIs(t, err, types.ErrReparseCleanupReview)
				require.Equal(t, before, pendingRows())
				var receipts int64
				require.NoError(t, db.Model(&types.KnowledgeReparseCleanup{}).
					Where("tenant_id=? AND knowledge_id=?", k.TenantID, k.ID).Count(&receipts).Error)
				require.Zero(t, receipts)
			}
			require.Equal(t, &types.ReparseWorkCheck{
				Normal: test.normal, Source: "not_observed", Generation: "quiescent", Settlement: "not_observed",
			}, actual)
		})
	}
}
