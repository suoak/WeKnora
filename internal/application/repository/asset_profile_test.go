package repository

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/journal"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestAssetProfileCannotPublishSupersededInputs(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "profiles.db")), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&types.Knowledge{}, &types.KnowledgeBase{}, &journal.Record{}))
	require.NoError(t, db.Exec(`INSERT INTO knowledge_bases(id,tenant_id,name,description)
VALUES('kb',7,'kb','user description')`).Error)
	require.NoError(t, db.Exec(`INSERT INTO knowledges
(id,tenant_id,knowledge_base_id,parse_status,enable_status,metadata,custom_metadata)
VALUES('doc',7,'kb','completed','enabled','{}','{}')`).Error)
	db, err = types.EnableAssetLifecycleGuards(db)
	require.NoError(t, err)
	repo := &knowledgeRepository{db: db}
	kbRepo := &knowledgeBaseRepository{db: db}
	ctx := types.WithLegacyReadScope(context.Background())
	rows, err := repo.ListKnowledgeProfileRows(ctx, 7, "kb")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	profile := &types.KnowledgeBaseProfile{Gist: "derived from doc"}
	require.NoError(t, kbRepo.UpdateKnowledgeBaseGeneratedProfile(ctx, "kb", profile))
	// The model call was in flight when its input entered trash. Simulate the
	// lifecycle transaction clearing the generated text while keeping user text.
	require.NoError(t, db.Create(&journal.Record{
		TenantID: 7, KnowledgeID: "doc", State: assetlifecycle.Trashed, Version: 1,
	}).Error)
	require.NoError(t, db.Exec(`UPDATE knowledge_bases SET generated_profile=NULL WHERE id='kb'`).Error)
	require.ErrorIs(t, kbRepo.UpdateKnowledgeBaseGeneratedProfile(ctx, "kb", profile), types.ErrAssetTaskSuperseded)
	var stored struct {
		GeneratedProfile *string
		Description      string
	}
	require.NoError(t, db.Table("knowledge_bases").Where("id='kb'").Take(&stored).Error)
	require.Nil(t, stored.GeneratedProfile)
	require.Equal(t, "user description", stored.Description)
}
