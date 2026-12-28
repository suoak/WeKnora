package service

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"io"
	"mime/multipart"
	"os"
	"path/filepath"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type pinnedInputReader struct {
	interfaces.DocumentReader
	calls   int
	content []byte
}

// An unregistered engine routes only to the injected reader in both ordinary
// and anydoc builds. Selecting anydoc would instantiate a real local parser.
const pinnedSyntheticEngine = "synthetic-pinned-reader"

func (r *pinnedInputReader) Read(_ context.Context, req *types.ReadRequest) (*types.ReadResult, error) {
	r.calls++
	r.content = append([]byte(nil), req.FileContent...)
	return &types.ReadResult{MarkdownContent: "synthetic parsed content"}, nil
}

type pinnedInputFiles struct {
	interfaces.FileService
	path string
	gets int
}

func (f *pinnedInputFiles) GetFile(context.Context, string) (io.ReadCloser, error) {
	f.gets++
	return os.Open(f.path)
}

func pinnedSourceFixture(t *testing.T) (*knowledgeService, *types.Knowledge, *types.KnowledgeBase, string) {
	t.Helper()
	f := documentaccess.New(t)
	backend := types.StorageBackend{
		ID: "pin-backend", TenantID: 1, Name: "synthetic", Provider: "local",
		Status: types.StorageBackendStatusActive,
	}
	require.NoError(t, f.DB.Create(&backend).Error)
	body := []byte("original input")
	digest := md5.Sum(body)
	k := &types.Knowledge{
		ID: "pin-doc", TenantID: 1, KnowledgeBaseID: "pin-kb", Type: "file", Channel: "web",
		FileName: "source.txt", FileType: "txt", FileSize: int64(len(body)),
		FileHash: hex.EncodeToString(digest[:]),
		FilePath: types.BuildStorageBackendPath(backend.ID, "local://1/pin-doc/source.txt"),
	}
	base := t.TempDir()
	t.Setenv("LOCAL_STORAGE_BASE_DIR", base)
	path := filepath.Join(base, "1", k.ID, k.FileName)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, body, 0o600))
	s := &knowledgeService{storageResolver: NewStorageBackendService(repository.
		NewStorageBackendRepository(f.DB), f.DB)}
	return s, k, &types.KnowledgeBase{ID: k.KnowledgeBaseID, TenantID: 1}, path
}

// The optional adapter lets the identical test compile against 65: there it
// deliberately has no byte snapshot and convert reopens the changed path.
// Both versions execute the real source validator and real convert/DocReader.
func TestReparseVerifiedInputSurvivesPathReplacement(t *testing.T) {
	for _, mode := range []string{"unchanged", "renamed", "same_inode"} {
		t.Run(mode, func(t *testing.T) {
			s, k, kb, path := pinnedSourceFixture(t)
			original, err := os.Open(path)
			require.NoError(t, err)
			defer func() { assert.NoError(t, original.Close()) }()
			before, err := original.Stat()
			require.NoError(t, err)
			reader := &pinnedInputReader{}
			files := &pinnedInputFiles{path: path}
			s.documentReader = reader
			s.fileSvc = files
			require.Same(t, reader, s.resolveDocReader(context.Background(), pinnedSyntheticEngine, "txt", false, nil))
			payload := types.DocumentProcessPayload{
				TenantID: 1, KnowledgeID: k.ID, KnowledgeBaseID: k.KnowledgeBaseID,
				FilePath: k.FilePath, FileName: k.FileName, FileType: "txt", ReparseCleanupID: "pin-run", Attempt: 1,
			}
			eff := types.EffectiveProcessConfig{ChunkingConfig: types.ChunkingConfig{
				ParserEngineRules: []types.ParserEngineRule{
					{FileTypes: []string{"txt"}, Engine: pinnedSyntheticEngine},
				},
			}}
			var convertErr error
			verified := false
			err = s.withReparseOriginal(context.Background(), k, func(proof string) error {
				verified = true
				run := &types.KnowledgeReparseCleanup{
					ID: payload.ReparseCleanupID, Owner: "prepare-owner",
					ActorID: "synthetic", TenantID: 1, KnowledgeID: k.ID, KnowledgeBaseID: k.KnowledgeBaseID,
					LifecycleVersion: 1, SourceProof: proof,
				}
				ctx := types.WithReparseDocumentClaim(types.WithReparseCleanupOwner(context.Background(), run), run.ID,
					"claim-token")
				if pin, ok := interface{}(s).(interface {
					captureReparseInput(context.Context, *types.Knowledge, types.DocumentProcessPayload, string,
						io.ReadSeeker) (context.Context, error)
				}); ok {
					var err error
					ctx, err = pin.captureReparseInput(ctx, k, payload, proof, original)
					require.NoError(t, err)
				}
				if mode == "renamed" {
					require.NoError(t, os.Rename(path, path+".retained"))
					require.NoError(t, os.WriteFile(path, []byte("replaced input"), 0o600))
				}
				if mode == "same_inode" {
					require.NoError(t, os.WriteFile(path, []byte("replaced input"), 0o600))
					require.NoError(t, os.Chtimes(path, before.ModTime(), before.ModTime()))
				}
				_, convertErr = s.convert(ctx, payload, kb, k, eff, false)
				return convertErr
			})
			t.Logf("mode=%s validator_hit=%t parser_calls=%d legacy_gets=%d input_matches=%t"+
				" convert_error=%v enclosing_error=%v", mode, verified, reader.calls, files.gets,
				string(reader.content) == "original input", convertErr, err)
			require.True(t, verified)
			require.NoError(t, convertErr)
			require.Equal(t, 1, reader.calls)
			require.Equal(t, "original input", string(reader.content),
				"DocReader must receive the verified bytes, never a reopened replacement")
			if mode != "unchanged" {
				require.Zero(t, files.gets)
			}
			if mode == "renamed" {
				require.ErrorIs(t, err, types.ErrReparseCleanupReview)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestReparseInputCannotFallBackWithoutSnapshot(t *testing.T) {
	s, k, kb, path := pinnedSourceFixture(t)
	reader := &pinnedInputReader{}
	files := &pinnedInputFiles{path: path}
	s.documentReader = reader
	s.fileSvc = files
	require.Same(t, reader, s.resolveDocReader(context.Background(), pinnedSyntheticEngine, "txt", false, nil))
	payload := types.DocumentProcessPayload{
		TenantID: 1, KnowledgeID: k.ID, KnowledgeBaseID: k.KnowledgeBaseID,
		FilePath: k.FilePath, FileName: k.FileName, FileType: "txt", ReparseCleanupID: "pin-run",
	}
	eff := types.EffectiveProcessConfig{ChunkingConfig: types.ChunkingConfig{
		ParserEngineRules: []types.ParserEngineRule{
			{FileTypes: []string{"txt"}, Engine: pinnedSyntheticEngine},
		},
	}}
	_, err := s.convert(context.Background(), payload, kb, k, eff, false)
	t.Logf("parser_calls=%d legacy_gets=%d error=%v", reader.calls, files.gets, err)
	require.ErrorIs(t, err, types.ErrReparseCleanupReview)
	require.Zero(t, reader.calls)
	require.Zero(t, files.gets)
}

type pinnedReadyRepo struct {
	interfaces.KnowledgeRepository
	row *types.Knowledge
}

func (r pinnedReadyRepo) GetKnowledgeByID(context.Context, uint64, string) (*types.Knowledge, error) {
	snapshot := *r.row
	return &snapshot, nil
}

type pinnedReadyStore struct {
	interfaces.ReparseCleanupRepository
	transitions int
}

func (s *pinnedReadyStore) TransitionReparseDispatch(
	context.Context,
	*types.KnowledgeReparseCleanup,
	string,
	string,
) error {
	s.transitions++
	return nil
}

type pinnedReadyQueue struct{ sends int }

func (q *pinnedReadyQueue) Enqueue(task *asynq.Task, _ ...asynq.Option) (*asynq.TaskInfo, error) {
	q.sends++
	return &asynq.TaskInfo{ID: "pin-task", Queue: types.QueueDefault, Type: task.Type(), Payload: task.Payload()}, nil
}

func (*pinnedReadyQueue) GetTaskInfo(string, string) (*asynq.TaskInfo, error) {
	return nil, errors.New("unexpected transport lookup for ready")
}

func TestReparseReadyRechecksActualSource(t *testing.T) {
	for _, mode := range []string{"unchanged", "missing", "changed"} {
		t.Run(mode, func(t *testing.T) {
			s, k, _, path := pinnedSourceFixture(t)
			var proof string
			require.NoError(t, s.
				withReparseOriginal(context.Background(), k, func(p string) error { proof = p; return nil }))
			if mode == "missing" {
				require.NoError(t, os.Remove(path))
			}
			if mode == "changed" {
				require.NoError(t, os.WriteFile(path, []byte("replaced input"), 0o600))
			}
			s.repo = pinnedReadyRepo{row: k}
			queue := &pinnedReadyQueue{}
			s.task = queue
			store := &pinnedReadyStore{}
			run := &types.KnowledgeReparseCleanup{
				ID: "pin-run", Owner: "owner", ActorID: "synthetic", TenantID: 1,
				KnowledgeID: k.ID, KnowledgeBaseID: k.KnowledgeBaseID, LifecycleVersion: 1, SourceProof: proof,
				State: "accounted", DispatchState: "ready", ExecutionState: "unclaimed", TaskID: "pin-task",
				TaskQueue: types.QueueDefault, TaskPayload: []byte(`{}`),
			}
			err := s.dispatchReparse(context.Background(), store, queue, run)
			t.Logf("mode=%s transitions=%d enqueues=%d error=%v", mode, store.transitions, queue.sends, err)
			if mode == "unchanged" {
				require.NoError(t, err)
				require.Equal(t, 2, store.transitions)
				require.Equal(t, 1, queue.sends)
			} else {
				require.ErrorIs(t, err, types.ErrReparseCleanupReview)
				require.Zero(t, store.transitions)
				require.Zero(t, queue.sends)
			}
		})
	}
}

type replacementSaveWindowRepo struct {
	interfaces.KnowledgeRepository
	blocked       bool
	checks        int
	protocol      pinnedReparseProtocolReader
	protocolCalls int
}

type pinnedReparseProtocolReader interface {
	LoadPersonalReparseMetadata(context.Context, string) (*repository.PersonalReparseMetadata, error)
}

func (r *replacementSaveWindowRepo) LoadPersonalReparseMetadata(
	ctx context.Context,
	id string,
) (*repository.PersonalReparseMetadata, error) {
	r.protocolCalls++
	return r.protocol.LoadPersonalReparseMetadata(ctx, id)
}

func (r *replacementSaveWindowRepo) CheckReparseReplacement(context.Context, *types.Knowledge) error {
	r.checks++
	if r.blocked {
		return types.ErrReparseCleanupReview
	}
	return nil
}

type replacementSaveWindowFiles struct {
	*replaceFileStore
	after func()
}

func (f *replacementSaveWindowFiles) SaveFile(
	ctx context.Context,
	file *multipart.FileHeader,
	tenant uint64,
	kid string,
) (string, error) {
	path, err := f.replaceFileStore.SaveFile(ctx, file, tenant, kid)
	if err == nil {
		f.after()
	}
	return path, err
}

func TestReplaceRechecksAfterSourceSave(t *testing.T) {
	h := newReplaceFileHarness(t)
	fixture := documentaccess.New(t)
	require.NoError(t, fixture.DB.Create(&types.Tenant{ID: h.original.TenantID, Name: "synthetic-replace"}).Error)
	require.NoError(t, fixture.DB.Create(&types.KnowledgeBase{
		ID:       h.original.KnowledgeBaseID,
		TenantID: h.original.TenantID, Name: "synthetic-replace",
	}).Error)
	persisted := h.original
	require.NoError(t, fixture.DB.Create(&persisted).Error)
	protocol, ok := repository.NewKnowledgeRepository(fixture.DB).(pinnedReparseProtocolReader)
	require.True(t, ok)
	metadata, err := protocol.LoadPersonalReparseMetadata(h.ctx, h.original.ID)
	require.NoError(t, err, "fixture must provide the real protocol tables and projection")
	require.NotNil(t, metadata)
	require.Empty(t, metadata.ID, "ordinary source must not be admitted by a forged protocol projection")
	guard := &replacementSaveWindowRepo{KnowledgeRepository: h.repo, protocol: protocol}
	h.svc.repo = guard
	h.svc.fileSvc = &replacementSaveWindowFiles{replaceFileStore: h.store, after: func() { guard.blocked = true }}
	_, err = h.replace(t, "new replacement", "next.md", nil)
	t.Logf("protocol_calls=%d checks=%d saves=%d events=%v error=%v", guard.protocolCalls, guard.checks, h.store.saved,
		h.events, err)
	require.ErrorIs(t, err, types.ErrReparseCleanupReview)
	require.Equal(t, 1, guard.protocolCalls)
	require.Equal(t, 2, guard.checks)
	require.Equal(t, 1, h.store.saved)
	require.Equal(t, h.original, h.repo.row)
	require.Empty(t, h.tasks.payloads)
	require.NotContains(t, h.events, "dequeue:"+h.original.ID)
	require.NotContains(t, h.store.deleted, h.original.FilePath)
}
