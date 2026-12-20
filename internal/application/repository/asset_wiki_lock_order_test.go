package repository

import (
	"context"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/testutil/syncdb"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestAssetWikiRepairConnectorLockOrderPostgres(t *testing.T) {
	for _, blockedTable := range []string{"data_sources", "feishu_legacy_resources"} {
		t.Run(blockedTable, func(t *testing.T) {
			db := syncdb.Open(t, "postgres")
			syncdb.LiveParent(t, db, 7, "kb")
			require.NoError(t, db.Exec(`CREATE TABLE feishu_legacy_resources
(id text PRIMARY KEY,tenant_id bigint,knowledge_base_id text)`).Error)
			require.NoError(t, db.Exec(`CREATE TABLE document_access_epochs
(knowledge_id text PRIMARY KEY,generation bigint,incarnation text)`).Error)
			require.NoError(t, db.Create(&types.DataSource{
				ID: "source", TenantID: 7, KnowledgeBaseID: "kb", Name: "Synthetic source", Type: "gitlab",
			}).Error)
			require.NoError(t, db.Exec("INSERT INTO feishu_legacy_resources VALUES('resource',7,'kb')").Error)
			require.NoError(t, db.Exec("INSERT INTO document_access_epochs VALUES('doc',1,'epoch')").Error)
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			ctx = context.WithValue(ctx, wikiGenerationProofKey{}, &wikiGenerationProof{
				Tenant: 7, KB: "kb", Sources: map[string]string{"doc": "current"},
				Replacement: &wikiPreservingGeneration{assetRepairs: map[string]string{"held": "snapshot"}},
			})
			owner, worker := db.WithContext(ctx).Begin(), db.WithContext(ctx).Begin()
			require.NoError(t, owner.Error)
			require.NoError(t, worker.Error)
			defer owner.Rollback()
			defer worker.Rollback()
			if blockedTable == "data_sources" {
				_, err := lockSyncDataSource(owner, "source", 7)
				require.NoError(t, err) // Real connector publication's first lock.
			} else {
				require.NoError(t, owner.Exec(
					"SELECT id FROM feishu_legacy_resources WHERE id='resource' FOR UPDATE",
				).Error)
			}
			var ownerPID, workerPID int
			require.NoError(t, owner.Raw("SELECT pg_backend_pid()").Scan(&ownerPID).Error)
			require.NoError(t, worker.Raw("SELECT pg_backend_pid()").Scan(&workerPID).Error)
			done := make(chan error, 1)
			go func() { done <- lockAssetWikiRepair(ctx, worker) }()
			t.Cleanup(func() {
				cancel()
				_ = owner.Rollback().Error
				select {
				case <-done:
				case <-time.After(9 * time.Second):
					t.Error("repair did not leave its connector lock wait")
				}
			})
			require.Eventually(t, func() bool {
				var blocked bool
				err := db.WithContext(ctx).Raw(
					"SELECT ? = ANY(pg_blocking_pids(?))", ownerPID, workerPID,
				).Scan(&blocked).Error
				return err == nil && blocked
			}, 5*time.Second, 10*time.Millisecond, "verify the real connector-row wait")
			// A source owner must acquire its KB while repair waits for source
			// authority. The old KB-first repair order fails NOWAIT here.
			require.NoError(t, owner.Exec("SELECT id FROM knowledge_bases WHERE id='kb' FOR UPDATE NOWAIT").Error)
			require.NoError(t, owner.Commit().Error)
			select {
			case err := <-done:
				require.NoError(t, err)
				done <- nil // Leave cleanup one terminal result to join.
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		})
	}
}
