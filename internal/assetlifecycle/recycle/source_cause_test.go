package recycle

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/journal"
	"github.com/stretchr/testify/require"
)

func TestAssetSystemSourceRetentionDoesNotUseEmployeeApprovalOrSuppression(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		for cause, expected := range map[assetlifecycle.Cause]assetlifecycle.State{
			assetlifecycle.RevisionReplaced: assetlifecycle.Archived,
			assetlifecycle.SourceDeleted:    assetlifecycle.Trashed,
			assetlifecycle.SourceRevoked:    assetlifecycle.Revoked,
		} {
			t.Run(backend+"/"+string(cause), func(t *testing.T) {
				db, command, _ := fixture(t, backend)
				policy, err := json.Marshal(assetlifecycle.DefaultPolicy())
				require.NoError(t, err)
				require.NoError(t, db.Exec(`INSERT INTO knowledge_asset_policies
(tenant_id,knowledge_base_id,settings,core_protected) VALUES(7,'kb',?,TRUE)`, string(policy)).Error)
				command.Cause, command.ActorID = cause, "source:connector"
				_, err = New(db).Trash(context.Background(), command)
				require.NoError(t, err)
				var lifecycle journal.Record
				require.NoError(t, db.Where("tenant_id=7 AND knowledge_id='doc'").Take(&lifecycle).Error)
				require.Equal(t, expected, lifecycle.State)
				var suppressions, employeeDeletes int64
				require.NoError(t, db.Table("knowledge_sync_suppressions").Count(&suppressions).Error)
				require.Zero(t, suppressions)
				require.NoError(t, db.Model(&journal.Event{}).Where("cause=?", assetlifecycle.UserTrash).
					Count(&employeeDeletes).Error)
				require.Zero(t, employeeDeletes)
			})
		}
	}
}
