package repository

import (
	"context"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type countingSQL struct {
	logger.Interface
	count int64
}

func (c *countingSQL) Trace(_ context.Context, _ time.Time, _ func() (string, int64), _ error) {
	c.count++
}

func openShareClockSQLite(t *testing.T, name string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file:"+name+"?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	return db
}

func setupShareClockSchema(t *testing.T, name string, clocks bool) *gorm.DB {
	t.Helper()
	db := openShareClockSQLite(t, name)
	ddl := `
CREATE TABLE knowledge_bases(id TEXT PRIMARY KEY, name TEXT NOT NULL, tenant_id INTEGER NOT NULL,
 type TEXT NOT NULL DEFAULT 'document', created_at DATETIME, updated_at DATETIME, deleted_at DATETIME);
CREATE TABLE kb_shares(id TEXT PRIMARY KEY, knowledge_base_id TEXT NOT NULL, organization_id TEXT NOT NULL,
 shared_by_user_id TEXT, source_tenant_id INTEGER NOT NULL, permission TEXT NOT NULL DEFAULT 'viewer',
 created_at DATETIME, updated_at DATETIME, deleted_at DATETIME);
CREATE TABLE organizations(id TEXT PRIMARY KEY, name TEXT NOT NULL, deleted_at DATETIME);
CREATE TABLE organization_tenant_members(id TEXT PRIMARY KEY, organization_id TEXT NOT NULL,
 tenant_id INTEGER NOT NULL, role TEXT NOT NULL DEFAULT 'viewer');
CREATE TABLE knowledges(id TEXT PRIMARY KEY, knowledge_base_id TEXT, tenant_id INTEGER,
 channel TEXT, created_at DATETIME, deleted_at DATETIME);`
	if clocks {
		ddl += `
CREATE TABLE knowledge_base_content_clocks(knowledge_base_id TEXT PRIMARY KEY, changed_at DATETIME NOT NULL);
CREATE TABLE knowledge_content_clocks(entry_id TEXT PRIMARY KEY, knowledge_base_id TEXT NOT NULL,
 digest TEXT NOT NULL, removed BOOLEAN NOT NULL DEFAULT false, changed_at DATETIME);`
	}
	require.NoError(t, db.Exec(ddl).Error)
	require.NoError(t, db.Exec(`INSERT INTO organization_tenant_members VALUES
 ('m1','org',1,'viewer'),('m2','org',2,'editor');
 INSERT INTO organizations(id,name) VALUES('org','Org');`).Error)
	return db
}

func insertShareFixture(t *testing.T, db *gorm.DB, kbID string, sourceTenant uint64, sharedAt time.Time) {
	t.Helper()
	require.NoError(t, db.Exec(`INSERT INTO knowledge_bases(id,name,tenant_id,type) VALUES(?,?,?,'document')`,
		kbID, kbID, sourceTenant).Error)
	require.NoError(t, db.Exec(`INSERT INTO kb_shares(id,knowledge_base_id,organization_id,shared_by_user_id,
 source_tenant_id,permission,created_at,updated_at) VALUES(?,?,'org','sharer',?,'viewer',?,?)`,
		"share-"+kbID, kbID, sourceTenant, sharedAt, sharedAt).Error)
}

func seedShareClockDocuments(t *testing.T, db *gorm.DB, old, latest, future time.Time) {
	t.Helper()
	for _, row := range []struct {
		id, kb, channel string
		tenant          uint64
		created         time.Time
		deleted         *time.Time
	}{
		{"hist-old", "historical", "web", 2, old, nil},
		{"hist-latest", "historical", "web", 2, latest, nil},
		{"hist-deleted", "historical", "web", 2, future, &future},
		{"hist-foreign", "historical", "web", 9, future, nil},
		{"hist-staged", "historical", "feishu_personal", 2, future, nil},
		{"event-doc", "event", "web", 2, future, nil},
		{"staged-doc", "staged", "feishu_personal", 2, future, nil},
		{"removed-doc", "removed", "feishu_personal", 2, future, nil},
	} {
		require.NoError(t, db.Exec(`INSERT INTO knowledges VALUES(?,?,?,?,?,?)`,
			row.id, row.kb, row.tenant, row.channel, row.created, row.deleted).Error)
	}
}

func assertShareClockMatchesOrdinary(t *testing.T, ordinary *types.KnowledgeBase, share *types.KnowledgeBaseShare, id string) {
	t.Helper()
	require.NotNil(t, share.KnowledgeBase, "preloaded KB missing for %s", id)
	require.Equal(t, ordinary.ContentUpdatedAt, share.KnowledgeBase.ContentUpdatedAt)
	require.Equal(t, ordinary.ContentUpdatedAtSource, share.KnowledgeBase.ContentUpdatedAtSource)
	require.Equal(t, ordinary.LatestDocumentAddedAt, share.KnowledgeBase.LatestDocumentAddedAt)
}

func TestSharedKBListingsProjectAuthorizedContentClocks(t *testing.T) {
	for _, includeStaged := range []bool{false, true} {
		name := "without staged personal document"
		if includeStaged {
			name = "with staged personal document"
		}
		t.Run(name, func(t *testing.T) {
			db := setupShareClockSchema(t, "shared-clock-"+name, true)
			ctx := context.Background()
			event := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
			old := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
			latest := time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
			future := latest.Add(24 * time.Hour)
			kbIDs := []string{"event", "historical", "removed", "empty"}
			if includeStaged {
				kbIDs = append(kbIDs, "staged")
			}
			for i, id := range kbIDs {
				insertShareFixture(t, db, id, 2, event.Add(time.Duration(i)*time.Minute))
			}
			require.NoError(t, db.Exec(`INSERT INTO knowledge_base_content_clocks VALUES('event',?)`, event).Error)
			seedShareClockDocuments(t, db, old, latest, future)
			require.NoError(t, db.Exec(`INSERT INTO knowledge_content_clocks
 (entry_id,knowledge_base_id,digest,removed) VALUES('personal:removed-doc','removed','x',true)`).Error)

			ordinaryRepo := NewKnowledgeBaseRepository(db)
			shareRepo := NewKBShareRepository(db)
			check := func(listing string, shares []*types.KnowledgeBaseShare) {
				t.Helper()
				byID := make(map[string]*types.KnowledgeBaseShare, len(shares))
				for _, share := range shares {
					require.NotNil(t, share.KnowledgeBase, "%s: missing preloaded KB", listing)
					byID[share.KnowledgeBase.ID] = share
				}
				for _, id := range kbIDs {
					share, ok := byID[id]
					require.True(t, ok, "%s: missing %s", listing, id)
					ordinary, err := ordinaryRepo.GetKnowledgeBaseByID(ctx, id)
					require.NoError(t, err)
					assertShareClockMatchesOrdinary(t, ordinary, share, id)
				}
				require.NotNil(t, byID["event"].KnowledgeBase.ContentUpdatedAt)
				require.True(t, event.Equal(*byID["event"].KnowledgeBase.ContentUpdatedAt))
				require.Equal(t, "content_change", byID["event"].KnowledgeBase.ContentUpdatedAtSource)
				require.NotNil(t, byID["historical"].KnowledgeBase.ContentUpdatedAt)
				require.True(t, latest.Equal(*byID["historical"].KnowledgeBase.ContentUpdatedAt))
				require.Equal(t, "document_added", byID["historical"].KnowledgeBase.ContentUpdatedAtSource)
				if includeStaged {
					if includeStaged {
						require.Nil(t, byID["staged"].KnowledgeBase.ContentUpdatedAt, "unpublished personal staging is excluded")
					}
				}
				require.Nil(t, byID["removed"].KnowledgeBase.ContentUpdatedAt, "removed personal publication is excluded")
				require.Nil(t, byID["empty"].KnowledgeBase.ContentUpdatedAt)
				require.Empty(t, byID["empty"].KnowledgeBase.ContentUpdatedAtSource)
			}

			byOrg, err := shareRepo.ListByOrganization(ctx, "org")
			require.NoError(t, err)
			check("ListByOrganization", byOrg)
			byOrgs, err := shareRepo.ListByOrganizations(ctx, []string{"org"})
			require.NoError(t, err)
			check("ListByOrganizations", byOrgs)
			forTenant, err := shareRepo.ListSharedKBsForTenant(ctx, 1)
			require.NoError(t, err)
			check("ListSharedKBsForTenant", forTenant)

			metadataCtx := types.WithLegacyKBAdminMetadata(ctx, "event")
			metadataShares, err := shareRepo.ListByOrganization(metadataCtx, "org")
			require.NoError(t, err)
			for _, share := range metadataShares {
				require.NotNil(t, share.KnowledgeBase)
				if share.KnowledgeBase.ID != "event" {
					continue
				}
				require.Nil(t, share.KnowledgeBase.ContentUpdatedAt)
				require.Nil(t, share.KnowledgeBase.LatestDocumentAddedAt)
				require.Empty(t, share.KnowledgeBase.ContentUpdatedAtSource)
			}
		})
	}
}

func TestSharedKBListingsStayBoundedAcrossManyShares(t *testing.T) {
	db := setupShareClockSchema(t, "shared-bound", true)
	ctx := context.Background()
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	ids := make([]string, 0, 40)
	for i := 0; i < 40; i++ {
		id := "kb-" + string(rune('a'+i/26)) + string(rune('a'+i%26))
		ids = append(ids, id)
		insertShareFixture(t, db, id, 2, base.Add(time.Duration(i)*time.Minute))
		require.NoError(t, db.Exec(`INSERT INTO knowledges VALUES(?,?,2,'web',?,NULL)`,
			"doc-"+id, id, base.Add(time.Duration(i)*time.Hour)).Error)
	}
	for _, call := range []struct {
		name string
		run  func(*kbShareRepository) ([]*types.KnowledgeBaseShare, error)
	}{
		{"ListByOrganization", func(r *kbShareRepository) ([]*types.KnowledgeBaseShare, error) {
			return r.ListByOrganization(ctx, "org")
		}},
		{"ListByOrganizations", func(r *kbShareRepository) ([]*types.KnowledgeBaseShare, error) {
			return r.ListByOrganizations(ctx, []string{"org"})
		}},
		{"ListSharedKBsForTenant", func(r *kbShareRepository) ([]*types.KnowledgeBaseShare, error) {
			return r.ListSharedKBsForTenant(ctx, 1)
		}},
	} {
		t.Run(call.name, func(t *testing.T) {
			counter := &countingSQL{Interface: logger.Default.LogMode(logger.Silent)}
			counted := db.Session(&gorm.Session{Logger: counter})
			repo := NewKBShareRepository(counted).(*kbShareRepository)
			shares, err := call.run(repo)
			require.NoError(t, err)
			require.Len(t, shares, 40)
			require.LessOrEqual(t, counter.count, int64(16), "shares + KB batch + org batch; no per-row reads")
			for _, share := range shares {
				require.NotNil(t, share.KnowledgeBase)
				require.NotNil(t, share.KnowledgeBase.ContentUpdatedAt)
				require.Equal(t, "document_added", share.KnowledgeBase.ContentUpdatedAtSource)
			}
		})
	}
}

func TestSharedKBListingsRemainCompatibleWithoutClockTables(t *testing.T) {
	db := setupShareClockSchema(t, "shared-no-clock", false)
	ctx := context.Background()
	insertShareFixture(t, db, "plain", 2, time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	require.NoError(t, db.Exec(`INSERT INTO knowledges VALUES('doc','plain',2,'web',NULL,NULL)`).Error)
	repo := NewKBShareRepository(db)
	for name, shares := range map[string][]*types.KnowledgeBaseShare{
		"ListByOrganization": func() []*types.KnowledgeBaseShare {
			rows, err := repo.ListByOrganization(ctx, "org")
			require.NoError(t, err)
			return rows
		}(),
		"ListByOrganizations": func() []*types.KnowledgeBaseShare {
			rows, err := repo.ListByOrganizations(ctx, []string{"org"})
			require.NoError(t, err)
			return rows
		}(),
		"ListSharedKBsForTenant": func() []*types.KnowledgeBaseShare {
			rows, err := repo.ListSharedKBsForTenant(ctx, 1)
			require.NoError(t, err)
			return rows
		}(),
	} {
		require.Len(t, shares, 1, name)
		require.NotNil(t, shares[0].KnowledgeBase, name)
		require.Nil(t, shares[0].KnowledgeBase.ContentUpdatedAt, name)
		require.Empty(t, shares[0].KnowledgeBase.ContentUpdatedAtSource, name)
	}
}
