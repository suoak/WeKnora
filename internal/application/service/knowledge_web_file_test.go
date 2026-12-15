package service

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type webFileDocumentRepo struct {
	interfaces.KnowledgeRepository
	row *types.Knowledge
}

func (r webFileDocumentRepo) GetKnowledgeByID(_ context.Context, tenant uint64, id string) (*types.Knowledge, error) {
	if r.row == nil || r.row.ID != id || r.row.TenantID != tenant {
		return nil, access.ErrNotFound
	}
	row := *r.row
	return &row, nil
}

type webFileTenantRepo struct{ interfaces.TenantRepository }

type webFileKBLookup struct{ *webQAKBs }

func (k webFileKBLookup) GetKnowledgeBaseByID(ctx context.Context, id string) (*types.KnowledgeBase, error) {
	return k.GetKnowledgeBaseByIDOnly(ctx, id)
}

func (webFileTenantRepo) GetTenantByID(_ context.Context, id uint64) (*types.Tenant, error) {
	return &types.Tenant{ID: id, Status: "active"}, nil
}

type webFileStorage struct {
	interfaces.FileService
	ctx   context.Context
	reads int
}

type webFileResolver struct {
	interfaces.StorageBackendResolver
	file interfaces.FileService
	err  error
}

func (r webFileResolver) ResolveFileService(context.Context, *types.Tenant, string, string, string) (
	interfaces.FileService, string, error,
) {
	return r.file, "local", r.err
}

func (f *webFileStorage) GetFile(ctx context.Context, _ string) (io.ReadCloser, error) {
	f.ctx = ctx
	f.reads++
	return io.NopCloser(strings.NewReader("source bytes")), nil
}

func TestWebKnowledgeFileUsesSourceStorageTenantAndLiveProof(t *testing.T) {
	ctx, session, req, kbs, user := webQAFixture(t, &types.KnowledgeScope{
		Mode: types.KnowledgeScopeModeAllAccessibleWorkspaces,
	})
	doc := &types.Knowledge{
		ID: "b-file", KnowledgeBaseID: "b", TenantID: 2,
		Type: "file", FileName: "source.pdf", FilePath: "local://2/uploads/source.pdf",
	}
	session.knowledgeService.(*webQADocuments).rows[doc.ID] = doc
	scoped, err := session.prepareWebKnowledgeQA(ctx, req)
	require.NoError(t, err)
	scoped = types.WithExecutionTenant(scoped, 2)
	scoped = context.WithValue(scoped, types.TenantInfoContextKey, &types.Tenant{ID: 1})
	storage := &webFileStorage{}
	service := &knowledgeService{
		repo: webFileDocumentRepo{row: doc}, kbService: webFileKBLookup{kbs},
		tenantRepo: webFileTenantRepo{}, fileSvc: storage, storageResolver: webFileResolver{file: storage},
	}
	file, name, err := service.GetKnowledgeFile(scoped, doc.ID)
	require.NoError(t, err)
	require.Equal(t, doc.FileName, name)
	require.NoError(t, file.Close())
	require.Equal(t, uint64(2), storage.ctx.Value(types.TenantInfoContextKey).(*types.Tenant).ID)
	require.Equal(t, uint64(1), types.CallerFromContext(storage.ctx).TenantID)
	require.Equal(t, uint64(1), scoped.Value(types.TenantInfoContextKey).(*types.Tenant).ID,
		"source storage metadata stays local to file access")
	doc.FilePath = "local://4/uploads/unrelated.pdf"
	_, _, err = service.GetKnowledgeFile(scoped, doc.ID)
	require.ErrorIs(t, err, access.ErrForbidden)
	require.Equal(t, 1, storage.reads, "document identity cannot authorize another owner's storage path")
	doc.FilePath = "local://2/uploads/source.pdf"
	service.storageResolver = webFileResolver{file: storage, err: errors.New("owner backend unavailable")}
	_, _, err = service.GetKnowledgeFile(scoped, doc.ID)
	require.ErrorIs(t, err, access.ErrForbidden)
	require.Equal(t, 1, storage.reads, "backend failure must not fall back to the process-wide file service")
	service.storageResolver = webFileResolver{file: storage}
	user.IsActive = false
	_, _, err = service.GetKnowledgeFile(scoped, doc.ID)
	require.Error(t, err)
	require.Equal(t, 1, storage.reads, "revoked users fail before storage opens")
	user.IsActive = true
	service.documentACL = NewDocumentReadPolicy(true, nil)
	_, _, err = service.GetKnowledgeFile(scoped, doc.ID)
	require.ErrorIs(t, err, access.ErrForbidden, "existing uncertified document-resource HOLD is preserved")
	require.Equal(t, 1, storage.reads)
}
