package repository

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/testutil/syncdb"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func assetExactChunkFixture(t *testing.T) *gorm.DB {
	t.Helper()
	db := syncdb.Open(t, "postgres")
	for _, statement := range []string{
		`CREATE TABLE knowledge_bases(id text PRIMARY KEY,tenant_id bigint,deleted_at timestamptz)`,
		`CREATE TABLE knowledges(id text PRIMARY KEY,tenant_id bigint,knowledge_base_id text,
metadata text,deleted_at timestamptz)`,
		`CREATE TABLE knowledge_asset_lifecycles(tenant_id bigint,knowledge_id text,state text,version bigint)`,
		`CREATE TABLE asset_exact_source_rows(id text PRIMARY KEY)`,
		`INSERT INTO knowledge_bases(id,tenant_id) VALUES('kb',1),('other',2)`,
		`INSERT INTO knowledges VALUES('a',1,'kb','{}',NULL),('foreign',2,'other','{}',NULL)`,
		`INSERT INTO asset_exact_source_rows VALUES('source')`,
	} {
		require.NoError(t, db.Exec(statement).Error)
	}
	require.NoError(t, db.AutoMigrate(&types.Chunk{}))
	for _, chunk := range []*types.Chunk{
		{ID: "existing", TenantID: 1, KnowledgeID: "a", KnowledgeBaseID: "kb", Content: "original", IsEnabled: true},
		{ID: "foreign", TenantID: 2, KnowledgeID: "foreign", KnowledgeBaseID: "other", Content: "foreign"},
	} {
		require.NoError(t, db.Create(chunk).Error)
	}
	guarded, err := types.EnableAssetLifecycleGuards(db)
	require.NoError(t, err)
	return guarded
}

func assetExactChunkAuthority(ctx context.Context, beforeCommit func(*gorm.DB) error) (context.Context, error) {
	return types.WithExactDocumentScope(types.WithExecutionTenant(ctx, 1), types.ExactDocumentScope{
		TenantID: 1, KnowledgeID: "a", KBID: "kb", Read: func(context.Context) error { return nil },
		Commit: func(tx *gorm.DB) error {
			if err := beforeCommit(tx); err != nil {
				return err
			}
			var source struct{ ID string }
			if err := tx.Raw("SELECT id FROM asset_exact_source_rows WHERE id='source' FOR UPDATE").
				Scan(&source).Error; err != nil {
				return err
			}
			if source.ID != "source" {
				return types.ErrExactDocumentScope
			}
			return types.HoldExactDocumentAssetParents(tx, 1, "kb", "a")
		},
	})
}

func TestAssetExactChunkSourceLocksPrecedeLifecycleParents(t *testing.T) {
	for _, method := range []string{"create", "update"} {
		t.Run(method, func(t *testing.T) {
			db := assetExactChunkFixture(t)
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			competing := db.WithContext(ctx).Begin()
			require.NoError(t, competing.Error)
			defer func() { _ = competing.Rollback().Error }()
			require.NoError(t, competing.Exec(`SELECT id FROM asset_exact_source_rows
WHERE id='source' FOR UPDATE`).Error)
			attempted := make(chan struct{})
			var once sync.Once
			var pool gorm.ConnPool
			commits := 0
			ctx, err := assetExactChunkAuthority(ctx, func(tx *gorm.DB) error {
				if pool == nil {
					pool = tx.Statement.ConnPool
				}
				if pool != tx.Statement.ConnPool {
					return errors.New("exact chunk write crossed SQL transactions")
				}
				commits++
				once.Do(func() { close(attempted) })
				return nil
			})
			require.NoError(t, err)
			id := "created"
			if method == "update" {
				id = "existing"
			}
			chunk := &types.Chunk{
				ID: id, TenantID: 1, KnowledgeID: "a", KnowledgeBaseID: "kb",
				Content: "changed", IsEnabled: true,
			}
			done := make(chan error, 1)
			go func() {
				repo := NewChunkRepository(db)
				if method == "create" {
					done <- repo.CreateChunks(ctx, []*types.Chunk{chunk})
				} else {
					done <- repo.UpdateChunk(ctx, chunk)
				}
			}()
			t.Cleanup(func() {
				cancel()
				_ = competing.Rollback().Error
				select {
				case <-done:
				case <-time.After(9 * time.Second):
					t.Error("exact chunk writer did not stop")
				}
			})
			select {
			case <-attempted:
			case err := <-done:
				done <- err
				t.Fatalf("chunk writer never attempted the source commit: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			// A canonical competing source transaction already owns the source
			// row and must be able to finish its parent SHARE locks before release.
			require.NoError(t, competing.Exec("SELECT id FROM knowledge_bases WHERE id='kb' FOR SHARE NOWAIT").Error)
			require.NoError(t, competing.Exec("SELECT id FROM knowledges WHERE id='a' FOR SHARE NOWAIT").Error)
			require.NoError(t, competing.Commit().Error)
			select {
			case err := <-done:
				done <- err
				require.NoError(t, err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			require.GreaterOrEqual(t, commits, 2, "source authority must be checked before and after the write")
			var stored types.Chunk
			require.NoError(t, db.Raw("SELECT * FROM chunks WHERE id=?", id).Scan(&stored).Error)
			require.Equal(t, "changed", stored.Content)
			require.False(t, stored.IsEnabled, "exact writes retain disabled staging visibility")
		})
	}
}

func TestAssetExactChunkRevocationRollsBackAndRejectsOtherOwners(t *testing.T) {
	for _, method := range []string{"create", "update"} {
		for _, phase := range []string{"before", "after", "owner"} {
			t.Run(method+"/"+phase, func(t *testing.T) {
				db := assetExactChunkFixture(t)
				written := false
				markWrite := func(*gorm.DB) { written = true }
				require.NoError(t, db.Callback().Create().After("gorm:create").
					Register("asset_exact_created", markWrite))
				require.NoError(t, db.Callback().Update().After("gorm:update").
					Register("asset_exact_updated", markWrite))
				commits := 0
				ctx, err := assetExactChunkAuthority(context.Background(), func(*gorm.DB) error {
					commits++
					if phase == "before" || (phase == "after" && written) {
						return types.ErrExactDocumentScope
					}
					return nil
				})
				require.NoError(t, err)
				chunk := &types.Chunk{
					ID: "created", TenantID: 1, KnowledgeID: "a", KnowledgeBaseID: "kb",
					Content: "must-rollback", IsEnabled: true,
				}
				if method == "update" {
					chunk.ID = "existing"
				}
				repo := NewChunkRepository(db)
				if method == "create" {
					items := []*types.Chunk{chunk}
					if phase == "owner" {
						items = append(items, &types.Chunk{
							ID: "other", TenantID: 2,
							KnowledgeID: "foreign", KnowledgeBaseID: "other",
						})
					}
					err = repo.CreateChunks(ctx, items)
				} else {
					if phase == "owner" {
						chunk.ID = "foreign" // approved input fields cannot claim another persisted owner.
					}
					err = repo.UpdateChunk(ctx, chunk)
				}
				require.Error(t, err)
				if phase != "owner" {
					require.ErrorIs(t, err, types.ErrExactDocumentScope)
				}
				if phase == "after" {
					require.True(t, written, "revocation must be checked after actual SQL mutation")
					require.GreaterOrEqual(t, commits, 2)
				}
				var rows []struct{ ID, Content string }
				require.NoError(t, db.Raw("SELECT id,content FROM chunks ORDER BY id").Scan(&rows).Error)
				require.Equal(t, []struct{ ID, Content string }{
					{ID: "existing", Content: "original"}, {ID: "foreign", Content: "foreign"},
				}, rows)
			})
		}
	}
}
