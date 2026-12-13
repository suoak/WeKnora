package types

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/journal"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func assetReadFixture(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "asset-reads.db")), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	require.NoError(t, db.AutoMigrate(&Knowledge{}, &Chunk{}, &WikiPage{}, &journal.Record{}))
	require.NoError(t, db.Exec(`CREATE TABLE knowledge_asset_wiki_holds(
tenant_id BIGINT,page_id TEXT,trash_record_id TEXT,knowledge_id TEXT,page_version INTEGER,resolved_at DATETIME)`).Error)
	for _, id := range []string{"live", "trash"} {
		require.NoError(t, db.Exec(`INSERT INTO knowledges
(id,tenant_id,knowledge_base_id,type,title,parse_status,enable_status,metadata,custom_metadata)
VALUES(?,1,'kb','file',?,'completed','enabled','{}','{}')`, id, id).Error)
		require.NoError(t, db.Create(&Chunk{
			ID: id, KnowledgeID: id, TenantID: 1,
			KnowledgeBaseID: "kb", Content: id + " body", SeqID: map[string]int64{"live": 1, "trash": 2}[id],
		}).Error)
	}
	db, err = EnableAssetLifecycleGuards(db)
	require.NoError(t, err)
	return db
}

func TestAssetReadGuardsFilterKnowledgeAndChunksBeforeLimit(t *testing.T) {
	db := assetReadFixture(t)
	require.NoError(t, db.Create(&journal.Record{
		TenantID: 1, KnowledgeID: "trash",
		State: assetlifecycle.Trashed, Version: 1,
	}).Error)
	var knowledge []*Knowledge
	require.NoError(t, db.Order("id DESC").Limit(1).Find(&knowledge).Error)
	require.Len(t, knowledge, 1)
	require.Equal(t, "live", knowledge[0].ID)
	var chunks []*Chunk
	require.NoError(t, db.Order("id DESC").Limit(1).Find(&chunks).Error)
	require.Len(t, chunks, 1)
	require.Equal(t, "live", chunks[0].KnowledgeID)
	var row Chunk
	require.ErrorIs(t, db.Unscoped().First(&row, "id='trash'").Error, gorm.ErrRecordNotFound)
}

func TestAssetFinalOutputGuardRejectsDeletionAfterRead(t *testing.T) {
	db := assetReadFixture(t)
	ctx := WithLegacyReadScope(context.Background())
	var row Knowledge
	require.NoError(t, db.WithContext(ctx).First(&row, "id='live'").Error)
	require.NoError(t, db.Create(&journal.Record{
		TenantID: 1, KnowledgeID: "live",
		State: assetlifecycle.Trashed, Version: 1,
	}).Error)
	err := CheckLegacyReadScope(db.WithContext(ctx))
	require.True(t, errors.Is(err, ErrAssetNotVisible) || errors.Is(err, ErrAssetTaskSuperseded), "%v", err)
}

func TestAssetWikiReadHidesMixedStaleBodyButRetainsOtherPages(t *testing.T) {
	db := assetReadFixture(t)
	for _, page := range []*WikiPage{
		{ID: "mixed", TenantID: 1, KnowledgeBaseID: "kb", Slug: "mixed", SourceRefs: StringArray{"live", "trash"}},
		{ID: "valid", TenantID: 1, KnowledgeBaseID: "kb", Slug: "valid", SourceRefs: StringArray{"live"}},
	} {
		require.NoError(t, db.Create(page).Error)
	}
	require.NoError(t, db.Create(&journal.Record{
		TenantID: 1, KnowledgeID: "trash",
		State: assetlifecycle.Trashed, Version: 1,
	}).Error)
	var pages []*WikiPage
	require.NoError(t, db.Find(&pages).Error)
	require.Len(t, pages, 1)
	require.Equal(t, "valid", pages[0].ID)
	var retained int64
	require.NoError(t, db.Raw("SELECT count(*) FROM wiki_pages").Scan(&retained).Error)
	require.EqualValues(t, 2, retained)
}

func TestAssetOldTaskCannotWriteAfterRestore(t *testing.T) {
	db := assetReadFixture(t)
	old := WithAssetTaskFence(context.Background(), "live", 0)
	require.NoError(t, db.Create(&journal.Record{
		TenantID: 1, KnowledgeID: "live",
		State: assetlifecycle.Active, Version: 3,
	}).Error)
	err := db.WithContext(old).Model(&Chunk{}).Where("id='live'").Update("content", "stale worker").Error
	require.ErrorIs(t, err, ErrAssetTaskSuperseded)
	current := WithAssetTaskFence(context.Background(), "live", 3)
	require.NoError(t, db.WithContext(current).Model(&Chunk{}).
		Where("id='live'").Update("content", "current worker").Error)
	payload := &QuestionGenerationPayload{KnowledgeID: "live"}
	StampAssetTask(current, payload)
	require.EqualValues(t, 3, payload.LifecycleVersion)
	var saved Chunk
	require.NoError(t, db.First(&saved, "id='live'").Error)
	require.Equal(t, "current worker", saved.Content)
}
