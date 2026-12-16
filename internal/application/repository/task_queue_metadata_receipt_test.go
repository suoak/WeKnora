package repository

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestWikiAssetMetadataLedgerNeverDispatchesOrMutatesThroughQueue(t *testing.T) {
	for _, operation := range []string{
		"single_id", "batch_ids", "release", "fail_count", "scope_cleanup",
		"dedup_cleanup", "drain", "enqueue", "peek", "claim", "pending_count", "claimable_count",
	} {
		t.Run(operation, func(t *testing.T) {
			db := setupTaskQueueTestDB(t)
			r := &taskPendingOpsRepository{db: db}
			ctx := context.Background()
			old := time.Now().Add(-48 * time.Hour).UTC()
			receipt := types.TaskPendingOp{
				TenantID: 1, TaskType: "wiki:metadata_attestation",
				Scope: types.WikiAssetMetadataAttestationScope, ScopeID: "kb-1", Op: "attested", DedupKey: "own-hash",
				Payload: json.RawMessage(`{"protocol":"test-body-free","page_id":"own-page"}`), EnqueuedAt: old,
			}
			require.NoError(t, db.Create(&receipt).Error, "fixture seeds an internal ledger, not a queued public op")
			ordinary := makePendingOp("wiki:ingest", "knowledge_base", "kb-1", "ingest", "own-source", []byte(`{}`))
			require.NoError(t, r.Enqueue(ctx, ordinary))
			switch operation {
			case "single_id":
				require.NoError(t, r.DeleteByIDs(ctx, []int64{receipt.ID}))
			case "batch_ids":
				require.NoError(t, r.DeleteByIDs(ctx, []int64{receipt.ID, ordinary.ID}))
			case "release":
				require.NoError(t, r.ReleaseByIDs(ctx, []int64{receipt.ID, ordinary.ID}))
			case "fail_count":
				count, err := r.IncrFailCount(ctx, receipt.ID)
				require.NoError(t, err)
				require.Zero(t, count)
			case "scope_cleanup":
				require.ErrorIs(t, r.DeleteByScope(ctx, receipt.Scope, receipt.ScopeID),
					types.ErrWikiMetadataAttestationReserved)
			case "dedup_cleanup":
				require.ErrorIs(t, r.DeleteByDedupKey(ctx, receipt.TaskType, receipt.Scope,
					receipt.ScopeID, receipt.DedupKey, ""), types.ErrWikiMetadataAttestationReserved)
			case "drain":
				_, err := r.DrainUnclaimedAndRelease(ctx, receipt.TaskType, receipt.Scope, receipt.ScopeID,
					receipt.Op, time.Now())
				require.ErrorIs(t, err, types.ErrWikiMetadataAttestationReserved)
			case "enqueue":
				copy := receipt
				copy.ID = 0
				require.ErrorIs(t, r.Enqueue(ctx, &copy),
					types.ErrWikiMetadataAttestationReserved)
			case "peek":
				rows, err := r.PeekBatch(ctx, receipt.TaskType, receipt.Scope, receipt.ScopeID, 10)
				require.ErrorIs(t, err, types.ErrWikiMetadataAttestationReserved)
				require.Empty(t, rows)
			case "claim":
				rows, err := r.ClaimBatch(ctx, receipt.TaskType, receipt.Scope, receipt.ScopeID, 10, time.Now())
				require.ErrorIs(t, err, types.ErrWikiMetadataAttestationReserved)
				require.Empty(t, rows)
			case "pending_count":
				_, err := r.PendingCount(ctx, receipt.TaskType, receipt.Scope, receipt.ScopeID)
				require.ErrorIs(t, err, types.ErrWikiMetadataAttestationReserved)
			case "claimable_count":
				_, err := r.ClaimableCount(ctx, receipt.TaskType, receipt.Scope, receipt.ScopeID, time.Now())
				require.ErrorIs(t, err, types.ErrWikiMetadataAttestationReserved)
			}
			var retained types.TaskPendingOp
			require.NoError(t, db.First(&retained, receipt.ID).Error)
			require.Equal(t, receipt, retained, "including age, claim, payload and completed state")
			// An ordinary tuple's scope deletion still works; KB/tenant identity
			// does not turn unrelated active tasks into immutable receipts.
			require.NoError(t, r.DeleteByScope(ctx, "knowledge_base", "kb-1"))
			var n int64
			require.NoError(t, db.Model(&types.TaskPendingOp{}).Where("id=?", ordinary.ID).Count(&n).Error)
			require.Zero(t, n)
			require.NoError(t, db.Model(&types.TaskPendingOp{}).Where("id=?", receipt.ID).Count(&n).Error)
			require.EqualValues(t, 1, n)
		})
	}
}
