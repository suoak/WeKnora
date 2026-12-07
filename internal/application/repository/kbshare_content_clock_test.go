package repository

import (
	"context"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type sharedContentClockFixture struct {
	ID              string `gorm:"primaryKey"`
	KnowledgeBaseID string
	KnowledgeBase   *types.KnowledgeBase `gorm:"foreignKey:KnowledgeBaseID"`
}

func TestSharedKBContentClockPreloadPreservesScopeAndProvenance(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	require.NoError(t, db.AutoMigrate(&types.KnowledgeBase{}, &sharedContentClockFixture{}))
	require.NoError(t, db.Exec(`CREATE TABLE knowledges(id TEXT PRIMARY KEY,
		knowledge_base_id TEXT, tenant_id INTEGER, channel TEXT, created_at DATETIME, deleted_at DATETIME)`).Error)
	require.NoError(t, db.Exec(`CREATE TABLE knowledge_base_content_clocks(
		knowledge_base_id TEXT PRIMARY KEY,changed_at DATETIME NOT NULL)`).Error)
	for _, id := range []string{"known", "historical", "empty", "outside"} {
		require.NoError(t, db.Create(&types.KnowledgeBase{ID: id, TenantID: 1, Name: id}).Error)
		if id != "outside" {
			require.NoError(t, db.Create(&sharedContentClockFixture{ID: id, KnowledgeBaseID: id}).Error)
		}
	}
	added := time.Date(2026, 10, 22, 10, 5, 0, 0, time.UTC)
	changed := added.Add(time.Hour)
	require.NoError(t, db.Exec("INSERT INTO knowledge_base_content_clocks VALUES(?,?)", "known", changed).Error)
	require.NoError(t, db.Exec("INSERT INTO knowledge_base_content_clocks VALUES(?,?)", "outside", changed).Error)
	require.NoError(t, db.Exec("INSERT INTO knowledges VALUES(?,?,?,?,?,NULL)",
		"document", "historical", 1, "web", added).Error)
	require.NoError(t, db.Exec("INSERT INTO knowledges VALUES(?,?,?,?,?,NULL)",
		"staged", "historical", 1, "feishu_personal", changed).Error)

	repo := NewKBShareRepository(db).(*kbShareRepository)
	var rows []sharedContentClockFixture
	require.NoError(t, db.WithContext(context.Background()).
		Preload("KnowledgeBase", repo.preloadKnowledgeBase).Order("id").Find(&rows).Error)
	require.Len(t, rows, 3)
	for _, row := range rows {
		require.NotNil(t, row.KnowledgeBase)
		require.Equal(t, row.KnowledgeBaseID, row.KnowledgeBase.ID)
		switch row.ID {
		case "known":
			require.NotNil(t, row.KnowledgeBase.ContentUpdatedAt)
			require.True(t, changed.Equal(*row.KnowledgeBase.ContentUpdatedAt))
			require.Equal(t, "content_change", row.KnowledgeBase.ContentUpdatedAtSource)
		case "historical":
			require.NotNil(t, row.KnowledgeBase.ContentUpdatedAt)
			require.True(t, added.Equal(*row.KnowledgeBase.ContentUpdatedAt))
			require.Equal(t, "document_added", row.KnowledgeBase.ContentUpdatedAtSource)
		case "empty":
			require.Nil(t, row.KnowledgeBase.ContentUpdatedAt)
		}
	}
	var metadata sharedContentClockFixture
	ctx := types.WithLegacyKBAdminMetadata(context.Background(), "known")
	require.NoError(t, db.WithContext(ctx).Preload("KnowledgeBase", repo.preloadKnowledgeBase).
		Where("id=?", "known").First(&metadata).Error)
	require.Nil(t, metadata.KnowledgeBase.ContentUpdatedAt)
	require.Empty(t, metadata.KnowledgeBase.ContentUpdatedAtSource)
}
