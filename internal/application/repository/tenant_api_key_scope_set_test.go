package repository

import (
	"context"
	"fmt"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestSharedKeyScopeSetPreservesPinnedShareAndRevocation(t *testing.T) {
	db, err := gorm.Open(
		sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"),
		&gorm.Config{Logger: logger.Default.LogMode(logger.Silent)},
	)
	require.NoError(t, err)
	for _, q := range []string{
		`CREATE TABLE kb_shares(id TEXT PRIMARY KEY,knowledge_base_id TEXT,organization_id TEXT,deleted_at DATETIME)`,
		`CREATE TABLE organization_tenant_members(organization_id TEXT,tenant_id INTEGER)`,
		`CREATE TABLE organizations(id TEXT PRIMARY KEY,deleted_at DATETIME)`,
		`CREATE TABLE knowledge_bases(id TEXT PRIMARY KEY,deleted_at DATETIME)`,
		`INSERT INTO organizations VALUES ('org',NULL)`,
		`INSERT INTO organization_tenant_members VALUES ('org',42),('org',42)`,
	} {
		require.NoError(t, db.Exec(q).Error)
	}
	var scopes []types.APIKeyKnowledgeBaseScope
	for i := 0; i < 205; i++ {
		id := fmt.Sprintf("share-%03d", i)
		kb := fmt.Sprintf("kb-%03d", i)
		require.NoError(t, db.Exec(`INSERT INTO kb_shares VALUES (?,?,'org',NULL)`, id, kb).Error)
		require.NoError(t, db.Exec(`INSERT INTO knowledge_bases VALUES (?,NULL)`, kb).Error)
		scopes = append(
			scopes,
			types.APIKeyKnowledgeBaseScope{KnowledgeBaseID: kb, SourceType: types.APIKeyKBSourceShared, KBShareID: &id},
		)
	}
	pinned := "share-000"
	scopes = append(
		scopes,
		scopes[0],
		types.APIKeyKnowledgeBaseScope{KnowledgeBaseID: "owned", SourceType: types.APIKeyKBSourceOwned},
		types.APIKeyKnowledgeBaseScope{KnowledgeBaseID: "missing-pin", SourceType: types.APIKeyKBSourceShared},
		types.APIKeyKnowledgeBaseScope{
			KnowledgeBaseID: "different-kb",
			SourceType:      types.APIKeyKBSourceShared,
			KBShareID:       &pinned,
		},
	)
	counts := &proofQueryCount{Interface: logger.Default}
	repo := &tenantAPIKeyRepository{db: db.Session(&gorm.Session{Logger: counts})}
	read := func(tenant uint64) []types.APIKeyKnowledgeBaseScope {
		t.Helper()
		counts.calls.Store(0)
		got, err := repo.currentSharedKeyScopes(context.Background(), tenant, scopes)
		require.NoError(t, err)
		require.EqualValues(t, 2, counts.calls.Load(), "205 unique pins require two JOINs, independent of duplicates")
		// Independent scalar oracle is the original COUNT JOIN contract.
		want := make([]types.APIKeyKnowledgeBaseScope, 0, len(scopes))
		for _, s := range scopes {
			if s.SourceType != types.APIKeyKBSourceShared {
				want = append(want, s)
				continue
			}
			if s.KBShareID == nil {
				continue
			}
			var n int64
			require.NoError(
				t,
				db.Table("kb_shares ks").
					Joins("JOIN organization_tenant_members m ON "+
						"m.organization_id=ks.organization_id AND m.tenant_id=?", tenant).
					Joins("JOIN organizations o ON o.id=ks.organization_id AND o.deleted_at IS NULL").
					Joins("JOIN knowledge_bases kb ON kb.id=ks.knowledge_base_id AND kb.deleted_at IS NULL").
					Where("ks.id=? AND ks.knowledge_base_id=? AND ks.deleted_at IS NULL",
						*s.KBShareID, s.KnowledgeBaseID).
					Count(&n).
					Error,
			)
			if n > 0 {
				want = append(want, s)
			}
		}
		require.Equal(t, want, got)
		return got
	}
	require.Len(t, read(42), 207)
	require.Len(t, read(99), 1, "another tenant cannot consume these share pins")
	require.NoError(t, db.Exec(`UPDATE kb_shares SET deleted_at=CURRENT_TIMESTAMP WHERE id='share-000'`).Error)
	require.NoError(t, db.Exec(`INSERT INTO kb_shares VALUES ('replacement','kb-000','org',NULL)`).Error)
	require.Len(t, read(42), 205, "recreating a share must not revive its old credential pin")
	require.NoError(t, db.Exec(`UPDATE organizations SET deleted_at=CURRENT_TIMESTAMP WHERE id='org'`).Error)
	require.Len(t, read(42), 1)
}
