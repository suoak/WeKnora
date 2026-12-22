package service

import (
	"context"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func setupContentTimeServiceDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"),
		&gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	require.NoError(t, db.AutoMigrate(&types.Knowledge{}, &types.Chunk{}))
	require.NoError(t, db.Exec(`CREATE TABLE knowledge_bases(id TEXT PRIMARY KEY, name TEXT NOT NULL,
 tenant_id INTEGER NOT NULL, type TEXT NOT NULL DEFAULT 'document', created_at DATETIME,
 updated_at DATETIME, deleted_at DATETIME)`).Error)
	require.NoError(t, db.Exec(`CREATE TABLE knowledge_content_clocks(entry_id TEXT PRIMARY KEY,
 knowledge_base_id TEXT NOT NULL, digest TEXT NOT NULL, removed BOOLEAN NOT NULL DEFAULT false,
 changed_at DATETIME)`).Error)
	require.NoError(t, db.Exec(`CREATE TABLE task_pending_ops(id INTEGER PRIMARY KEY, scope TEXT,
 scope_id TEXT, op TEXT, tenant_id INTEGER, payload JSON)`).Error)
	return db
}

func insertContentClockKB(t *testing.T, db *gorm.DB, id string, tenant uint64) {
	t.Helper()
	require.NoError(t, db.Exec(`INSERT INTO knowledge_bases(id,name,tenant_id,type) VALUES(?,?,?,'document')`,
		id, id, tenant).Error)
}

func seedContentClockDocument(
	t *testing.T, db *gorm.DB, id, kb string,
	tenant uint64, channel string, created time.Time,
) {
	t.Helper()
	require.NoError(t, db.Create(&types.Knowledge{
		ID: id, TenantID: tenant, KnowledgeBaseID: kb, Type: "file", Channel: channel,
		Title: id, FileName: id + ".md", ParseStatus: types.ParseStatusCompleted, EnableStatus: "enabled",
		CreatedAt: created, UpdatedAt: created.Add(24 * time.Hour),
	}).Error)
	require.NoError(t, db.Create(&types.Chunk{
		ID: id + "-chunk", KnowledgeID: id, KnowledgeBaseID: kb, TenantID: tenant,
		Content: id + " chunk", ChunkType: types.ChunkTypeText, IsEnabled: true, IndexStatus: "ready",
		ContentRevision: 1, ChunkIndex: 0,
	}).Error)
}

func semanticClockCandidate(id, knowledgeID, kbID string, score float64) *types.IndexWithScore {
	return &types.IndexWithScore{ChunkID: id, KnowledgeID: knowledgeID, KnowledgeBaseID: kbID, Score: score}
}

func TestSemanticSearchHydratesAuthorizedDocumentContentClocks(t *testing.T) {
	db := setupContentTimeServiceDB(t)
	created := time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)
	event := time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
	for _, kb := range []struct {
		id     string
		tenant uint64
	}{{"kb", 1}, {"foreign-kb", 2}, {"personal-kb", 1}} {
		insertContentClockKB(t, db, kb.id, kb.tenant)
	}
	seedContentClockDocument(t, db, "event-doc", "kb", 1, "web", created)
	seedContentClockDocument(t, db, "historical-doc", "kb", 1, "web", created)
	seedContentClockDocument(t, db, "shared-doc", "foreign-kb", 2, "web", created)
	seedContentClockDocument(t, db, "personal-staged", "personal-kb", 1, "feishu_personal", created)
	seedContentClockDocument(t, db, "personal-published", "personal-kb", 1, "feishu_personal", created)
	require.NoError(t, db.Exec(`INSERT INTO knowledge_content_clocks
 (entry_id,knowledge_base_id,digest,removed,changed_at) VALUES
 ('knowledge:event-doc','kb','x',false,?),
 ('knowledge:historical-doc','kb','x',false,NULL),
 ('knowledge:shared-doc','foreign-kb','x',false,NULL),
 ('personal:personal-published','personal-kb','x',false,?)`, event, event).Error)
	require.NoError(t, db.Exec(`INSERT INTO task_pending_ops
 (id,scope,scope_id,op,tenant_id,payload) VALUES
 (1,'personal_exact_receipt_v1','personal-staged','staging',1,'{"knowledge_base_id":"personal-kb"}'),
 (2,'personal_exact_receipt_v1','personal-published','published',1,'{"knowledge_base_id":"personal-kb"}')`).Error)

	search := &knowledgeBaseService{
		kgRepo:    repository.NewKnowledgeRepository(db),
		chunkRepo: repository.NewChunkRepository(db),
		kbShareService: &fakeKBShareService{allowedKBs: map[string]bool{
			"foreign-kb": true, "kb": true, "personal-kb": true,
		}},
	}
	ctx := context.Background()
	ctx = types.WithExecutionTenant(ctx, 1)
	ctx = types.WithCaller(ctx, types.Caller{TenantID: 1, UserID: "viewer", Role: types.TenantRoleViewer})
	results, err := search.processSearchResults(ctx, []*types.IndexWithScore{
		semanticClockCandidate("event-doc-chunk", "event-doc", "kb", 0.9),
		semanticClockCandidate("historical-doc-chunk", "historical-doc", "kb", 0.8),
		semanticClockCandidate("shared-doc-chunk", "shared-doc", "foreign-kb", 0.7),
		semanticClockCandidate("personal-staged-chunk", "personal-staged", "personal-kb", 0.6),
		semanticClockCandidate("personal-published-chunk", "personal-published", "personal-kb", 0.5),
	}, 5, true)
	require.NoError(t, err)
	require.Len(t, results, 5)
	byID := make(map[string]*types.SearchResult, len(results))
	for _, result := range results {
		byID[result.KnowledgeID] = result
	}
	require.NotNil(t, byID["event-doc"].ContentUpdatedAt)
	require.True(t, event.Equal(*byID["event-doc"].ContentUpdatedAt))
	require.Equal(t, types.ContentUpdatedAtSourceContentChange, byID["event-doc"].ContentUpdatedAtSource)
	require.NotNil(t, byID["historical-doc"].ContentUpdatedAt)
	require.True(t, created.Equal(*byID["historical-doc"].ContentUpdatedAt))
	require.Equal(t, types.ContentUpdatedAtSourceDocumentAdded, byID["historical-doc"].ContentUpdatedAtSource)
	require.NotNil(t, byID["shared-doc"].ContentUpdatedAt)
	require.Equal(t, types.ContentUpdatedAtSourceDocumentAdded, byID["shared-doc"].ContentUpdatedAtSource)
	require.Nil(t, byID["personal-staged"].ContentUpdatedAt, "unpublished personal row never gets a clock")
	require.NotNil(t, byID["personal-published"].ContentUpdatedAt)
	require.True(t, event.Equal(*byID["personal-published"].ContentUpdatedAt))
}

func TestHistoricalUnrecoverableCreationTimesConveyNoClockAcrossFilenameAndSemantic(t *testing.T) {
	db := setupContentTimeServiceDB(t)
	created := time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)
	insertContentClockKB(t, db, "kb", 1)
	seedContentClockDocument(t, db, "ordinary-known", "kb", 1, "web", created)
	seedContentClockDocument(t, db, "ordinary-null", "kb", 1, "web", created)
	seedContentClockDocument(t, db, "ordinary-zero", "kb", 1, "web", created)
	seedContentClockDocument(t, db, "personal-null", "kb", 1, "feishu_personal", created)
	seedContentClockDocument(t, db, "personal-zero", "kb", 1, "feishu_personal", created)
	require.NoError(t, db.Exec(`UPDATE knowledges SET created_at=NULL
 WHERE id IN ('ordinary-null','personal-null')`).Error)
	require.NoError(t, db.Exec(`UPDATE knowledges SET created_at='0001-01-01 00:00:00+00:00'
 WHERE id IN ('ordinary-zero','personal-zero')`).Error)
	require.NoError(t, db.Exec(`INSERT INTO task_pending_ops
 (id,scope,scope_id,op,tenant_id,payload) VALUES
 (41,'personal_exact_receipt_v1','personal-null','published',1,'{"knowledge_base_id":"kb"}'),
 (42,'personal_exact_receipt_v1','personal-zero','published',1,'{"knowledge_base_id":"kb"}')`).Error)

	rows := []*types.Knowledge{
		{ID: "ordinary-known", KnowledgeBaseID: "kb", TenantID: 1},
		{ID: "ordinary-null", KnowledgeBaseID: "kb", TenantID: 1},
		{ID: "ordinary-zero", KnowledgeBaseID: "kb", TenantID: 1},
		{ID: "personal-null", KnowledgeBaseID: "kb", TenantID: 1},
		{ID: "personal-zero", KnowledgeBaseID: "kb", TenantID: 1},
	}
	knowledge := &knowledgeService{repo: repository.NewKnowledgeRepository(db)}
	filenameRows, err := knowledge.ProjectKnowledgeSearchContentTimes(context.Background(), rows)
	require.NoError(t, err)
	require.Len(t, filenameRows, len(rows))
	filenameByDoc := map[string]*types.KnowledgeSearchResult{}
	for _, row := range filenameRows {
		filenameByDoc[row.ID] = row
	}
	known := filenameByDoc["ordinary-known"]
	require.NotNil(t, known.ContentUpdatedAt)
	require.True(t, created.Equal(*known.ContentUpdatedAt))
	require.Equal(t, types.ContentUpdatedAtSourceDocumentAdded, known.ContentUpdatedAtSource)

	search := &knowledgeBaseService{
		kgRepo:         repository.NewKnowledgeRepository(db),
		chunkRepo:      repository.NewChunkRepository(db),
		kbShareService: &fakeKBShareService{allowedKBs: map[string]bool{"kb": true}},
	}
	ctx := types.WithExecutionTenant(context.Background(), 1)
	ctx = types.WithCaller(ctx, types.Caller{TenantID: 1, UserID: "viewer", Role: types.TenantRoleViewer})
	candidates := make([]*types.IndexWithScore, 0, len(rows))
	for i, id := range []string{
		"ordinary-known", "ordinary-null", "ordinary-zero", "personal-null",
		"personal-zero",
	} {
		candidates = append(candidates, semanticClockCandidate(id+"-chunk", id, "kb", 0.9-float64(i)*0.1))
	}
	semanticRows, err := search.processSearchResults(ctx, candidates, len(candidates), true)
	require.NoError(t, err)
	require.Len(t, semanticRows, len(rows))
	semanticByDoc := map[string]*types.SearchResult{}
	for _, row := range semanticRows {
		semanticByDoc[row.KnowledgeID] = row
	}
	for _, id := range []string{"ordinary-null", "ordinary-zero", "personal-null", "personal-zero"} {
		filename := filenameByDoc[id]
		require.NotNil(t, filename)
		require.Nil(t, filename.ContentUpdatedAt, id+" filename clock absent")
		require.Empty(t, filename.ContentUpdatedAtSource, id+" filename source absent")
		semantic := semanticByDoc[id]
		require.NotNil(t, semantic, id)
		require.Nil(t, semantic.ContentUpdatedAt, id+" semantic clock absent")
		require.Empty(t, semantic.ContentUpdatedAtSource, id+" semantic source absent")
		require.Equal(t, filename.ContentUpdatedAt, semantic.ContentUpdatedAt, id)
		require.Equal(t, filename.ContentUpdatedAtSource, semantic.ContentUpdatedAtSource, id)
	}
	knownSemantic := semanticByDoc["ordinary-known"]
	require.NotNil(t, knownSemantic)
	require.NotNil(t, knownSemantic.ContentUpdatedAt)
	require.True(t, created.Equal(*knownSemantic.ContentUpdatedAt))
	require.Equal(t, known.ContentUpdatedAtSource, knownSemantic.ContentUpdatedAtSource)
}

func TestPublishedPersonalMoveEventAgreesAcrossFilenameAndSemantic(t *testing.T) {
	db := setupContentTimeServiceDB(t)
	created := time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)
	oldPublication := time.Date(2026, 10, 2, 9, 0, 0, 0, time.UTC)
	moveEvent := time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)
	insertContentClockKB(t, db, "kb", 1)
	insertContentClockKB(t, db, "other-kb", 2)
	for _, id := range []string{"personal-moved", "personal-wrong-kb-event", "personal-staged-event"} {
		seedContentClockDocument(t, db, id, "kb", 1, "feishu_personal", created)
	}
	require.NoError(t, db.Exec(`INSERT INTO knowledge_content_clocks
 (entry_id,knowledge_base_id,digest,removed,changed_at) VALUES
 ('personal:personal-moved','kb','x',false,?),
 ('knowledge:personal-moved','kb','x',false,?),
 ('personal:personal-wrong-kb-event','kb','x',false,?),
 ('knowledge:personal-wrong-kb-event','other-kb','x',false,?),
 ('personal:personal-staged-event','kb','x',false,?),
 ('knowledge:personal-staged-event','kb','x',false,?)`,
		oldPublication, moveEvent, oldPublication, moveEvent, moveEvent, moveEvent).Error)
	require.NoError(t, db.Exec(`INSERT INTO task_pending_ops
 (id,scope,scope_id,op,tenant_id,payload) VALUES
 (51,'personal_exact_receipt_v1','personal-moved','published',1,'{"knowledge_base_id":"kb"}'),
 (52,'personal_exact_receipt_v1','personal-wrong-kb-event','published',1,'{"knowledge_base_id":"kb"}'),
 (53,'personal_exact_receipt_v1','personal-staged-event','staging',1,'{"knowledge_base_id":"kb"}')`).Error)

	ids := []string{"personal-moved", "personal-wrong-kb-event", "personal-staged-event"}
	rows := make([]*types.Knowledge, 0, len(ids))
	for _, id := range ids {
		rows = append(rows, &types.Knowledge{ID: id, KnowledgeBaseID: "kb", TenantID: 1})
	}
	knowledge := &knowledgeService{repo: repository.NewKnowledgeRepository(db)}
	filenameRows, err := knowledge.ProjectKnowledgeSearchContentTimes(context.Background(), rows)
	require.NoError(t, err)
	filenameByDoc := map[string]*types.KnowledgeSearchResult{}
	for _, row := range filenameRows {
		filenameByDoc[row.ID] = row
	}
	search := &knowledgeBaseService{
		kgRepo:         repository.NewKnowledgeRepository(db),
		chunkRepo:      repository.NewChunkRepository(db),
		kbShareService: &fakeKBShareService{allowedKBs: map[string]bool{"kb": true}},
	}
	ctx := types.WithExecutionTenant(context.Background(), 1)
	ctx = types.WithCaller(ctx, types.Caller{TenantID: 1, UserID: "viewer", Role: types.TenantRoleViewer})
	candidates := make([]*types.IndexWithScore, 0, len(ids))
	for i, id := range ids {
		candidates = append(candidates, semanticClockCandidate(id+"-chunk", id, "kb", 0.9-float64(i)*0.1))
	}
	semanticRows, err := search.processSearchResults(ctx, candidates, len(candidates), true)
	require.NoError(t, err)
	require.Len(t, semanticRows, len(ids))
	semanticByDoc := map[string]*types.SearchResult{}
	for _, row := range semanticRows {
		semanticByDoc[row.KnowledgeID] = row
	}

	moved := filenameByDoc["personal-moved"]
	require.NotNil(t, moved.ContentUpdatedAt)
	require.True(t, moveEvent.Equal(*moved.ContentUpdatedAt), "later in-KB move event wins over old publication")
	require.Equal(t, types.ContentUpdatedAtSourceContentChange, moved.ContentUpdatedAtSource)
	movedSemantic := semanticByDoc["personal-moved"]
	require.NotNil(t, movedSemantic)
	require.Equal(t, moved.ContentUpdatedAt, movedSemantic.ContentUpdatedAt)
	require.Equal(t, moved.ContentUpdatedAtSource, movedSemantic.ContentUpdatedAtSource)

	wrongKB := filenameByDoc["personal-wrong-kb-event"]
	require.NotNil(t, wrongKB.ContentUpdatedAt)
	require.True(t, oldPublication.Equal(*wrongKB.ContentUpdatedAt), "wrong-KB event excluded")
	wrongSemantic := semanticByDoc["personal-wrong-kb-event"]
	require.NotNil(t, wrongSemantic)
	require.Equal(t, wrongKB.ContentUpdatedAt, wrongSemantic.ContentUpdatedAt)

	staged := filenameByDoc["personal-staged-event"]
	require.NotNil(t, staged)
	require.Nil(t, staged.ContentUpdatedAt, "staging receipt gates even knowledge move events")
	require.Empty(t, staged.ContentUpdatedAtSource)
	stagedSemantic := semanticByDoc["personal-staged-event"]
	require.NotNil(t, stagedSemantic)
	require.Nil(t, stagedSemantic.ContentUpdatedAt)
	require.Empty(t, stagedSemantic.ContentUpdatedAtSource)
}

func TestFilenameAndSemanticSearchExposeAgreeingDocumentClocks(t *testing.T) {
	db := setupContentTimeServiceDB(t)
	created := time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)
	event := time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
	insertContentClockKB(t, db, "kb", 1)
	seedContentClockDocument(t, db, "event-doc", "kb", 1, "web", created)
	seedContentClockDocument(t, db, "historical-doc", "kb", 1, "web", created)
	require.NoError(t, db.Exec(`INSERT INTO knowledge_content_clocks
 (entry_id,knowledge_base_id,digest,removed,changed_at) VALUES
 ('knowledge:event-doc','kb','x',false,?),('knowledge:historical-doc','kb','x',false,NULL)`, event).Error)
	knowledge := &knowledgeService{repo: repository.NewKnowledgeRepository(db)}
	rows := []*types.Knowledge{
		{ID: "event-doc", KnowledgeBaseID: "kb", TenantID: 1},
		{ID: "historical-doc", KnowledgeBaseID: "kb", TenantID: 1},
	}
	filenameRows, err := knowledge.ProjectKnowledgeSearchContentTimes(context.Background(), rows)
	require.NoError(t, err)
	search := &knowledgeBaseService{
		kgRepo:         repository.NewKnowledgeRepository(db),
		chunkRepo:      repository.NewChunkRepository(db),
		kbShareService: &fakeKBShareService{allowedKBs: map[string]bool{"kb": true}},
	}
	ctx := types.WithExecutionTenant(context.Background(), 1)
	ctx = types.WithCaller(ctx, types.Caller{TenantID: 1, UserID: "viewer", Role: types.TenantRoleViewer})
	semanticRows, err := search.processSearchResults(ctx, []*types.IndexWithScore{
		semanticClockCandidate("event-doc-chunk", "event-doc", "kb", 0.9),
		semanticClockCandidate("historical-doc-chunk", "historical-doc", "kb", 0.8),
	}, 2, true)
	require.NoError(t, err)
	require.Len(t, filenameRows, 2)
	require.Len(t, semanticRows, 2)
	semanticByDoc := map[string]*types.SearchResult{}
	for _, row := range semanticRows {
		semanticByDoc[row.KnowledgeID] = row
	}
	for _, row := range filenameRows {
		semantic := semanticByDoc[row.ID]
		require.NotNil(t, semantic)
		require.Equal(t, row.ContentUpdatedAt, semantic.ContentUpdatedAt, row.ID)
		require.Equal(t, row.ContentUpdatedAtSource, semantic.ContentUpdatedAtSource, row.ID)
	}
}

func TestSemanticSearchMetadataOnlyContextNeverHasContentClocks(t *testing.T) {
	db := setupContentTimeServiceDB(t)
	created := time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)
	insertContentClockKB(t, db, "kb", 1)
	seedContentClockDocument(t, db, "event-doc", "kb", 1, "web", created)
	require.NoError(t, db.Exec(`INSERT INTO knowledge_content_clocks
 (entry_id,knowledge_base_id,digest,removed,changed_at)
 VALUES('knowledge:event-doc','kb','x',false,?)`, created.Add(time.Hour)).Error)
	search := &knowledgeBaseService{
		kgRepo: repository.NewKnowledgeRepository(db), chunkRepo: repository.NewChunkRepository(db),
	}
	ctx := types.WithLegacyKBAdminMetadata(context.Background(), "kb")
	ctx = types.WithExecutionTenant(ctx, 1)
	ctx = types.WithCaller(ctx, types.Caller{TenantID: 1, UserID: "viewer", Role: types.TenantRoleViewer})
	results, err := search.processSearchResults(ctx,
		[]*types.IndexWithScore{semanticClockCandidate("event-doc-chunk", "event-doc", "kb", 0.9)}, 1, true)
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.Nil(t, results[0].ContentUpdatedAt)
	require.Empty(t, results[0].ContentUpdatedAtSource)
}

func TestFileNameSearchContentTimeProjectionUsesAuthorizedRowsOnly(t *testing.T) {
	db := setupContentTimeServiceDB(t)
	created := time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)
	insertContentClockKB(t, db, "kb", 1)
	seedContentClockDocument(t, db, "doc", "kb", 1, "web", created)
	require.NoError(t, db.Exec(`INSERT INTO knowledge_content_clocks
 (entry_id,knowledge_base_id,digest,removed,changed_at)
 VALUES('knowledge:doc','kb','x',false,?)`, created.Add(time.Hour)).Error)
	svc := &knowledgeService{repo: repository.NewKnowledgeRepository(db)}
	rows := []*types.Knowledge{{ID: "doc", KnowledgeBaseID: "kb", TenantID: 1}}
	projected, err := svc.ProjectKnowledgeSearchContentTimes(context.Background(), rows)
	require.NoError(t, err)
	require.Len(t, projected, 1)
	require.Equal(t, "doc", projected[0].ID)
	require.NotNil(t, projected[0].ContentUpdatedAt)
	require.Equal(t, types.ContentUpdatedAtSourceContentChange, projected[0].ContentUpdatedAtSource)
}
