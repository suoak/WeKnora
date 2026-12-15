package repository

import (
	"context"
	"errors"
	"testing"

	"github.com/Tencent/WeKnora/internal/assetlifecycle/journal"
	"github.com/Tencent/WeKnora/internal/testutil/syncdb"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func wikiAssetProjectionPostgresFixture(t *testing.T) (*gorm.DB, context.Context) {
	t.Helper()
	db := syncdb.Open(t, "postgres")
	syncdb.LiveParent(t, db, 1, "kb")
	require.NoError(t, db.AutoMigrate(&types.Knowledge{}, &types.WikiPage{}, &types.TaskPendingOp{}, &journal.Record{}))
	for _, sql := range []string{
		`CREATE TABLE knowledge_asset_wiki_holds(tenant_id bigint,page_id text,trash_record_id text,
    knowledge_id text,page_version integer,resolved_at timestamptz)`,
		`CREATE TABLE feishu_legacy_resources(id text,tenant_id bigint,
    knowledge_base_id text,knowledge_id text,state text)`,
		`CREATE TABLE feishu_private_kbs(kb_id text PRIMARY KEY,owner_id text)`,
	} {
		require.NoError(t, db.Exec(sql).Error)
	}
	for _, id := range []string{"a", "b"} {
		require.NoError(t, db.Create(&types.Knowledge{
			ID: id, TenantID: 1, KnowledgeBaseID: "kb", Type: "file", Channel: "web",
			ParseStatus: "completed", EnableStatus: "enabled", Metadata: types.JSON(`{}`),
		}).Error)
	}
	page := func(id, body string, refs types.StringArray) *types.WikiPage {
		p := &types.WikiPage{
			ID: id, TenantID: 1, KnowledgeBaseID: "kb", Slug: "concept/" + id, Title: id, Content: body,
			PageType: types.WikiPageTypeConcept, Status: types.WikiPageStatusPublished, Version: 1, SourceRefs: refs,
		}
		require.NoError(t, db.Create(p).Error)
		return p
	}
	page("held-ab", "PRIVATE_A_COMPOSITE", types.StringArray{"a", "b"})
	page("held-a", "PRIVATE_A_ONLY", types.StringArray{"a"})
	page("healthy-b", "HEALTHY_B_VISIBLE", types.StringArray{"b"})
	page("manual", "OWN_AUTHORED_EMPTY_SOURCE", types.StringArray{})
	snapshot := func(id, oldBody string, oldRefs, newRefs types.StringArray) {
		p := page(id, oldBody, oldRefs)
		require.NoError(t, db.Exec(`INSERT INTO task_pending_ops
  (tenant_id,scope,scope_id,task_type,op,dedup_key,payload)
  SELECT tenant_id,'wiki_published_snapshot',knowledge_base_id,'wiki:published_snapshot','retained',id,
  jsonb_build_object('page',to_jsonb(p),'row_digest',md5(to_jsonb(p)::text)) FROM wiki_pages p WHERE id=?`, p.ID).Error)
		require.NoError(t, db.Model(&types.WikiPage{}).Where("id=?", id).Updates(map[string]any{
			"status": "draft", "content": "UNPUBLISHED_DRAFT_MUST_NOT_ESCAPE", "source_refs": newRefs,
		}).Error)
	}
	snapshot("snapshot-denied", "PRIVATE_A_RETAINED", types.StringArray{"a"}, types.StringArray{"b"})
	snapshot("snapshot-readable", "SAFE_B_RETAINED", types.StringArray{"b"}, types.StringArray{"a"})
	require.NoError(t, db.Create(&types.WikiPage{
		ID: "foreign", TenantID: 2, KnowledgeBaseID: "kb", Slug: "foreign",
		Title: "FOREIGN_TITLE", Content: "FOREIGN_BODY", PageType: "concept", Status: "published", Version: 1,
		SourceRefs: types.StringArray{"b"},
	}).Error)
	require.NoError(t, db.Create(&journal.Record{TenantID: 1, KnowledgeID: "a", State: "trashed", Version: 1}).Error)
	for _, id := range []string{"held-ab", "held-a"} {
		require.NoError(t, db.Exec(`INSERT INTO knowledge_asset_wiki_holds
  (tenant_id,page_id,trash_record_id,knowledge_id,page_version) VALUES(1,?,'own-trash','a',1)`, id).Error)
	}
	db = types.EnablePrivateKBGuards(types.EnableLegacyReadGuards(db))
	var err error
	db, err = types.EnableAssetLifecycleGuards(db)
	require.NoError(t, err)
	web := context.WithValue(context.Background(), types.UserIDContextKey, "owner")
	web = types.WithPrincipal(types.WithCaller(web, types.Caller{
		TenantID: 1, UserID: "owner", Role: types.TenantRoleOwner,
	}),
		types.Principal{ID: "owner", Type: types.PrincipalWebUser})
	return db, types.WithLocalSourceContentRead(types.WithLegacyReadScope(web))
}

func TestAssetWikiPublishedProjectionFiltersAfterSnapshotPostgres(t *testing.T) {
	db, web := wikiAssetProjectionPostgresFixture(t)
	repo := NewWikiPageRepository(db)
	for _, slug := range []string{"concept/held-ab", "concept/held-a", "concept/snapshot-denied", "foreign"} {
		denied, err := repo.GetBySlug(web, "kb", slug)
		require.ErrorIs(t, err, ErrWikiPageNotFound)
		require.Nil(t, denied)
	}
	readable, err := repo.GetBySlug(web, "kb", "concept/snapshot-readable")
	require.NoError(t, err)
	require.Equal(t, "SAFE_B_RETAINED", readable.Content,
		"filter the retained B row, not its current draft with inactive A")
	all, err := repo.ListAll(web, "kb")
	require.NoError(t, err)
	ids := []string{}
	for _, p := range all {
		ids = append(ids, p.ID)
		require.NotContains(t, p.Content, "PRIVATE_A")
		require.NotContains(t, p.Content, "UNPUBLISHED_DRAFT")
	}
	require.ElementsMatch(t, []string{"healthy-b", "manual", "snapshot-readable"}, ids)
	limited, total, err := repo.List(web, &types.WikiPageListRequest{
		KnowledgeBaseID: "kb", Page: 1, PageSize: 1,
		SortBy: "updated_at", SortOrder: "desc",
	})
	require.NoError(t, err)
	require.EqualValues(t, 3, total)
	require.Len(t, limited, 1, "held rows must be excluded before pagination")
	counts, err := repo.CountByType(web, "kb")
	require.NoError(t, err)
	require.EqualValues(t, 3, counts[types.WikiPageTypeConcept])
	matches, err := repo.Search(web, "kb", "PRIVATE_A", 20)
	require.NoError(t, err)
	require.Empty(t, matches, "search must not reveal retained A or foreign titles")
	matches, err = repo.Search(web, "kb", "HEALTHY_B_VISIBLE", 20)
	require.NoError(t, err)
	require.Len(t, matches, 1)
	require.Equal(t, "healthy-b", matches[0].ID)
	require.NoError(t, types.CheckLegacyReadScope(db.WithContext(web)))
	t.Run("source_revocation", func(t *testing.T) {
		tx := db.Begin()
		require.NoError(t, tx.Error)
		defer tx.Rollback()
		require.NoError(t, tx.Create(&types.DataSource{
			ID: "b-source", TenantID: 1, KnowledgeBaseID: "kb", Type: "feishu_drive",
			LegacyAccessState: "revoked",
		}).Error)
		require.NoError(t, tx.Exec(`UPDATE knowledges SET metadata='{"datasource_id":"b-source"}' WHERE id='b'`).Error)
		require.ErrorIs(t, types.CheckLegacyReadScope(tx.WithContext(web)), types.ErrAssetTaskSuperseded,
			"current B revocation must invalidate the already selected B response")
		_, err := NewWikiPageRepository(tx).GetBySlug(web, "kb", "concept/healthy-b")
		require.ErrorIs(t, err, ErrWikiPageNotFound)
		found, err := NewWikiPageRepository(tx).ListAll(web, "kb")
		require.NoError(t, err)
		require.Len(t, found, 1, "an empty-source authored row keeps existing semantics")
		require.Equal(t, "manual", found[0].ID)
	})
	t.Run("current_private_owner", func(t *testing.T) {
		tx := db.Begin()
		require.NoError(t, tx.Error)
		defer tx.Rollback()
		require.NoError(t, tx.Exec("INSERT INTO feishu_private_kbs VALUES('kb','other-owner')").Error)
		require.ErrorIs(t, types.CheckLegacyReadScope(tx.WithContext(web)), types.ErrPrivateKnowledgeBase)
		found, err := NewWikiPageRepository(tx).ListAll(web, "kb")
		require.NoError(t, err)
		require.Empty(t, found, "private policy covers manual empty-source rows too")
		_, err = NewWikiPageRepository(tx).GetBySlug(web, "kb", "concept/healthy-b")
		require.ErrorIs(t, err, ErrWikiPageNotFound)
	})
	t.Run("dependency_and_cancellation", func(t *testing.T) {
		cancelled, cancel := context.WithCancel(web)
		cancel()
		_, err := repo.GetBySlug(cancelled, "kb", "concept/healthy-b")
		require.ErrorIs(t, err, context.Canceled)
		want := errors.New("synthetic projection database failure")
		const callback = "test:wiki:projection:failure"
		require.NoError(t, db.Callback().Query().Before("gorm:query").Register(callback, func(tx *gorm.DB) {
			_ = tx.AddError(want)
		}))
		defer func() { require.NoError(t, db.Callback().Query().Remove(callback)) }()
		_, err = repo.GetBySlug(web, "kb", "concept/healthy-b")
		require.ErrorIs(t, err, want)
	})
}
