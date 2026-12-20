package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/journal"
	"github.com/Tencent/WeKnora/internal/testutil/syncdb"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type wikiProjectionKBReader struct {
	selectedReadKBStub
	db *gorm.DB
}

func (s wikiProjectionKBReader) GetKnowledgeBaseByID(ctx context.Context, id string) (*types.KnowledgeBase, error) {
	var kb types.KnowledgeBase
	err := s.db.WithContext(ctx).Where("id=? AND tenant_id=?", id, 1).First(&kb).Error
	return &kb, err
}

// Exercise the mounted endpoint and real PostgreSQL serving projection, not a
// replacement read that could silently bypass the production callback guards.
func TestWikiAssetLocalBrowserHeldProjectionMountedPostgres(t *testing.T) {
	t.Setenv("KNOWHUB_WIKI_DOCUMENT_SELECTION", "false")
	db := syncdb.Open(t, "postgres")
	syncdb.LiveParent(t, db, 1, "kb")
	require.NoError(t, db.Model(&types.KnowledgeBase{}).Where("id=?", "kb").
		Update("indexing_strategy", `{"wiki_enabled":true}`).Error)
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
	for _, p := range []*types.WikiPage{
		{ID: "held-ab", SourceRefs: types.StringArray{"a", "b"}},
		{ID: "held-a", SourceRefs: types.StringArray{"a"}},
		{ID: "healthy-b", SourceRefs: types.StringArray{"b"}},
	} {
		p.TenantID, p.KnowledgeBaseID, p.Version = 1, "kb", 1
		p.Slug, p.Title, p.Content = "concept/"+p.ID, p.ID, "BODY_"+p.ID
		p.Status, p.PageType = types.WikiPageStatusPublished, types.WikiPageTypeConcept
		if p.ID == "healthy-b" {
			p.InLinks = types.StringArray{"concept/held-a", "concept/healthy-b"}
			p.OutLinks = types.StringArray{"concept/healthy-b"}
			p.Content += " [[concept/healthy-b]]"
			p.ParentSlug = "concept/held-a"
			p.Summary = "[[concept/held-a|PRIVATE_A_LINK_LABEL]] [[concept/healthy-b]]"
		}
		require.NoError(t, db.Create(p).Error)
		if p.ID != "healthy-b" {
			require.NoError(t, db.Exec(`INSERT INTO knowledge_asset_wiki_holds
    (tenant_id,page_id,trash_record_id,knowledge_id,page_version) VALUES(1,?,'own-trash','a',1)`, p.ID).Error)
		}
	}
	require.NoError(t, db.Create(&journal.Record{TenantID: 1, KnowledgeID: "a", State: "trashed", Version: 1}).Error)
	db = types.EnablePrivateKBGuards(types.EnableLegacyReadGuards(db))
	var err error
	db, err = types.EnableAssetLifecycleGuards(db)
	require.NoError(t, err)
	web := context.WithValue(context.Background(), types.UserIDContextKey, "owner")
	web = types.WithPrincipal(types.WithCaller(web, types.Caller{
		TenantID: 1, UserID: "owner", Role: types.TenantRoleOwner,
	}),
		types.Principal{ID: "owner", Type: types.PrincipalWebUser})
	web = types.WithLocalSourceContentRead(types.WithLegacyReadScope(web))
	kbReader := wikiProjectionKBReader{db: db}
	h := &WikiPageHandler{
		wikiService: service.NewWikiPageService(repository.NewWikiPageRepository(db), nil, kbReader, nil, nil, nil),
		kbService:   kbReader,
	}
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		c.Set(types.TenantIDContextKey.String(), uint64(1))
		c.Request = c.Request.WithContext(web)
		c.Next()
	})
	const base = "/knowledgebase/kb/wiki/pages"
	engine.GET("/knowledgebase/:kb_id/wiki/pages", h.ListPages)
	engine.GET("/knowledgebase/:kb_id/wiki/pages/*slug", h.GetPage)
	get := func(path string, status int) *httptest.ResponseRecorder {
		t.Helper()
		response := httptest.NewRecorder()
		engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, status, response.Code, response.Body.String())
		require.NotContains(t, response.Body.String(), "BODY_held")
		require.NotContains(t, response.Body.String(), "PRIVATE_A_LINK_LABEL")
		require.NotContains(t, response.Body.String(), "concept/held-a")
		return response
	}
	get(base+"/concept/held-ab", http.StatusNotFound)
	get(base+"/concept/held-a", http.StatusNotFound)
	require.Contains(t, get(base+"/concept/healthy-b", http.StatusOK).Body.String(), "BODY_healthy-b")
	var listed types.WikiPageListResponse
	require.NoError(t, json.Unmarshal(get(base+"?page=1&page_size=1", http.StatusOK).Body.Bytes(), &listed))
	require.EqualValues(t, 1, listed.Total)
	require.Len(t, listed.Pages, 1)
	require.Equal(t, "healthy-b", listed.Pages[0].ID)
	require.Equal(t, types.StringArray{"concept/healthy-b"}, listed.Pages[0].InLinks)
	require.Empty(t, listed.Pages[0].ParentSlug)
	require.NoError(t, json.Unmarshal(get(base+"?query=held", http.StatusOK).Body.Bytes(), &listed))
	require.Zero(t, listed.Total)
	require.Empty(t, listed.Pages)
	require.NoError(t, types.CheckLegacyReadScope(db.WithContext(web)))
}
