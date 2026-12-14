package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	filesvc "github.com/Tencent/WeKnora/internal/application/service/file"
	"github.com/Tencent/WeKnora/internal/assetlifecycle"
	"github.com/Tencent/WeKnora/internal/assetlifecycle/recycle"
	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func assetBusinessFixture(t *testing.T) (*AssetLifecycleService, context.Context, string,
	interfaces.FileService, *types.Knowledge,
) {
	t.Helper()
	f := documentaccess.New(t)
	db, err := types.EnableAssetLifecycleGuards(f.DB)
	require.NoError(t, err)
	require.NoError(t, db.Exec(`UPDATE tenant_members SET role='contributor' WHERE user_id='A' AND tenant_id=1`).Error)
	require.NoError(t, db.Exec(`INSERT INTO knowledge_bases
(id,tenant_id,name,type,embedding_model_id,summary_model_id)
VALUES('asset-kb',1,'Asset business fixture','document','','')`).Error)
	backend := &types.StorageBackend{
		ID: "asset-backend", TenantID: 1, Name: "Fixture local", Provider: "local",
		Status: types.StorageBackendStatusActive, Source: types.StorageBackendSourceUser, LegacyAlias: true,
	}
	require.NoError(t, db.Create(backend).Error)
	base := t.TempDir()
	t.Setenv("LOCAL_STORAGE_BASE_DIR", base)
	catalog := NewResourceCatalog(repository.NewResourceRepository(db))
	physical := filesvc.NewLocalFileService(base, "")
	storage := filesvc.NewResourceCatalogFileService(filesvc.NewBackendScopedFileService(backend.ID, physical), catalog)
	ctx := types.WithPrincipal(types.WithCaller(context.Background(), types.Caller{
		UserID: "A", TenantID: 1, Role: types.TenantRoleViewer,
	}), types.Principal{Type: types.PrincipalWebUser, ID: "A"})
	ctx = types.WithExecutionTenant(context.WithValue(ctx, types.UserIDContextKey, "A"), 1)
	content := []byte("# ORIGINAL ASSET\nStable source bytes, attachments and document identity.\n")
	reference, err := storage.SaveBytes(ctx, content, 1, "original.md", false)
	require.NoError(t, err)
	digest := sha256.Sum256(content)
	row := &types.Knowledge{
		ID: "asset-document", TenantID: 1, KnowledgeBaseID: "asset-kb",
		Type: "file", Title: "Original asset", Channel: "web", FileName: "original.md", FileType: "md",
		FolderPath: "team/specs", FilePath: reference, FileSize: int64(len(content)),
		FileHash: hex.EncodeToString(digest[:]), ParseStatus: types.ParseStatusCompleted, EnableStatus: "enabled",
		Metadata: types.JSON(`{"submitted_by":"A"}`), UpdatedAt: time.Now().UTC(),
	}
	require.NoError(t, db.Create(row).Error)
	require.NoError(t, catalog.Bind(ctx, reference, types.ResourceOwnerKnowledge, row.ID,
		types.ResourceRelationSourceFile))
	require.NoError(t, db.Create(&types.Chunk{
		ID: "asset-chunk", TenantID: 1, KnowledgeBaseID: "asset-kb",
		KnowledgeID: row.ID, ChunkType: types.ChunkTypeText, Content: string(content), Status: 2,
		IndexStatus: "ready", IsEnabled: true,
	}).Error)
	tag := types.KnowledgeTag{ID: "asset-tag", TenantID: 1, KnowledgeBaseID: "asset-kb", Name: "Original tag"}
	require.NoError(t, db.Create(&tag).Error)
	require.NoError(t, db.Create(&types.KnowledgeTagRelation{KnowledgeID: row.ID, TagID: tag.ID}).Error)
	loader := NewAssetResourceAccessLoader(db, repository.NewTenantAPIKeyRepository(db), nil, nil,
		NewDocumentReadPolicy(false, nil), nil)
	s := NewAssetLifecycleService(db, loader, repository.NewTenantRepository(db), nil, nil)
	return s, ctx, hex.EncodeToString(digest[:]), physical, row
}

func TestAssetBusinessTrashRestorePreservesOriginalBytesAndCurrentPermissions(t *testing.T) {
	s, ctx, hash, physical, original := assetBusinessFixture(t)
	catalog := NewResourceCatalog(repository.NewResourceRepository(s.db))
	resource, err := catalog.Resolve(ctx, original.FilePath)
	require.NoError(t, err)
	readHash := func() string {
		reader, err := physical.GetFile(ctx, resource.PhysicalPath)
		require.NoError(t, err)
		defer func() { require.NoError(t, reader.Close()) }()
		content, err := io.ReadAll(reader)
		require.NoError(t, err)
		digest := sha256.Sum256(content)
		return hex.EncodeToString(digest[:])
	}
	require.Equal(t, hash, readHash())
	deleted, err := s.Trash(ctx, AssetTrashRequest{IDs: []string{original.ID}, OperationID: "trash-business"})
	require.NoError(t, err)
	require.Len(t, deleted, 1)
	require.Equal(t, assetlifecycle.Trashed, deleted[0].State)
	require.Equal(t, hash, readHash())
	var invisible types.Knowledge
	require.ErrorIs(t, s.db.First(&invisible, "id=?", original.ID).Error, gorm.ErrRecordNotFound)
	require.ErrorIs(t, types.CheckAssetDocumentRead(s.db, original.ID, original.KnowledgeBaseID),
		types.ErrAssetNotVisible)
	page, err := s.List(ctx, AssetRecycleQuery{Scope: "mine"})
	require.NoError(t, err)
	require.EqualValues(t, 1, page.Total)
	require.True(t, page.Items[0].CanRestore)
	repeated, err := s.Trash(ctx, AssetTrashRequest{IDs: []string{original.ID}, OperationID: "trash-business"})
	require.NoError(t, err)
	require.Equal(t, deleted, repeated)
	var audit []types.AuditLog
	require.NoError(t, s.db.Where("action=?", types.AuditActionKnowledgeTrashed).Find(&audit).Error)
	require.Len(t, audit, 1, "an idempotent retry cannot duplicate the governance audit")
	require.Equal(t, "A", audit[0].ActorUserID)
	require.Equal(t, "contributor", audit[0].ActorRole, "audit uses the current role, not the stale Context role")
	// A revoked Editor cannot use the historical deletion permission snapshot.
	require.NoError(t, s.db.Exec("UPDATE tenant_members SET role='viewer' WHERE user_id='A' AND tenant_id=1").Error)
	_, err = s.Restore(ctx, AssetRestoreRequest{
		RecordIDs: []string{deleted[0].RecordID}, OperationID: "restore-business",
	})
	require.ErrorIs(t, err, access.ErrForbidden)
	require.Equal(t, hash, readHash())
	require.NoError(t, s.db.Exec("UPDATE tenant_members SET role=? WHERE user_id=? AND tenant_id=?",
		"contributor", "A", 1).Error)
	restored, err := s.Restore(ctx, AssetRestoreRequest{
		RecordIDs:   []string{deleted[0].RecordID},
		OperationID: "restore-business", ExpectedVersions: map[string]int64{deleted[0].RecordID: 1},
	})
	require.NoError(t, err)
	require.Equal(t, assetlifecycle.Active, restored[0].State)
	require.EqualValues(t, 3, restored[0].Version)
	require.Equal(t, hash, readHash())
	var current types.Knowledge
	require.NoError(t, s.db.First(&current, "id=?", original.ID).Error)
	require.Equal(t, original.ID, current.ID)
	require.Equal(t, original.FilePath, current.FilePath)
	require.Equal(t, original.FolderPath, current.FolderPath)
	require.Equal(t, string(original.Metadata), string(current.Metadata))
	var tags int64
	require.NoError(t, s.db.Model(&types.KnowledgeTagRelation{}).
		Where("knowledge_id=?", original.ID).Count(&tags).Error)
	require.EqualValues(t, 1, tags)
	page, err = s.List(ctx, AssetRecycleQuery{Scope: "mine"})
	require.NoError(t, err)
	require.Zero(t, page.Total)
	var retained int64
	require.NoError(t, s.db.Model(&types.ResourceBinding{}).
		Where("owner_type='knowledge_asset'").Count(&retained).Error)
	require.Positive(t, retained, "restoration cannot authorize permanent destruction")
	require.NoError(t, s.db.Where("action=?", types.AuditActionKnowledgeRestored).Find(&audit).Error)
	require.Len(t, audit, 1)
}

func TestAssetBusinessAuditFailureRollsBackTrash(t *testing.T) {
	s, ctx, _, _, original := assetBusinessFixture(t)
	require.NoError(t, s.db.Exec("DROP TABLE audit_logs").Error) // Owned synthetic database only.
	_, err := s.Trash(ctx, AssetTrashRequest{IDs: []string{original.ID}, OperationID: "audit-failure"})
	require.Error(t, err)
	var records int64
	require.NoError(t, s.db.Model(&recycle.TrashRecord{}).Count(&records).Error)
	require.Zero(t, records)
	require.NoError(t, types.CheckAssetDocumentRead(s.db, original.ID, original.KnowledgeBaseID))
}

func TestAssetBusinessRevokedEditorCannotListOrReplayFormerTrash(t *testing.T) {
	s, ctx, _, _, original := assetBusinessFixture(t)
	request := AssetTrashRequest{IDs: []string{original.ID}, OperationID: "viewer-replay"}
	_, err := s.Trash(ctx, request)
	require.NoError(t, err)
	require.NoError(t, s.db.Exec("UPDATE tenant_members SET role='viewer' WHERE user_id='A' AND tenant_id=1").Error)
	page, err := s.List(ctx, AssetRecycleQuery{Scope: "mine"})
	require.NoError(t, err)
	require.Zero(t, page.Total)
	_, err = s.Trash(ctx, request)
	require.ErrorIs(t, err, access.ErrForbidden)
}

func TestAssetBusinessBatchAuthorizationDoesNotPartiallyTrash(t *testing.T) {
	s, ctx, _, _, original := assetBusinessFixture(t)
	_, err := s.Trash(ctx, AssetTrashRequest{IDs: []string{original.ID, "missing-document"}, OperationID: "bad-batch"})
	require.Error(t, err)
	var count int64
	require.NoError(t, s.db.Model(&recycle.TrashRecord{}).Count(&count).Error)
	require.Zero(t, count)
	require.NoError(t, types.CheckAssetDocumentRead(s.db, original.ID, original.KnowledgeBaseID))
}

func TestAssetBusinessEnterpriseGovernanceCannotRevealAnotherSpacesMetadata(t *testing.T) {
	s, ctx, _, _, original := assetBusinessFixture(t)
	_, err := s.Trash(ctx, AssetTrashRequest{IDs: []string{original.ID}, Reason: "private actor reason"})
	require.NoError(t, err)
	require.NoError(t, s.db.Exec("UPDATE users SET is_system_admin=true WHERE id='B'").Error)
	governor := types.WithPrincipal(types.WithCaller(context.Background(), types.Caller{
		UserID: "B", TenantID: 99, Role: types.TenantRoleViewer,
	}), types.Principal{Type: types.PrincipalWebUser, ID: "B"})
	page, err := s.List(governor, AssetRecycleQuery{Scope: "enterprise", KBID: original.KnowledgeBaseID})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.True(t, page.Items[0].MetadataRedacted)
	require.Empty(t, page.Items[0].Title)
	require.Empty(t, page.Items[0].ActorID)
	require.Empty(t, page.Items[0].Reason)
	require.True(t, page.Items[0].CanRestore, "governance restore is independent of body read")
	searched, err := s.List(governor, AssetRecycleQuery{
		Scope: "enterprise", KBID: original.KnowledgeBaseID, Search: original.Title,
	})
	require.NoError(t, err)
	require.Zero(t, searched.Total, "search/count cannot turn governance into a title oracle")
	_, err = s.Restore(governor, AssetRestoreRequest{RecordIDs: []string{page.Items[0].ID}})
	require.NoError(t, err)
	_, err = access.NewResourceAuthorizer(s.access).AuthorizeBatch(governor, types.ResourceRead,
		[]access.ResourceRef{{TenantID: original.TenantID, KBID: original.KnowledgeBaseID, KnowledgeID: original.ID}})
	require.ErrorIs(t, err, access.ErrForbidden, "restoring the original audience cannot create governor body access")
}

func TestAssetBusinessRestoreUsesModelSemanticsAcrossWorkerRestart(t *testing.T) {
	for _, changed := range []bool{false, true} {
		name := map[bool]string{false: "timestamp-only-reconcile", true: "embedding-dimension-changed"}[changed]
		t.Run(name, func(t *testing.T) {
			s, ctx, _, _, original := assetBusinessFixture(t)
			model := &types.Model{
				ID: "asset-model", TenantID: 1, Name: "asset-embedding",
				Type: types.ModelTypeEmbedding, Source: "remote", Status: types.ModelStatusActive,
				Parameters: types.ModelParameters{EmbeddingParameters: types.EmbeddingParameters{Dimension: 8}},
			}
			require.NoError(t, s.db.Create(model).Error)
			require.NoError(t, s.db.Model(&types.Knowledge{}).Where("id=?", original.ID).
				Update("embedding_model_id", model.ID).Error)
			require.NoError(t, s.db.Table("knowledge_bases").Where("id=?", original.KnowledgeBaseID).
				Update("embedding_model_id", model.ID).Error)
			trashed, err := s.Trash(ctx, AssetTrashRequest{IDs: []string{original.ID}})
			require.NoError(t, err)
			updates := map[string]any{"updated_at": time.Now().UTC().Add(time.Hour)}
			if changed {
				model.Parameters.EmbeddingParameters.Dimension = 16
				updates["parameters"] = model.Parameters
			}
			require.NoError(t, s.db.Model(&types.Model{}).Where("id=?", model.ID).Updates(updates).Error)
			_, err = s.Restore(ctx, AssetRestoreRequest{RecordIDs: []string{trashed[0].RecordID}})
			if changed {
				require.ErrorIs(t, err, recycle.ErrRebuildRequired)
				require.ErrorIs(t, types.CheckAssetDocumentRead(s.db, original.ID, original.KnowledgeBaseID),
					types.ErrAssetNotVisible)
			} else {
				require.NoError(t, err,
					"restarting a Worker with unchanged model configuration must not require reparse")
			}
		})
	}
}

func TestAssetBusinessRestoreNeverPublishesUnfinishedRetainedChunks(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		pending      int
	}{
		{"finalizing-with-slot", types.ParseStatusFinalizing, 1},
		{"finalizing-without-slot", types.ParseStatusFinalizing, 0},
		{"processing-with-chunks", types.ParseStatusProcessing, 0},
		{"failed-with-chunks", types.ParseStatusFailed, 0},
		{"completed-with-outstanding-slot", types.ParseStatusCompleted, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, ctx, _, _, original := assetBusinessFixture(t)
			require.NoError(t, s.db.Model(&types.Knowledge{}).Where("id=?", original.ID).
				Updates(map[string]any{"parse_status": tc.status, "pending_subtasks_count": tc.pending}).Error)
			trashed, err := s.Trash(ctx, AssetTrashRequest{IDs: []string{original.ID}})
			require.NoError(t, err, "unfinished parsing does not prevent recoverable deletion")
			for attempt := 0; attempt < 2; attempt++ {
				_, err := s.Restore(ctx, AssetRestoreRequest{RecordIDs: []string{trashed[0].RecordID}})
				require.ErrorIs(t, err, recycle.ErrRebuildRequired,
					"the existence of old chunks cannot attest a completed parse or index")
				require.ErrorIs(t, types.CheckAssetDocumentRead(s.db, original.ID, original.KnowledgeBaseID),
					types.ErrAssetNotVisible)
				var record recycle.TrashRecord
				require.NoError(t, s.db.Where("id=?", trashed[0].RecordID).Take(&record).Error)
				require.Nil(t, record.RestoredAt, "failed recovery remains retained and retryable")
			}
		})
	}
}

func TestAssetBusinessPersonalKeyUsesLiveCredentialAndCurrentOwner(t *testing.T) {
	s, ctx, _, _, original := assetBusinessFixture(t)
	ctx = types.WithTenantAPIKeyScope(ctx, types.TenantAPIKeyScope{
		KeyID: 1, ScopeType: types.APIKeyScopeUserMCP, Capabilities: types.StringArray{"retrieve"},
	})
	ref := access.ResourceRef{TenantID: 1, KBID: original.KnowledgeBaseID, KnowledgeID: original.ID}
	grant, err := access.NewResourceAuthorizer(s.access).
		AuthorizeBatch(ctx, types.ResourceRead, []access.ResourceRef{ref})
	require.NoError(t, err)
	require.Error(t, grant.RequireResource(ctx, types.ResourceRestore, ref), "read cannot become restore authority")
	require.NoError(t, s.db.Exec("UPDATE tenant_api_keys SET revoked_at=CURRENT_TIMESTAMP WHERE id=1").Error)
	require.Error(t, grant.Require(ctx, types.ResourceRead, []access.ResourceRef{ref}))
	ctx = types.WithTenantAPIKeyScope(ctx, types.TenantAPIKeyScope{
		KeyID: 2, ScopeType: types.APIKeyScopeUserMCP, Capabilities: types.StringArray{"retrieve"},
	})
	_, err = access.NewResourceAuthorizer(s.access).AuthorizeBatch(ctx, types.ResourceRead, []access.ResourceRef{ref})
	require.ErrorIs(t, err, access.ErrUnauthorized, "another user's key cannot authorize the current actor")
}

func TestAssetBusinessLiveLoaderIgnoresStaleRoleAndNeverTurnsGovernanceIntoBodyRead(t *testing.T) {
	s, ctx, _, _, original := assetBusinessFixture(t)
	ref := access.ResourceRef{TenantID: 1, KBID: original.KnowledgeBaseID, KnowledgeID: original.ID}
	authorizer := access.NewResourceAuthorizer(s.access)
	grant, err := authorizer.AuthorizeBatch(ctx, types.ResourceTrash, []access.ResourceRef{ref})
	require.NoError(t, err, "current Contributor role is loaded even when Context still says Viewer")
	require.NoError(t, s.db.Exec("UPDATE tenant_members SET role='viewer' WHERE user_id='A' AND tenant_id=1").Error)
	require.Error(t, grant.Require(ctx, types.ResourceTrash, []access.ResourceRef{ref}))
	require.NoError(t, s.db.Exec("UPDATE users SET is_system_admin=true WHERE id='A'").Error)
	require.NoError(t, s.db.Exec("INSERT INTO feishu_private_kbs(kb_id,owner_id) VALUES('asset-kb','B')").Error)
	_, err = authorizer.AuthorizeBatch(ctx, types.ResourceRead, []access.ResourceRef{ref})
	require.ErrorIs(t, err, access.ErrForbidden)
	_, err = authorizer.AuthorizeBatch(ctx, types.ResourceInspectAsset, []access.ResourceRef{ref})
	require.NoError(t, err)
}
