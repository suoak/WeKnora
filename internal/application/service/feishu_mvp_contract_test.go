package service

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	fileService "github.com/Tencent/WeKnora/internal/application/service/file"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/testutil/syncdb"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// This contract starts with the real P1-2 PG/manifest fixture. A downloaded
// manifest alone must not be reported as public, indexed Knowledge.
func TestMVPFirstCreateManifestMustCreateStablePublicKnowledge(t *testing.T) {
	t.Setenv("FEISHU_PERSONAL_MVP_FIRST_CREATE", "1")
	f := newPersonalRecoveryFixture(t)
	f.ks.fileSvc = fileService.NewLocalFileService(t.TempDir(), "")
	m := f.prepare("https://tenant.feishu.cn/file/real")
	require.NoError(t, f.p.Process(f.ctx, f.payload(m.AttemptID)))
	var k types.Knowledge
	require.NoError(t, f.db.Where("id = ?", m.LogicalKnowledgeID).First(&k).Error,
		"durable first-create must retain the accepted logical Knowledge ID")
	require.Equal(t, m.LogicalKnowledgeID, k.ID)
	var count int64
	require.NoError(t, f.db.Model(&types.Knowledge{}).Count(&count).Error)
	require.EqualValues(t, 1, count)
	require.NotEqual(t, types.ParseStatusCompleted, k.ParseStatus,
		"manifest download/dispatch is not proof of parse/index completion")
	var op types.TaskPendingOp
	require.NoError(
		t,
		f.db.Where("scope = ? AND scope_id = ?", types.KnowledgeDispatchScope, k.ID).First(&op).Error,
	)
	require.NotEqual(t, "completed", op.Op)
}

type mvpLiveKnowledge struct {
	interfaces.KnowledgeService
	repo interfaces.KnowledgeRepository
}

func (s mvpLiveKnowledge) GetKnowledgeByIDOnly(ctx context.Context, id string) (*types.Knowledge, error) {
	return s.repo.GetKnowledgeByIDOnly(ctx, id)
}

type (
	mvpChatAPI         = chat.Chat
	mvpEditDuringModel struct {
		mvpChatAPI
		edit          func()
		editWithError func() error
		response      string
	}
)

func (m *mvpEditDuringModel) GetModelID() string   { return "mvp-first-add-contract" }
func (m *mvpEditDuringModel) GetModelName() string { return "mvp-first-add-contract" }

func (m *mvpEditDuringModel) Chat(
	_ context.Context,
	_ []chat.Message,
	_ *chat.ChatOptions,
) (*types.ChatResponse, error) {
	if m.editWithError != nil {
		edit := m.editWithError
		m.editWithError = nil
		if err := edit(); err != nil {
			return nil, err
		}
	}
	if m.edit != nil {
		edit := m.edit
		m.edit = nil
		edit()
	}
	return &types.ChatResponse{Content: m.response}, nil
}

func mvpFirstAddDatabase(t *testing.T) *gorm.DB {
	t.Helper()
	db := syncdb.Open(t, "postgres")
	syncdb.LiveParent(t, db, 1, "kb")
	require.NoError(
		t,
		db.AutoMigrate(
			&types.WikiPage{},
			&types.WikiPageRevision{},
			&types.WikiFolder{},
			&types.Knowledge{},
			&types.Chunk{},
			&types.TaskPendingOp{},
			&repository.WikiMCPProvenance{},
		),
	)
	return db
}

// Real PostgreSQL + real reducer/page service/repository. Only the remote LLM
// is controlled so a human commit lands exactly inside its request window.
func TestMVPFirstAddMustPreserveConcurrentManualEdit(t *testing.T) {
	db := mvpFirstAddDatabase(t)
	ctx := context.WithValue(context.Background(), types.TenantIDContextKey, uint64(1))
	kr := repository.NewKnowledgeRepository(db)
	require.NoError(
		t,
		kr.CreateKnowledge(
			ctx,
			&types.Knowledge{
				ID:              "Knew",
				TenantID:        1,
				KnowledgeBaseID: "kb",
				Channel:         "feishu_personal",
				Metadata:        types.JSON(`{"feishu_mvp_attempt":"mvp-attempt-1"}`),
				ParseStatus:     types.ParseStatusProcessing,
			},
		),
	)
	pr := repository.NewWikiPageRepository(db)
	cr := repository.NewChunkRepository(db)
	pages := NewWikiPageService(pr, cr, nil, nil, nil, nil)
	p := &types.WikiPage{
		ID:              "P",
		TenantID:        1,
		KnowledgeBaseID: "kb",
		Slug:            "entity/shared",
		Title:           "shared",
		Content:         "old source contribution",
		Summary:         "old",
		PageType:        types.WikiPageTypeEntity,
		Status:          types.WikiPageStatusPublished,
		SourceRefs:      types.StringArray{"Kold|Old"},
	}
	_, err := pages.CreatePage(ctx, p)
	require.NoError(t, err)
	model := &mvpEditDuringModel{
		response: "SUMMARY: combined\nold source contribution plus first Knew addition",
	}
	model.editWithError = func() error {
		human, err := pages.GetPageBySlug(ctx, "kb", p.Slug)
		if err != nil {
			return err
		}
		human.Content = "HUMAN: preserve this concurrent edit and old source contribution"
		human.SourceRefs = append(human.SourceRefs, "Kother|Other")
		_, err = pages.UpdatePage(types.WithWikiEditSource(ctx, types.WikiEditSourceUser), human)
		return err
	}
	ingest := &wikiIngestService{
		wikiService:  pages,
		chunkRepo:    cr,
		knowledgeSvc: mvpLiveKnowledge{repo: kr},
	}
	batch := &WikiBatchContext{
		SlugTitleMany:     func(context.Context, []string) map[string]string { return map[string]string{} },
		PlannedFolderPath: map[string][]string{},
	}
	_, _, _, reduceErr := ingest.reduceSlugUpdates(
		ctx,
		model,
		"kb",
		p.Slug,
		[]SlugUpdate{
			{
				Slug:        p.Slug,
				Type:        "entity",
				KnowledgeID: "Knew",
				SourceRef:   "Knew|New",
				DocTitle:    "New",
				Item:        extractedItem{Name: "shared", Details: "first addition"},
			},
		},
		1,
		batch,
		nil,
	)
	actual, err := pr.GetBySlug(ctx, "kb", p.Slug)
	require.NoError(t, err)
	require.Contains(
		t,
		actual.Content,
		"HUMAN:",
		"stale first-add LLM output must not replace a concurrent manual edit",
	)
	require.Contains(t, actual.SourceRefs, "Kother|Other")
	require.NoError(t, reduceErr, "retry the conflict in this batch using the fresh dependency snapshot")
	require.Contains(t, actual.Content, model.response[strings.Index(model.response, "\n")+1:])
	require.Equal(t, 3, actual.Version, "manual edit and first-add merge must both advance the versioned page")
	require.JSONEq(t, `{"feishu_first_add":{"Knew":true}}`, string(actual.PageMetadata))
	var n int64
	require.NoError(t, db.Model(&types.Knowledge{}).Where("id = ?", "Knew").Count(&n).Error)
	require.EqualValues(t, 1, n)
}

func TestMVPFirstAddModelEditErrorReturnsWithoutHang(t *testing.T) {
	db := mvpFirstAddDatabase(t)
	ctx := context.WithValue(context.Background(), types.TenantIDContextKey, uint64(1))
	kr := repository.NewKnowledgeRepository(db)
	require.NoError(
		t,
		kr.CreateKnowledge(
			ctx,
			&types.Knowledge{
				ID:              "Knew",
				TenantID:        1,
				KnowledgeBaseID: "kb",
				Channel:         "feishu_personal",
				Metadata:        types.JSON(`{"feishu_mvp_attempt":"mvp-attempt-1"}`),
				ParseStatus:     types.ParseStatusProcessing,
			},
		),
	)
	pr := repository.NewWikiPageRepository(db)
	cr := repository.NewChunkRepository(db)
	pages := NewWikiPageService(pr, cr, nil, nil, nil, nil)
	p := &types.WikiPage{
		ID:              "P",
		TenantID:        1,
		KnowledgeBaseID: "kb",
		Slug:            "entity/shared",
		Title:           "shared",
		Content:         "old source contribution",
		Summary:         "old",
		PageType:        types.WikiPageTypeEntity,
		Status:          types.WikiPageStatusPublished,
		SourceRefs:      types.StringArray{"Kold|Old"},
	}
	_, err := pages.CreatePage(ctx, p)
	require.NoError(t, err)
	editErr := errors.New("synthetic concurrent edit failure")
	var calls atomic.Int32
	model := &mvpEditDuringModel{
		response: "SUMMARY: must not be committed\nunexpected generated body",
		editWithError: func() error {
			calls.Add(1)
			if _, err := pages.GetPageBySlug(ctx, "kb", p.Slug); err != nil {
				return err
			}
			return editErr
		},
	}
	ingest := &wikiIngestService{
		wikiService:  pages,
		chunkRepo:    cr,
		knowledgeSvc: mvpLiveKnowledge{repo: kr},
	}
	batch := &WikiBatchContext{
		SlugTitleMany:     func(context.Context, []string) map[string]string { return map[string]string{} },
		PlannedFolderPath: map[string][]string{},
	}
	type outcome struct {
		changed        bool
		additionFailed bool
		err            error
	}
	done := make(chan outcome, 1)
	go func() {
		changed, _, additionFailed, err := ingest.reduceSlugUpdates(
			ctx,
			model,
			"kb",
			p.Slug,
			[]SlugUpdate{
				{
					Slug:        p.Slug,
					Type:        "entity",
					KnowledgeID: "Knew",
					SourceRef:   "Knew|New",
					DocTitle:    "New",
					Item:        extractedItem{Name: "shared", Details: "first addition"},
				},
			},
			1,
			batch,
			nil,
		)
		done <- outcome{changed: changed, additionFailed: additionFailed, err: err}
	}()
	var got outcome
	select {
	case got = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("model edit callback failure must return to the test goroutine")
	}
	require.ErrorIs(t, got.err, editErr)
	require.False(t, got.changed)
	require.True(t, got.additionFailed)
	require.EqualValues(t, 1, calls.Load())
	actual, err := pr.GetBySlug(ctx, "kb", p.Slug)
	require.NoError(t, err)
	require.Equal(t, "old source contribution", actual.Content)
	require.NotContains(t, actual.Content, "unexpected generated body")
	require.Equal(t, types.StringArray{"Kold|Old"}, actual.SourceRefs)
	var n int64
	require.NoError(t, db.Model(&types.Knowledge{}).Where("id = ?", "Knew").Count(&n).Error)
	require.EqualValues(t, 1, n)
}
