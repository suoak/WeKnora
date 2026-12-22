package repository

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func setupDocumentClockDB(t *testing.T, clocks bool) *gorm.DB {
	t.Helper()
	db := openShareClockSQLite(t, "document-clock-"+t.Name())
	// A separate connection opens the same shared-cache file to verify every
	// option table exists before the repository's construction-time detection.
	require.NoError(t, db.Exec(`CREATE TABLE knowledge_bases(id TEXT PRIMARY KEY, name TEXT DEFAULT 'kb',
 tenant_id INTEGER NOT NULL, type TEXT DEFAULT 'document', created_at DATETIME,
 updated_at DATETIME, deleted_at DATETIME)`).Error)
	require.NoError(t, db.Exec(`CREATE TABLE knowledges(id TEXT PRIMARY KEY, tenant_id INTEGER NOT NULL,
 knowledge_base_id TEXT NOT NULL, channel TEXT DEFAULT 'web', created_at DATETIME,
 updated_at DATETIME, parse_status TEXT DEFAULT 'completed', deleted_at DATETIME)`).Error)
	if clocks {
		require.NoError(t, db.Exec(`CREATE TABLE knowledge_base_content_clocks(knowledge_base_id TEXT PRIMARY KEY,
 changed_at DATETIME NOT NULL)`).Error)
		require.NoError(t, db.Exec(`CREATE TABLE knowledge_content_clocks(entry_id TEXT PRIMARY KEY,
 knowledge_base_id TEXT NOT NULL, digest TEXT NOT NULL, removed BOOLEAN NOT NULL DEFAULT false,
 changed_at DATETIME)`).Error)
		require.NoError(t, db.Exec(`CREATE TABLE task_pending_ops(id INTEGER PRIMARY KEY, scope TEXT,
 scope_id TEXT, op TEXT, tenant_id INTEGER, payload JSON)`).Error)
	}
	// Mirror connection pool startup on a second idle connection so SQLite's
	// shared-cache DDL visibility matches fresh repository construction.
	require.NoError(t, db.Exec("SELECT 1").Error)
	return db
}

func insertClockKB(t *testing.T, db *gorm.DB, id string, tenant uint64, deleted bool) {
	t.Helper()
	q := `INSERT INTO knowledge_bases(id,tenant_id,deleted_at) VALUES(?,?,?)`
	var del any
	if deleted {
		del = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	require.NoError(t, db.Exec(q, id, tenant, del).Error)
}

func insertClockKnowledge(t *testing.T, db *gorm.DB, id, kb string, tenant uint64, channel string,
	created time.Time, deleted bool) {
	t.Helper()
	var del any
	if deleted {
		del = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	require.NoError(t, db.Exec(`INSERT INTO knowledges(id,tenant_id,knowledge_base_id,channel,created_at,deleted_at)
VALUES(?,?,?,?,?,?)`, id, tenant, kb, channel, created, del).Error)
}

func TestContentTimesForDocumentsBatchesAuthorizedOwnerBindings(t *testing.T) {
	db := setupDocumentClockDB(t, true)
	ctx := context.Background()
	created := time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)
	event := time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
	removedEvent := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	insertClockKB(t, db, "kb", 1, false)
	insertClockKB(t, db, "foreign-kb", 2, false)
	insertClockKB(t, db, "deleted-kb", 1, true)
	insertClockKB(t, db, "personal-kb", 1, false)

	// Ordinary, historical, deleted and foreign rows.
	insertClockKnowledge(t, db, "event", "kb", 1, "web", created, false)
	insertClockKnowledge(t, db, "historical", "kb", 1, "web", created, false)
	insertClockKnowledge(t, db, "removed-clock", "kb", 1, "web", created, false)
	insertClockKnowledge(t, db, "deleted-doc", "kb", 1, "web", created, true)
	insertClockKnowledge(t, db, "foreign-doc", "foreign-kb", 2, "web", created, false)
	insertClockKnowledge(t, db, "wrong-bind", "other-kb", 2, "web", created, false)
	insertClockKnowledge(t, db, "kb-deleted-doc", "deleted-kb", 1, "web", created, false)
	// Personal staging, published event, published fallback, removed publication.
	insertClockKnowledge(t, db, "personal-staged", "personal-kb", 1, "feishu_personal", created, false)
	insertClockKnowledge(t, db, "personal-event", "personal-kb", 1, "feishu_personal", created, false)
	insertClockKnowledge(t, db, "personal-fallback", "personal-kb", 1, "feishu_personal", created, false)
	insertClockKnowledge(t, db, "personal-removed", "personal-kb", 1, "feishu_personal", created, false)

	require.NoError(t, db.Exec(`INSERT INTO knowledge_content_clocks
 (entry_id,knowledge_base_id,digest,removed,changed_at) VALUES
 ('knowledge:event','kb','x',false,?),
 ('knowledge:historical','kb','x',false,NULL),
 ('knowledge:removed-clock','kb','x',true,?),
 ('knowledge:foreign-doc','foreign-kb','x',false,?),
 ('knowledge:wrong-bind','foreign-kb','x',false,?),
 ('personal:personal-staged','personal-kb','x',false,?),
 ('personal:personal-event','personal-kb','x',false,?),
 ('personal:personal-fallback','personal-kb','x',false,NULL),
 ('personal:personal-removed','personal-kb','x',true,?)`,
		event, removedEvent, event, event, event, event, removedEvent).Error)
	require.NoError(t, db.Exec(`INSERT INTO task_pending_ops
 (id,scope,scope_id,op,tenant_id,payload) VALUES
 (1,'personal_exact_receipt_v1','personal-staged','staging',1,'{"knowledge_base_id":"personal-kb"}'),
 (2,'personal_exact_receipt_v1','personal-event','published',1,'{"knowledge_base_id":"personal-kb"}'),
 (3,'personal_exact_receipt_v1','personal-fallback','published',1,'{"knowledge_base_id":"personal-kb"}'),
 (4,'personal_exact_receipt_v1','personal-removed','published',1,'{"knowledge_base_id":"personal-kb"}'),
 (5,'personal_exact_receipt_v1','personal-staged','staging',1,'{"knowledge_base_id":"personal-kb"}')`).Error)

	counter := &countingSQL{Interface: logger.Default.LogMode(logger.Silent)}
	counted := db.Session(&gorm.Session{Logger: counter})
	repo := NewKnowledgeRepository(counted)
	reader, ok := repo.(ContentTimeRepository)
	require.True(t, ok, "knowledge repository exposes narrow optional clock reader")

	keys := []types.DocumentContentClockKey{
		{KnowledgeID: "event", KnowledgeBaseID: "kb", TenantID: 1},
		{KnowledgeID: "historical", KnowledgeBaseID: "kb", TenantID: 1},
		{KnowledgeID: "removed-clock", KnowledgeBaseID: "kb", TenantID: 1},
		{KnowledgeID: "deleted-doc", KnowledgeBaseID: "kb", TenantID: 1},
		{KnowledgeID: "foreign-doc", KnowledgeBaseID: "foreign-kb", TenantID: 2},
		// Caller supplies a key whose owner binding does not match its KB row.
		{KnowledgeID: "wrong-bind", KnowledgeBaseID: "kb", TenantID: 1},
		{KnowledgeID: "kb-deleted-doc", KnowledgeBaseID: "deleted-kb", TenantID: 1},
		{KnowledgeID: "personal-staged", KnowledgeBaseID: "personal-kb", TenantID: 1},
		{KnowledgeID: "personal-event", KnowledgeBaseID: "personal-kb", TenantID: 1},
		{KnowledgeID: "personal-fallback", KnowledgeBaseID: "personal-kb", TenantID: 1},
		{KnowledgeID: "personal-removed", KnowledgeBaseID: "personal-kb", TenantID: 1},
		{KnowledgeID: "event", KnowledgeBaseID: "kb", TenantID: 1},
	}
	counter.count = 0
	clocks, err := reader.ContentTimesForDocuments(ctx, keys)
	require.NoError(t, err)
	require.Equal(t, int64(1), counter.count, "one bounded query for all keys")

	eventClock := clocks[types.DocumentContentClockKey{KnowledgeID: "event", KnowledgeBaseID: "kb", TenantID: 1}]
	require.NotNil(t, eventClock.ContentUpdatedAt)
	require.True(t, event.Equal(*eventClock.ContentUpdatedAt), "known event wins over created_at")
	require.Equal(t, types.ContentUpdatedAtSourceContentChange, eventClock.ContentUpdatedAtSource)

	hist := clocks[types.DocumentContentClockKey{KnowledgeID: "historical", KnowledgeBaseID: "kb", TenantID: 1}]
	require.NotNil(t, hist.ContentUpdatedAt)
	require.True(t, created.Equal(*hist.ContentUpdatedAt), "historical fallback uses own live created_at")
	require.Equal(t, types.ContentUpdatedAtSourceDocumentAdded, hist.ContentUpdatedAtSource)

	removed := clocks[types.DocumentContentClockKey{KnowledgeID: "removed-clock", KnowledgeBaseID: "kb", TenantID: 1}]
	require.Nil(t, removed.ContentUpdatedAt, "removed logical event is not exposed")

	_, ok = clocks[types.DocumentContentClockKey{KnowledgeID: "deleted-doc", KnowledgeBaseID: "kb", TenantID: 1}]
	require.False(t, ok, "soft-deleted documents are excluded")
	_, ok = clocks[types.DocumentContentClockKey{KnowledgeID: "foreign-doc", KnowledgeBaseID: "foreign-kb", TenantID: 2}]
	require.True(t, ok, "authorized foreign shared document is supported")
	_, ok = clocks[types.DocumentContentClockKey{KnowledgeID: "wrong-bind", KnowledgeBaseID: "kb", TenantID: 1}]
	require.False(t, ok, "owner binding must match the live KB row")
	_, ok = clocks[types.DocumentContentClockKey{KnowledgeID: "kb-deleted-doc", KnowledgeBaseID: "deleted-kb",
		TenantID: 1}]
	require.False(t, ok, "deleted KB is excluded")
	_, ok = clocks[types.DocumentContentClockKey{KnowledgeID: "personal-staged", KnowledgeBaseID: "personal-kb",
		TenantID: 1}]
	require.False(t, ok, "staging receipt conveys no publication clock")

	personalEvent := clocks[types.DocumentContentClockKey{KnowledgeID: "personal-event",
		KnowledgeBaseID: "personal-kb", TenantID: 1}]
	require.NotNil(t, personalEvent.ContentUpdatedAt)
	require.True(t, event.Equal(*personalEvent.ContentUpdatedAt))
	require.Equal(t, types.ContentUpdatedAtSourceContentChange, personalEvent.ContentUpdatedAtSource)

	personalFallback := clocks[types.DocumentContentClockKey{KnowledgeID: "personal-fallback",
		KnowledgeBaseID: "personal-kb", TenantID: 1}]
	require.NotNil(t, personalFallback.ContentUpdatedAt)
	require.True(t, created.Equal(*personalFallback.ContentUpdatedAt))
	require.Equal(t, types.ContentUpdatedAtSourceDocumentAdded, personalFallback.ContentUpdatedAtSource)

	_, ok = clocks[types.DocumentContentClockKey{KnowledgeID: "personal-removed", KnowledgeBaseID: "personal-kb",
		TenantID: 1}]
	require.False(t, ok, "removed personal publication conveys no clock")

	metadata, err := reader.ContentTimesForDocuments(types.WithLegacyKBAdminMetadata(ctx, "kb"),
		[]types.DocumentContentClockKey{{KnowledgeID: "event", KnowledgeBaseID: "kb", TenantID: 1}})
	require.NoError(t, err)
	require.Empty(t, metadata, "metadata-only admin context discloses no document clock")
}

func TestContentTimesForDocumentsBoundedAcrossLargeBatch(t *testing.T) {
	db := setupDocumentClockDB(t, true)
	ctx := context.Background()
	created := time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)
	insertClockKB(t, db, "kb", 1, false)
	keys := make([]types.DocumentContentClockKey, 0, 200)
	for i := 0; i < 200; i++ {
		id := fmt.Sprintf("doc-%03d", i)
		insertClockKnowledge(t, db, id, "kb", 1, "web", created.Add(time.Duration(i)*time.Minute), false)
		keys = append(keys, types.DocumentContentClockKey{KnowledgeID: id, KnowledgeBaseID: "kb", TenantID: 1})
	}
	counter := &countingSQL{Interface: logger.Default.LogMode(logger.Silent)}
	repo := NewKnowledgeRepository(db.Session(&gorm.Session{Logger: counter}))
	reader := repo.(ContentTimeRepository)
	counter.count = 0
	clocks, err := reader.ContentTimesForDocuments(ctx, keys)
	require.NoError(t, err)
	require.Len(t, clocks, 200, "duplicate or unknown owner rows must not change the batch size")
	require.Equal(t, int64(2), counter.count, "two bounded batches of at most 128 keys")
}

func TestContentTimesForDocumentsMetadataAndMissingTables(t *testing.T) {
	db := setupDocumentClockDB(t, false)
	ctx := context.Background()
	created := time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)
	insertClockKB(t, db, "kb", 1, false)
	insertClockKnowledge(t, db, "doc", "kb", 1, "web", created, false)
	repo := NewKnowledgeRepository(db)
	reader := repo.(ContentTimeRepository)
	key := types.DocumentContentClockKey{KnowledgeID: "doc", KnowledgeBaseID: "kb", TenantID: 1}

	// Tables absent: historical no-event fallback is still explicit and
	// personal rows are never fabricated from a channel heuristic.
	clocks, err := reader.ContentTimesForDocuments(ctx, []types.DocumentContentClockKey{key})
	require.NoError(t, err)
	clock := clocks[key]
	require.NotNil(t, clock.ContentUpdatedAt)
	require.True(t, created.Equal(*clock.ContentUpdatedAt))
	require.Equal(t, types.ContentUpdatedAtSourceDocumentAdded, clock.ContentUpdatedAtSource)

	metadata := types.WithLegacyKBAdminMetadata(ctx, "kb")
	clocks, err = reader.ContentTimesForDocuments(metadata, []types.DocumentContentClockKey{key})
	require.NoError(t, err)
	require.Empty(t, clocks, "metadata-only admin context discloses no content clock")

	catalog := types.WithKnowledgeBaseCatalog(ctx, 1)
	clocks, err = reader.ContentTimesForDocuments(catalog, []types.DocumentContentClockKey{key})
	require.NoError(t, err)
	require.Empty(t, clocks, "catalog-only metadata context discloses no content clock")

	_, err = reader.ContentTimesForDocuments(ctx, []types.DocumentContentClockKey{{KnowledgeID: "doc",
		KnowledgeBaseID: "", TenantID: 1}})
	require.Error(t, err)
}
