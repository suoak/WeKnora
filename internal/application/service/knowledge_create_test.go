package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http/httptest"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
)

type createKnowledgeFileRepoStub struct {
	interfaces.KnowledgeRepository

	createCalls      int
	createErr        error
	createdKnowledge *types.Knowledge
	updatedKnowledge *types.Knowledge
	createCaller     types.Caller
}

func (r *createKnowledgeFileRepoStub) CheckKnowledgeExists(
	ctx context.Context,
	tenantID uint64,
	kbID string,
	params *types.KnowledgeCheckParams,
) (bool, *types.Knowledge, error) {
	return false, nil, nil
}

func (r *createKnowledgeFileRepoStub) CreateKnowledge(ctx context.Context, knowledge *types.Knowledge) error {
	r.createCalls++
	r.createCaller = types.CallerFromContext(ctx)
	copied := *knowledge
	r.createdKnowledge = &copied
	return r.createErr
}

func (r *createKnowledgeFileRepoStub) UpdateKnowledge(_ context.Context, knowledge *types.Knowledge) error {
	copied := *knowledge
	r.updatedKnowledge = &copied
	return nil
}

// GetKnowledgeTags is invoked by setAndAttachKnowledgeTags after create even
// when no tags were supplied; a fresh knowledge has none, so return empty.
func (r *createKnowledgeFileRepoStub) GetKnowledgeTags(
	ctx context.Context,
	knowledgeIDs []string,
) (map[string][]*types.KnowledgeTag, error) {
	return map[string][]*types.KnowledgeTag{}, nil
}

type createKnowledgeFileKBServiceStub struct {
	interfaces.KnowledgeBaseService

	kb *types.KnowledgeBase
}

func (s *createKnowledgeFileKBServiceStub) GetKnowledgeBaseByID(
	ctx context.Context,
	id string,
) (*types.KnowledgeBase, error) {
	return s.kb, nil
}

type createKnowledgeFileServiceStub struct {
	saveErr              error
	saveCalls            int
	savedWithKnowledgeID string
	deleteCalls          int
	deletedPath          string
}

func (s *createKnowledgeFileServiceStub) CheckConnectivity(ctx context.Context) error {
	return nil
}

func (s *createKnowledgeFileServiceStub) SaveFile(
	ctx context.Context,
	file *multipart.FileHeader,
	tenantID uint64,
	knowledgeID string,
) (string, error) {
	s.saveCalls++
	s.savedWithKnowledgeID = knowledgeID
	if s.saveErr != nil {
		return "", s.saveErr
	}
	return "stored/" + knowledgeID, nil
}

func (s *createKnowledgeFileServiceStub) SaveBytes(
	ctx context.Context,
	data []byte,
	tenantID uint64,
	fileName string,
	temp bool,
) (string, error) {
	return "", errors.New("not implemented")
}

func (s *createKnowledgeFileServiceStub) GetFile(ctx context.Context, filePath string) (io.ReadCloser, error) {
	return nil, errors.New("not implemented")
}

func (s *createKnowledgeFileServiceStub) GetFileURL(ctx context.Context, filePath string) (string, error) {
	return "", errors.New("not implemented")
}

func (s *createKnowledgeFileServiceStub) DeleteFile(ctx context.Context, filePath string) error {
	s.deleteCalls++
	s.deletedPath = filePath
	return nil
}

func (s *createKnowledgeFileServiceStub) CopyFile(ctx context.Context, srcPath string, tenantID uint64, knowledgeID string) (string, error) {
	return "", errors.New("not implemented")
}

type createKnowledgeTaskEnqueuerStub struct {
	calls int
	task  *asynq.Task
	err   error
}

func (s *createKnowledgeTaskEnqueuerStub) Enqueue(
	task *asynq.Task,
	opts ...asynq.Option,
) (*asynq.TaskInfo, error) {
	s.calls++
	s.task = task
	if s.err != nil {
		return nil, s.err
	}
	return &asynq.TaskInfo{ID: "task-1", Queue: "default"}, nil
}

func TestCreateKnowledgeFromFileBindsAttemptBeforeEnqueue(t *testing.T) {
	tracker, _ := setupSpanTrackerTest(t)
	queue := &createKnowledgeTaskEnqueuerStub{}
	svc := &knowledgeService{
		repo: &createKnowledgeFileRepoStub{}, fileSvc: &createKnowledgeFileServiceStub{}, task: queue,
		kbService: &createKnowledgeFileKBServiceStub{kb: &types.KnowledgeBase{ID: "kb-1"}}, spanTracker: tracker,
	}
	row, err := svc.CreateKnowledgeFromFile(newCreateKnowledgeFileContext(), "kb-1",
		newMultipartFileHeader(t, "broken.pdf", "%PDF invalid"), nil, nil, "", nil, types.ChannelWeb, nil)
	require.NoError(t, err)
	require.NotNil(t, row)
	require.NotNil(t, queue.task)
	var payload types.DocumentProcessPayload
	require.NoError(t, json.Unmarshal(queue.task.Payload(), &payload))
	require.Equal(t, 1, payload.Attempt, "automatic retries must retain the initial parse epoch")
	require.Equal(t, payload.Attempt, tracker.LatestAttempt(context.Background(), row.ID))
	require.Equal(t, row.FilePath, payload.FilePath)
}

func TestCreateKnowledgeFromFileQueueFailureClosesTheBoundAttempt(t *testing.T) {
	tracker, db := setupSpanTrackerTest(t)
	queue := &createKnowledgeTaskEnqueuerStub{err: errors.New("queue unavailable")}
	svc := &knowledgeService{
		repo: &createKnowledgeFileRepoStub{}, fileSvc: &createKnowledgeFileServiceStub{}, task: queue,
		kbService: &createKnowledgeFileKBServiceStub{kb: &types.KnowledgeBase{ID: "kb-1"}}, spanTracker: tracker,
	}
	row, err := svc.CreateKnowledgeFromFile(newCreateKnowledgeFileContext(), "kb-1",
		newMultipartFileHeader(t, "doc.txt", "saved original"), nil, nil, "", nil, types.ChannelWeb, nil)
	require.NoError(t, err)
	require.Equal(t, types.ParseStatusFailed, row.ParseStatus)
	var rootStatus string
	err = db.Raw("SELECT status FROM knowledge_processing_spans WHERE knowledge_id=?", row.ID).Scan(&rootStatus).Error
	require.NoError(t, err)
	require.Equal(t, "failed", rootStatus)
}

type uploadAttemptErrorTracker struct{ SpanTracker }

func (uploadAttemptErrorTracker) OpenAttempt(context.Context, string, string) (*Span, int, error) {
	return nil, 0, errors.New("trace persistence unavailable")
}

func TestCreateKnowledgeFromFileDoesNotQueueAnUnboundAttemptAfterTraceFailure(t *testing.T) {
	repo := &createKnowledgeFileRepoStub{}
	files := &createKnowledgeFileServiceStub{}
	queue := &createKnowledgeTaskEnqueuerStub{}
	svc := &knowledgeService{
		repo: repo, fileSvc: files, task: queue, spanTracker: uploadAttemptErrorTracker{},
		kbService: &createKnowledgeFileKBServiceStub{kb: &types.KnowledgeBase{ID: "kb-1"}},
	}
	row, err := svc.CreateKnowledgeFromFile(newCreateKnowledgeFileContext(), "kb-1",
		newMultipartFileHeader(t, "doc.txt", "saved original"), nil, nil, "", nil, types.ChannelWeb, nil)
	require.NoError(t, err)
	require.Equal(t, types.ParseStatusFailed, row.ParseStatus)
	require.Equal(t, row.ParseStatus, repo.updatedKnowledge.ParseStatus)
	require.NotEmpty(t, row.ErrorMessage)
	require.Zero(t, queue.calls)
	require.Zero(t, files.deleteCalls, "the successfully uploaded original must remain available")
}

func TestCreateKnowledgeFromFileUnsupportedWPSNeverPersistsOrEnqueues(t *testing.T) {
	t.Parallel()
	repo := &createKnowledgeFileRepoStub{}
	files := &createKnowledgeFileServiceStub{}
	queue := &createKnowledgeTaskEnqueuerStub{}
	svc := &knowledgeService{
		repo: repo, fileSvc: files, task: queue,
		kbService: &createKnowledgeFileKBServiceStub{kb: &types.KnowledgeBase{ID: "kb-1"}},
	}
	row, err := svc.CreateKnowledgeFromFile(newCreateKnowledgeFileContext(), "kb-1",
		newMultipartFileHeader(t, "unknown.wps", "unsupported proprietary format"),
		nil, nil, "", nil, "", nil)
	require.ErrorIs(t, err, ErrInvalidFileType)
	require.Nil(t, row)
	require.Zero(t, files.saveCalls)
	require.Zero(t, files.deleteCalls)
	require.Zero(t, repo.createCalls)
	require.Zero(t, queue.calls)
}

func TestCreateKnowledgeFromFileDoesNotPersistWhenStorageSaveFails(t *testing.T) {
	t.Parallel()

	repo := &createKnowledgeFileRepoStub{}
	fileSvc := &createKnowledgeFileServiceStub{saveErr: errors.New("storage unavailable")}
	svc := &knowledgeService{
		repo:      repo,
		kbService: &createKnowledgeFileKBServiceStub{kb: &types.KnowledgeBase{ID: "kb-1"}},
		fileSvc:   fileSvc,
	}

	knowledge, err := svc.CreateKnowledgeFromFile(
		newCreateKnowledgeFileContext(),
		"kb-1",
		newMultipartFileHeader(t, "doc.txt", "hello"),
		nil,
		nil,
		"",
		nil,
		"",
		nil,
	)

	require.Error(t, err)
	require.Nil(t, knowledge)
	require.Equal(t, 1, fileSvc.saveCalls)
	require.Zero(t, repo.createCalls)
}

func TestCreateKnowledgeFromFilePersistsStoredFilePathOnCreate(t *testing.T) {
	t.Parallel()

	repo := &createKnowledgeFileRepoStub{}
	fileSvc := &createKnowledgeFileServiceStub{}
	task := &createKnowledgeTaskEnqueuerStub{}
	svc := &knowledgeService{
		repo:      repo,
		kbService: &createKnowledgeFileKBServiceStub{kb: &types.KnowledgeBase{ID: "kb-1"}},
		fileSvc:   fileSvc,
		task:      task,
	}

	knowledge, err := svc.CreateKnowledgeFromFile(
		newCreateKnowledgeFileContext(),
		"kb-1",
		newMultipartFileHeader(t, "doc.txt", "hello"),
		nil,
		nil,
		"",
		nil,
		"",
		nil,
	)

	require.NoError(t, err)
	require.NotNil(t, knowledge)
	require.Equal(t, 1, fileSvc.saveCalls)
	require.NotEmpty(t, fileSvc.savedWithKnowledgeID)
	require.Equal(t, fileSvc.savedWithKnowledgeID, knowledge.ID)
	require.Equal(t, 1, repo.createCalls)
	require.NotNil(t, repo.createdKnowledge)
	require.Equal(t, "stored/"+knowledge.ID, repo.createdKnowledge.FilePath)
	require.Equal(t, 1, task.calls)
}

// Datasource sync deletes the previous knowledge for an external_id before
// calling CreateKnowledgeFromFile. Early JSON rejection here would leave a
// gap (old gone, nothing created). Malformed .json must still create a row
// and fail later in async parse — HTTP upload rejects via the handler instead.
func TestCreateKnowledgeFromFileAcceptsInvalidJSONForAsyncParse(t *testing.T) {
	t.Parallel()

	repo := &createKnowledgeFileRepoStub{}
	fileSvc := &createKnowledgeFileServiceStub{}
	task := &createKnowledgeTaskEnqueuerStub{}
	svc := &knowledgeService{
		repo:      repo,
		kbService: &createKnowledgeFileKBServiceStub{kb: &types.KnowledgeBase{ID: "kb-1"}},
		fileSvc:   fileSvc,
		task:      task,
	}

	knowledge, err := svc.CreateKnowledgeFromFile(
		newCreateKnowledgeFileContext(),
		"kb-1",
		newMultipartFileHeader(t, "bad.json", "{\n// comment\n\"a\": 1\n}"),
		map[string]string{"datasource_id": "ds-1", "external_id": "ext-1"},
		nil,
		"bad.json",
		nil,
		"notion",
		nil,
	)

	require.NoError(t, err)
	require.NotNil(t, knowledge)
	require.Equal(t, 1, repo.createCalls)
	require.Equal(t, 1, task.calls)
}

func TestCreateKnowledgeFromImageFallsBackWhenLegacyStorageConfigIsIncomplete(t *testing.T) {
	t.Parallel()

	repo := &createKnowledgeFileRepoStub{}
	fileSvc := &createKnowledgeFileServiceStub{}
	task := &createKnowledgeTaskEnqueuerStub{}
	kb := &types.KnowledgeBase{
		ID:        "kb-1",
		VLMConfig: types.VLMConfig{Enabled: true, ModelID: "vlm-1"},
	}
	kb.SetStorageProvider("cos")
	svc := &knowledgeService{
		repo:      repo,
		kbService: &createKnowledgeFileKBServiceStub{kb: kb},
		fileSvc:   fileSvc,
		task:      task,
	}
	ctx := context.WithValue(newCreateKnowledgeFileContext(), types.TenantInfoContextKey, &types.Tenant{
		StorageEngineConfig: &types.StorageEngineConfig{
			DefaultProvider: "cos",
			COS:             &types.COSEngineConfig{SecretID: "incomplete"},
		},
	})

	knowledge, err := svc.CreateKnowledgeFromFile(
		ctx,
		"kb-1",
		newMultipartFileHeader(t, "image.png", "image bytes"),
		nil,
		nil,
		"",
		nil,
		"",
		nil,
	)

	require.NoError(t, err)
	require.NotNil(t, knowledge)
	require.Equal(t, 1, fileSvc.saveCalls)
	require.Equal(t, 1, repo.createCalls)
	require.Equal(t, 1, task.calls)
}

func TestCreateKnowledgeFromFileDeletesStoredFileWhenCreateFails(t *testing.T) {
	t.Parallel()

	repo := &createKnowledgeFileRepoStub{createErr: errors.New("database unavailable")}
	fileSvc := &createKnowledgeFileServiceStub{}
	svc := &knowledgeService{
		repo:      repo,
		kbService: &createKnowledgeFileKBServiceStub{kb: &types.KnowledgeBase{ID: "kb-1"}},
		fileSvc:   fileSvc,
	}

	knowledge, err := svc.CreateKnowledgeFromFile(
		newCreateKnowledgeFileContext(),
		"kb-1",
		newMultipartFileHeader(t, "doc.txt", "hello"),
		nil,
		nil,
		"",
		nil,
		"",
		nil,
	)

	require.EqualError(t, err, "database unavailable")
	require.Nil(t, knowledge)
	require.Equal(t, 1, fileSvc.saveCalls)
	require.Equal(t, 1, repo.createCalls)
	require.Equal(t, 1, fileSvc.deleteCalls)
	require.Equal(t, "stored/"+fileSvc.savedWithKnowledgeID, fileSvc.deletedPath)
}

func TestCreateKnowledgeFromFile_PersistsProcessOverrides(t *testing.T) {
	t.Parallel()

	repo := &createKnowledgeFileRepoStub{}
	fileSvc := &createKnowledgeFileServiceStub{}
	task := &createKnowledgeTaskEnqueuerStub{}
	svc := &knowledgeService{
		repo:      repo,
		kbService: &createKnowledgeFileKBServiceStub{kb: &types.KnowledgeBase{ID: "kb-1"}},
		fileSvc:   fileSvc,
		task:      task,
	}

	chunkSize := 512
	overrides := &types.KnowledgeProcessOverrides{
		ChunkingConfig: &types.ChunkingConfig{ChunkSize: chunkSize},
		SummaryEnabled: processConfigBoolPtr(false),
	}

	knowledge, err := svc.CreateKnowledgeFromFile(
		newCreateKnowledgeFileContext(),
		"kb-1",
		newMultipartFileHeader(t, "doc.txt", "hello"),
		map[string]string{"source": "test"},
		nil,
		"",
		nil,
		"",
		overrides,
	)

	require.NoError(t, err)
	require.NotNil(t, knowledge)
	require.Equal(t, 1, repo.createCalls)
	require.NotNil(t, repo.createdKnowledge)

	parsed, err := repo.createdKnowledge.ProcessOverrides()
	require.NoError(t, err)
	require.NotNil(t, parsed)
	require.NotNil(t, parsed.SummaryEnabled)
	require.False(t, *parsed.SummaryEnabled)
	require.NotNil(t, parsed.ChunkingConfig)
	require.Equal(t, chunkSize, parsed.ChunkingConfig.ChunkSize)

	metadataMap, err := repo.createdKnowledge.Metadata.Map()
	require.NoError(t, err)
	require.Equal(t, "test", metadataMap["source"])
}

func newCreateKnowledgeFileContext() context.Context {
	ctx := context.WithValue(context.Background(), types.TenantIDContextKey, uint64(1))
	ctx = context.WithValue(ctx, types.TenantInfoContextKey, &types.Tenant{})
	return ctx
}

func TestCreateKnowledgeFromFileContributorWriteGrant(t *testing.T) {
	for _, tc := range []struct {
		name     string
		role     types.TenantRole
		grant    types.OrgMemberRole
		personal bool
		private  bool
		allowed  bool
	}{
		{"noncreator contributor", types.TenantRoleContributor, types.OrgRoleEditor, false, false, true},
		{"no grant", types.TenantRoleContributor, "", false, false, false},
		{"read grant", types.TenantRoleContributor, types.OrgRoleViewer, false, false, false},
		{"viewer", types.TenantRoleViewer, types.OrgRoleEditor, false, false, false},
		{"changed private binding", types.TenantRoleAdmin, types.OrgRoleEditor, false, true, false},
		{"personal MCP nonowner", types.TenantRoleContributor, types.OrgRoleEditor, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kb := &types.KnowledgeBase{ID: "kb-1", TenantID: 1, Type: "document", CreatorID: "someone-else"}
			caller := types.Caller{TenantID: 1, UserID: "contributor", Role: tc.role}
			ctx := types.WithCaller(newCreateKnowledgeFileContext(), caller)
			if tc.grant.IsValid() {
				grant, err := access.ResolveKB(ctx, access.KBRequest{Caller: caller}, kb, tc.grant, nil, nil)
				require.NoError(t, err)
				ctx = grant.Context(ctx)
			}
			if tc.private {
				kb.PrivateOwnerID = "someone-else"
			}
			if tc.personal {
				ctx = types.WithTenantAPIKeyScope(ctx, types.TenantAPIKeyScope{
					ScopeType: types.APIKeyScopeUserMCP, Capabilities: types.StringArray{"retrieve", "add_content"},
				})
			}
			repo := &createKnowledgeFileRepoStub{}
			files := &createKnowledgeFileServiceStub{}
			queue := &createKnowledgeTaskEnqueuerStub{}
			svc := &knowledgeService{
				repo: repo, kbService: &createKnowledgeFileKBServiceStub{kb: kb}, fileSvc: files, task: queue,
			}
			row, err := svc.CreateKnowledgeFromFile(
				ctx, kb.ID, newMultipartFileHeader(t, "contribution.md", "# Contribution"),
				nil, nil, "", nil, types.ChannelWeb, nil)
			if tc.allowed {
				require.NoError(t, err)
				require.NotNil(t, row)
				require.Equal(t, 1, files.saveCalls)
				require.Equal(t, 1, repo.createCalls)
				require.Equal(t, 1, queue.calls)
				require.Equal(t, caller, repo.createCaller)
			} else {
				require.ErrorIs(t, err, access.ErrForbidden)
				require.Nil(t, row)
				require.Zero(t, files.saveCalls)
				require.Zero(t, repo.createCalls)
				require.Zero(t, queue.calls)
			}
		})
	}
}

func newMultipartFileHeader(t *testing.T, filename string, content string) *multipart.FileHeader {
	t.Helper()

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", filename)
	require.NoError(t, err)
	_, err = part.Write([]byte(content))
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	req := httptest.NewRequest("POST", "/", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	require.NoError(t, req.ParseMultipartForm(1024))
	t.Cleanup(func() { _ = req.MultipartForm.RemoveAll() })
	return req.MultipartForm.File["file"][0]
}
