package repository

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type reparseCheckSQL struct {
	logger.Interface
	queries []string
}

func (l *reparseCheckSQL) Trace(_ context.Context, _ time.Time, query func() (string, int64), _ error) {
	sql, _ := query()
	l.queries = append(l.queries, sql)
}

func TestReparseWorkCheckReadOnlyRepository(t *testing.T) {
	for _, mode := range []string{
		"clear", "fail", "source", "active", "uncertain", "missing_receipts",
		"truncated", "unauthorized", "wrong_tenant", "managed",
		"mixed_case_alias", "duplicate_key", "mixed_attempt", "mixed_op", "foreign", "prior_kb",
	} {
		t.Run(mode, func(t *testing.T) {
			_, db := setupSpanTestRepo(t)
			pool, err := db.DB()
			require.NoError(t, err)
			t.Cleanup(func() { _ = pool.Close() })
			require.NoError(t, db.AutoMigrate(
				&types.KnowledgeBase{}, &types.Knowledge{}, &types.TaskPendingOp{}, &types.KnowledgeReparseCleanup{},
			))
			kb := types.KnowledgeBase{ID: "synthetic-kb", TenantID: 7}
			require.NoError(t, db.Create(&kb).Error)
			k := types.Knowledge{
				ID: "synthetic-doc", TenantID: 7, KnowledgeBaseID: kb.ID, Type: "file", Channel: "web",
				PendingSubtasksCount: 1, Metadata: types.JSON(`{"content":"private-body-canary"}`),
			}
			require.NoError(t, db.Create(&k).Error)
			span := types.KnowledgeProcessingSpan{
				KnowledgeID: k.ID, Attempt: 1, SpanID: "private-root",
				Kind: types.SpanKindRoot, Status: types.SpanStatusDone,
			}
			if mode == "active" {
				span.Status = types.SpanStatusRunning
			}
			require.NoError(t, db.Create(&span).Error)
			op := types.TaskPendingOp{
				TenantID: 7, TaskType: types.TypeWikiIngest, Scope: types.TaskScopeKnowledgeBase,
				ScopeID: kb.ID, DedupKey: k.ID, Op: "ingest",
				Payload: json.RawMessage(
					`{"knowledge_id":"synthetic-doc","attempt":1,"op":"ingest","body":"private-task-canary"}`,
				),
			}
			if mode == "fail" {
				op.FailCount = 1
			}
			require.NoError(t, db.Create(&op).Error)
			aliases := map[string]string{
				"mixed_case_alias": `{"Knowledge_ID":"synthetic-doc","attempt":1,"op":"ingest"}`,
				"duplicate_key":    `{"knowledge_id":"other","knowledge_id":"synthetic-doc"}`,
				"mixed_attempt":    `{"knowledge_id":"other","AttEmpt":1}`,
				"mixed_op":         `{"knowledge_id":"other","Op":"ingest"}`,
				"foreign":          `{"knowledge_id":"other","attempt":1,"op":"ingest"}`,
			}
			if payload, ok := aliases[mode]; ok {
				other := op
				other.ID, other.DedupKey, other.Payload = 0, "other", json.RawMessage(payload)
				require.NoError(t, db.Create(&other).Error)
			}
			if mode == "source" {
				require.NoError(t, db.Create(&types.TaskPendingOp{
					TenantID: 7, TaskType: "wiki:state", Scope: wikiStateScope, ScopeID: kb.ID,
					DedupKey: kb.ID, Op: "blocked",
					Payload: json.RawMessage(`{"reason":"source_verification_required","review_id":"private-review"}`),
				}).Error)
			}
			if mode == "uncertain" || mode == "prior_kb" {
				receipt := types.KnowledgeReparseCleanup{
					ID: "private-cleanup", TenantID: 7, KnowledgeID: k.ID, KnowledgeBaseID: kb.ID,
					Attempt: 1, State: "external_started", DispatchState: "not_ready", ExecutionState: "unclaimed",
					OriginalKnowledge: types.JSON(`{"body":"private-frozen-canary"}`),
					OriginalOps:       types.JSON(`[]`),
				}
				if mode == "prior_kb" {
					receipt.KnowledgeBaseID = "other-kb"
				}
				require.NoError(t, db.Create(&receipt).Error)
			}
			if mode == "missing_receipts" {
				require.NoError(t, db.Migrator().DropTable(&types.KnowledgeReparseCleanup{}))
			}
			if mode == "truncated" {
				for i := 2; i <= 257; i++ {
					require.NoError(t, db.Create(&types.KnowledgeProcessingSpan{
						KnowledgeID: k.ID, Attempt: i, SpanID: "synthetic",
						Kind: types.SpanKindRoot, Status: types.SpanStatusDone,
					}).Error)
				}
			}
			if mode == "managed" {
				require.NoError(t, db.Model(&types.Knowledge{}).Where("id=?", k.ID).Updates(map[string]any{
					"channel":  "feishu",
					"metadata": types.JSON(`{"datasource_id":"private-source","external_id":"private-external"}`),
				}).Error)
			}
			ctx := types.WithCaller(context.Background(), types.Caller{
				TenantID: 7, UserID: "synthetic-actor", Role: types.TenantRoleContributor,
			})
			grant, err := access.ResolveKB(ctx, access.KBRequest{Caller: types.CallerFromContext(ctx)},
				&kb, types.OrgRoleEditor, nil, nil)
			require.NoError(t, err)
			ctx = grant.Context(ctx)
			if mode == "unauthorized" {
				ctx = context.Background()
			}
			if mode == "wrong_tenant" {
				k.TenantID = 8
			}
			trace := &reparseCheckSQL{Interface: logger.Default}
			db = db.Session(&gorm.Session{Logger: trace})
			r := &knowledgeRepository{db: db}
			out, err := r.CheckReparseWork(ctx, &k)
			if mode == "unauthorized" || mode == "wrong_tenant" || mode == "managed" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				switch mode {
				case "mixed_case_alias", "duplicate_key", "mixed_attempt", "mixed_op":
					require.Equal(t, "review", out.Normal)
				case "clear", "foreign":
					require.Equal(t, &types.ReparseWorkCheck{
						Normal: "fail_zero", Source: "not_observed",
						Generation: "quiescent", Settlement: "not_observed",
					}, out)
				case "fail":
					require.Equal(t, "fail_nonzero", out.Normal)
				case "source":
					require.Equal(t, "blocked", out.Source)
				case "active":
					require.Equal(t, "active", out.Generation)
				case "uncertain":
					require.Equal(t, "uncertain", out.Settlement)
				case "missing_receipts", "prior_kb":
					require.Equal(t, "unknown", out.Settlement)
				case "truncated":
					require.Equal(t, "unknown", out.Generation)
					require.Equal(t, "unknown", out.Normal)
				}
			}
			require.NotEmpty(t, trace.queries)
			for _, sql := range trace.queries {
				require.True(t, strings.HasPrefix(strings.ToUpper(strings.TrimSpace(sql)), "SELECT"), sql)
				for _, forbidden := range []string{
					"SELECT *", "original_knowledge", "original_ops", "task_payload",
					"private-body-canary", "private-task-canary", "private-frozen-canary",
				} {
					require.NotContains(t, sql, forbidden)
				}
			}
			raw, err := json.Marshal(out)
			require.NoError(t, err)
			for _, forbidden := range []string{"private", "synthetic", "tenant", "attempt", "owner", "task_id"} {
				require.NotContains(t, string(raw), forbidden)
			}
			// The original row, pending budget and generation survive every check.
			var saved types.TaskPendingOp
			require.NoError(t, db.First(&saved, "id=?", op.ID).Error)
			require.Equal(t, op.FailCount, saved.FailCount)
			require.Equal(t, op.Payload, saved.Payload)
			var pending int
			require.NoError(t, db.Table("knowledges").Select("pending_subtasks_count").
				Where("id=?", k.ID).Scan(&pending).Error)
			require.Equal(t, 1, pending)
			var savedSpan types.KnowledgeProcessingSpan
			require.NoError(t, db.First(&savedSpan, "id=?", span.ID).Error)
			require.Equal(t, span.Status, savedSpan.Status)
			require.Equal(t, span.Attempt, savedSpan.Attempt)
		})
	}
}

func TestReparseWorkCheckGenerationUsesAdmissionPredicate(t *testing.T) {
	for _, test := range []struct{ status, want string }{
		{"done", "quiescent"},
		{"skipped", "quiescent"},
		{"running", "active"},
		{"pending", "active"},
		{"failed", "quiescent"},
		{"cancelled", "quiescent"},
		{"", "review"},
		{"private-unknown", "review"},
	} {
		t.Run(test.status, func(t *testing.T) {
			rows := []types.KnowledgeProcessingSpan{{Attempt: 1, Kind: types.SpanKindRoot, Status: test.status}}
			require.Equal(t, test.want, reparseObservedGeneration(rows))
			require.Equal(t, test.want == "quiescent", reparseGenerationRows(rows, 1) == nil)
		})
	}
	require.Equal(t, "unknown", reparseObservedGeneration(nil))
	require.Equal(t, "review", reparseObservedGeneration([]types.KnowledgeProcessingSpan{
		{Attempt: 1, Kind: types.SpanKindStage, Status: "done"},
	}))
	require.Equal(t, "review", reparseObservedGeneration([]types.KnowledgeProcessingSpan{
		{Attempt: 1, Kind: types.SpanKindRoot, Status: "done"},
		{Attempt: 1, Kind: types.SpanKindRoot, Status: "done"},
	}))
}

func TestReparseWorkCheckOriginalsUseAdmissionPredicate(t *testing.T) {
	k := &types.Knowledge{ID: "doc", TenantID: 7, PendingSubtasksCount: 1}
	require.Equal(t, "review", reparseObservedOriginals(k, 1, nil))
	empty := *k
	empty.PendingSubtasksCount = 0
	require.Equal(t, "not_observed", reparseObservedOriginals(&empty, 1, nil))
	require.Equal(t, "unknown", reparseObservedOriginals(&empty, 0, nil))
	base := types.TaskPendingOp{
		TenantID: 7, TaskType: types.TypeWikiIngest, Scope: "knowledge_base",
		DedupKey: "doc", Op: "ingest",
		Payload: json.RawMessage(`{"knowledge_id":"doc","attempt":1,"op":"ingest"}`),
	}
	for _, mode := range []string{
		"zero", "fail", "claimed", "wrong_attempt", "wrong_tenant",
		"unknown_sidecar", "bad_payload", "duplicate", "pending_mismatch",
	} {
		t.Run(mode, func(t *testing.T) {
			row, expected := base, "review"
			copyK := *k
			switch mode {
			case "zero":
				expected = "fail_zero"
			case "fail":
				row.FailCount, expected = 1, "fail_nonzero"
			case "claimed":
				now := time.Now()
				row.ClaimedAt = &now
			case "wrong_attempt":
				row.Payload = json.RawMessage(`{"knowledge_id":"doc","attempt":2,"op":"ingest"}`)
			case "wrong_tenant":
				row.TenantID = 8
			case "unknown_sidecar":
				copyK.PendingSubtasksCount = 0
				row.TaskType = "wiki:state"
				row.DedupKey, row.Payload = "private-sidecar", json.RawMessage(`{}`)
			case "bad_payload":
				row.Payload = json.RawMessage(`{"knowledge_id":"doc","attempt":"1","op":"ingest"}`)
			case "pending_mismatch":
				copyK.PendingSubtasksCount = 2
			}
			rows := []types.TaskPendingOp{row}
			if mode == "duplicate" {
				rows = append(rows, row)
			}
			require.Equal(t, expected, reparseObservedOriginals(&copyK, 1, rows))
		})
	}
}

func TestReparseWorkCheckSettlementNeverInfersSuccess(t *testing.T) {
	for _, test := range []struct{ state, dispatch, execution, want string }{
		{"prepared", "not_ready", "unclaimed", "retained"},
		{"accounted", "queued", "unclaimed", "retained"},
		{"accounted", "received", "parent_done", "retained"},
		{"external_started", "not_ready", "unclaimed", "uncertain"},
		{"review", "not_ready", "unclaimed", "uncertain"},
		{"accounted", "sending", "unclaimed", "uncertain"},
		{"accounted", "unknown", "unclaimed", "uncertain"},
		{"accounted", "received", "review", "uncertain"},
		{"private-state", "ready", "unclaimed", "unknown"},
		{"accounted", "private-state", "unclaimed", "unknown"},
		{"accounted", "received", "private-state", "unknown"},
	} {
		require.Equal(t, test.want, reparseObservedSettlement(test.state, test.dispatch, test.execution))
	}
}
