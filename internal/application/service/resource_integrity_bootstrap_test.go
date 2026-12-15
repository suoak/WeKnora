package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"mime/multipart"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	filesvc "github.com/Tencent/WeKnora/internal/application/service/file"
	"github.com/Tencent/WeKnora/internal/storageurl"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type legacyBootstrapPhysicalFile struct {
	data   string
	reads  int
	onRead func()
}

func (f *legacyBootstrapPhysicalFile) CheckConnectivity(context.Context) error { return nil }
func (f *legacyBootstrapPhysicalFile) SaveFile(context.Context, *multipart.FileHeader, uint64, string) (string, error) {
	return "", nil
}

func (f *legacyBootstrapPhysicalFile) SaveBytes(context.Context, []byte, uint64, string, bool) (string, error) {
	return "", nil
}

func (f *legacyBootstrapPhysicalFile) GetFile(_ context.Context, _ string) (io.ReadCloser, error) {
	f.reads++
	return &legacyBootstrapReadCloser{Reader: strings.NewReader(f.data), onRead: f.onRead}, nil
}

func (f *legacyBootstrapPhysicalFile) GetFileURL(context.Context, string) (string, error) {
	return "", nil
}
func (f *legacyBootstrapPhysicalFile) DeleteFile(context.Context, string) error { return nil }
func (f *legacyBootstrapPhysicalFile) CopyFile(context.Context, string, uint64, string) (string, error) {
	return "", nil
}

type legacyBootstrapReadCloser struct {
	*strings.Reader
	onRead func()
	fired  bool
}

func (r *legacyBootstrapReadCloser) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if !r.fired && r.onRead != nil {
		r.fired = true
		r.onRead()
	}
	return n, err
}

func (r *legacyBootstrapReadCloser) Close() error { return nil }

func legacySHA256Hex(data string) string {
	sum := sha256.Sum256([]byte(data))
	return hex.EncodeToString(sum[:])
}

func seedLegacyWebMessageOwner(
	t *testing.T,
	f *grantAuthorityFixture,
	backendID, providerPath string,
	recordedSize int64,
	contentHash string,
) (string, *types.Session, *types.Message) {
	t.Helper()
	ctx := grantWebContext(f.userID, f.tenantID)
	session := &types.Session{TenantID: f.tenantID, UserID: f.userID}
	require.NoError(t, f.db.Create(session).Error)

	physicalPath := providerPath
	if backendID != "" {
		physicalPath = types.BuildStorageBackendPath(backendID, providerPath)
	}
	ref, err := f.catalog.Register(ctx, f.tenantID, physicalPath, interfaces.ResourceRegistration{
		Kind:         "image",
		OriginalName: "legacy-msg.png",
		Size:         recordedSize,
		ContentHash:  contentHash,
	})
	require.NoError(t, err)

	msg := &types.Message{
		SessionID: session.ID,
		Role:      "assistant",
		Content:   "legacy attachment ![img](" + ref + ")",
	}
	require.NoError(t, f.db.Create(msg).Error)
	require.NoError(t, f.catalog.Bind(ctx, ref, types.ResourceOwnerMessage, msg.ID, types.ResourceRelationAttachment))
	return ref, session, msg
}

func seedLegacyWebTemporaryDocumentOwner(
	t *testing.T,
	f *grantAuthorityFixture,
	backendID, providerPath string,
	recordedSize int64,
	contentHash string,
	expiresAt time.Time,
) (string, *types.Session, *types.TemporaryDocument) {
	t.Helper()
	ctx := grantWebContext(f.userID, f.tenantID)
	session := &types.Session{TenantID: f.tenantID, UserID: f.userID}
	require.NoError(t, f.db.Create(session).Error)

	physicalPath := providerPath
	if backendID != "" {
		physicalPath = types.BuildStorageBackendPath(backendID, providerPath)
	}
	ref, err := f.catalog.Register(ctx, f.tenantID, physicalPath, interfaces.ResourceRegistration{
		Kind:         "file",
		OriginalName: "legacy-temp.md",
		Size:         recordedSize,
		ContentHash:  contentHash,
		Temporary:    true,
	})
	require.NoError(t, err)

	doc := &types.TemporaryDocument{
		ID:          "legacy-temp-doc",
		TenantID:    f.tenantID,
		SessionID:   session.ID,
		ResourceRef: ref,
		FileName:    "legacy-temp.md",
		FileType:    "md",
		Status:      types.TemporaryDocumentStatusReady,
		ExpiresAt:   expiresAt,
	}
	require.NoError(t, f.db.Create(doc).Error)
	require.NoError(t, f.catalog.Bind(
		ctx, ref, types.ResourceOwnerTemporaryDocument, doc.ID, types.ResourceRelationAttachment,
	))
	return ref, session, doc
}

func extractGrantToken(t *testing.T, url string) string {
	t.Helper()
	idx := strings.Index(url, "/r/")
	require.NotEqual(t, -1, idx, "expected /r/<token> URL, got %q", url)
	token := url[idx+len("/r/"):]
	require.NotEmpty(t, token)
	return token
}

func TestLegacyWebResourceHashInitAndPinnedURL(t *testing.T) {
	for _, ownerKind := range []string{"message", "temporary_document"} {
		t.Run(ownerKind, func(t *testing.T) {
			f := newGrantAuthorityFixture(t)
			ctx := grantWebContext(f.userID, f.tenantID)
			const backendID = "backend-origin"
			body := "legacy-" + ownerKind + "-exact-bytes"
			physical := &legacyBootstrapPhysicalFile{data: body}

			var ref string
			var session *types.Session
			if ownerKind == "message" {
				ref, session, _ = seedLegacyWebMessageOwner(
					t, f, backendID, "local://1/exports/legacy-msg.png", 0, "",
				)
			} else {
				ref, session, _ = seedLegacyWebTemporaryDocumentOwner(
					t, f, backendID, "local://1/exports/legacy-temp.md", 0, "", time.Now().UTC().Add(time.Hour),
				)
			}

			// Direct CreateAccessGrant must still reject empty-hash legacy rows (never unpinned).
			_, err := f.catalog.CreateAccessGrant(ctx, ref, time.Hour)
			require.ErrorIs(t, err, access.ErrForbidden)
			require.Zero(t, f.grantCount(t))

			// FileService.GetFileURL lazily initializes the hash and mints a pinned /r/:token grant.
			svc := filesvc.NewResourceCatalogFileService(
				filesvc.NewBackendScopedFileService(backendID, physical), f.catalog,
			)
			url, err := svc.GetFileURL(ctx, ref)
			require.NoError(t, err)
			token := extractGrantToken(t, url)
			require.Equal(t, 1, physical.reads)

			// Persisted row now carries exact SHA-256 and byte length.
			res, err := f.catalog.Resolve(ctx, ref)
			require.NoError(t, err)
			require.Equal(t, legacySHA256Hex(body), res.ContentHash)
			require.EqualValues(t, len(body), res.Size)

			// Grant row pins the initialized hash and redeems cleanly.
			var stored types.ResourceAccessGrant
			require.NoError(t, f.db.First(&stored).Error)
			require.Equal(t, res.ContentHash, stored.ContentHash)
			redeemed, err := f.catalog.ResolveAccessGrant(context.Background(), token)
			require.NoError(t, err)
			require.Equal(t, res.ID, redeemed.ID)

			// Subsequent GetFileURL uses the normal pre-hashed path without storage I/O.
			url2, err := svc.GetFileURL(ctx, ref)
			require.NoError(t, err)
			require.Contains(t, url2, "/r/")
			require.Equal(t, 1, physical.reads, "subsequent calls must not re-read storage")

			// Deleting the owning session invalidates the minted capability immediately.
			require.NoError(t, f.db.Delete(session).Error)
			_, err = f.catalog.ResolveAccessGrant(context.Background(), token)
			require.Error(t, err)
		})
	}
}

func TestLegacyWebResourceHashInitUnauthorizedFailsBeforePhysicalIO(t *testing.T) {
	scenarios := []string{
		"other_workspace_member",
		"inactive_user",
		"suspended_member",
		"cached_admin_role_ignored",
		"disabled_tenant",
		"revoked_personal_key",
		"deleted_message",
		"detached_message_ref",
		"expired_temp_doc",
		"deleted_temp_doc",
		"expired_resource",
		"deleted_resource",
		"non_web_im_principal",
		"non_web_mcp_principal",
		"non_web_api_tenant_principal",
		"non_web_system_task_principal",
	}

	for _, scenario := range scenarios {
		t.Run(scenario, func(t *testing.T) {
			f := newGrantAuthorityFixture(t)
			const backendID = "backend-origin"
			physical := &legacyBootstrapPhysicalFile{data: "sensitive-legacy-bytes"}

			var ref string
			var msg *types.Message
			var tempDoc *types.TemporaryDocument
			if scenario == "expired_temp_doc" || scenario == "deleted_temp_doc" {
				exp := time.Now().UTC().Add(time.Hour)
				if scenario == "expired_temp_doc" {
					exp = time.Now().UTC().Add(-time.Minute)
				}
				ref, _, tempDoc = seedLegacyWebTemporaryDocumentOwner(
					t, f, backendID, "local://1/exports/temp.md", 0, "", exp,
				)
			} else {
				ref, _, msg = seedLegacyWebMessageOwner(
					t, f, backendID, "local://1/exports/msg.png", 0, "",
				)
			}

			ctx := grantWebContext(f.userID, f.tenantID)
			switch scenario {
			case "other_workspace_member":
				require.NoError(t, f.db.Exec(
					`INSERT INTO tenant_members(user_id,tenant_id,role,status) VALUES('B',1,'viewer','active')`,
				).Error)
				ctx = grantWebContext("B", f.tenantID)
			case "inactive_user":
				require.NoError(t, f.db.Model(&types.User{}).Where("id=?", f.userID).Update("is_active", false).Error)
			case "suspended_member":
				require.NoError(t, f.db.Exec(
					`UPDATE tenant_members SET status='suspended' WHERE user_id=? AND tenant_id=?`,
					f.userID, f.tenantID,
				).Error)
			case "cached_admin_role_ignored":
				// Another active viewer tries to pass a stale/forged Admin role in ctx
				// to open a channel session owned by an API key.
				require.NoError(t, f.db.Exec(
					`INSERT INTO tenant_members(user_id,tenant_id,role,status) VALUES('B',1,'viewer','active')`,
				).Error)
				require.NoError(t, f.db.Exec(
					`UPDATE sessions SET user_id='api_tenant_key:1:99' WHERE id=?`, msg.SessionID,
				).Error)
				ctx = types.WithPrincipal(
					types.WithCaller(context.Background(), types.Caller{
						TenantID: f.tenantID, UserID: "B", Role: types.TenantRoleAdmin,
					}),
					types.Principal{Type: types.PrincipalWebUser, ID: "B"},
				)
				ctx = context.WithValue(ctx, types.UserIDContextKey, "B")
				ctx = context.WithValue(ctx, types.TenantRoleContextKey, types.TenantRoleAdmin)
				ctx = types.WithExecutionTenant(ctx, f.tenantID)
			case "disabled_tenant":
				require.NoError(t, f.db.Exec(`UPDATE tenants SET status='disabled' WHERE id=?`, f.tenantID).Error)
			case "revoked_personal_key":
				require.NoError(t, f.db.Exec(
					`UPDATE tenant_api_keys SET revoked_at=CURRENT_TIMESTAMP WHERE id=1`,
				).Error)
				ctx = types.WithTenantAPIKeyScope(ctx, types.TenantAPIKeyScope{
					KeyID:        1,
					ScopeType:    types.APIKeyScopeUserMCP,
					Capabilities: types.StringArray{string(types.APIKeyCapabilityRetrieve)},
					FullAccess:   true,
				})
			case "deleted_message":
				require.NoError(t, f.db.Delete(msg).Error)
			case "detached_message_ref":
				require.NoError(t, f.db.Model(msg).Update("content", "reference removed").Error)
			case "deleted_temp_doc":
				require.NoError(t, f.db.Delete(tempDoc).Error)
			case "expired_resource":
				res, err := f.catalog.Resolve(ctx, ref)
				require.NoError(t, err)
				require.NoError(t, f.db.Exec(`UPDATE resources SET expires_at=? WHERE id=?`,
					time.Now().UTC().Add(-time.Minute), res.ID).Error)
			case "deleted_resource":
				res, err := f.catalog.Resolve(ctx, ref)
				require.NoError(t, err)
				require.NoError(t, f.db.Exec(`UPDATE resources SET state=? WHERE id=?`,
					types.ResourceStateDeleted, res.ID).Error)
			case "non_web_im_principal":
				ctx = types.WithPrincipal(
					types.WithCaller(types.WithExecutionTenant(context.Background(), f.tenantID), types.Caller{
						TenantID: f.tenantID, UserID: "system-1", Role: types.TenantRoleViewer,
					}),
					types.Principal{Type: types.PrincipalIMUser, ID: "1:channel-1:feishu:ext"},
				)
			case "non_web_mcp_principal":
				ctx = types.WithPrincipal(
					types.WithCaller(types.WithExecutionTenant(context.Background(), f.tenantID), types.Caller{
						TenantID: f.tenantID, UserID: "mcp-ep-1", Role: types.TenantRoleViewer,
					}),
					types.Principal{Type: types.PrincipalMCPEndpoint, ID: "1:ep-1"},
				)
			case "non_web_api_tenant_principal":
				ctx = types.WithPrincipal(
					types.WithCaller(types.WithExecutionTenant(context.Background(), f.tenantID), types.Caller{
						TenantID: f.tenantID, UserID: "system-1", Role: types.TenantRoleViewer,
					}),
					types.Principal{Type: types.PrincipalAPITenant, ID: "1:1"},
				)
			case "non_web_system_task_principal":
				ctx = types.WithPrincipal(
					types.WithCaller(types.WithExecutionTenant(context.Background(), f.tenantID), types.Caller{
						TenantID: f.tenantID, UserID: "", Role: types.TenantRoleViewer,
					}),
					types.Principal{Type: types.PrincipalSystemTask, ID: "1:" + f.kbID},
				)
			}

			catalogImpl, ok := f.catalog.(*resourceCatalog)
			require.True(t, ok)
			updated, err := catalogImpl.InitializeLegacyContentHash(
				ctx, ref, func(context.Context, *types.StoredResource) (string, int64, error) {
					physical.reads++
					return legacySHA256Hex(physical.data), int64(len(physical.data)), nil
				},
			)
			require.Error(t, err)
			require.False(t, updated)
			require.Zero(t, physical.reads, "unauthorized/ineligible caller must fail before any physical I/O")

			// Verify DB resource still has empty content_hash.
			var row types.StoredResource
			require.NoError(t, f.db.Unscoped().
				Where("handle = ?", strings.TrimPrefix(ref, types.ResourceScheme)).
				First(&row).Error)
			require.Empty(t, row.ContentHash)

			// For Web callers, GetFileURL must also fail closed with zero reads and zero grants.
			if !strings.HasPrefix(scenario, "non_web_") {
				svc := filesvc.NewResourceCatalogFileService(
					filesvc.NewBackendScopedFileService(backendID, physical), f.catalog,
				)
				_, err = svc.GetFileURL(ctx, ref)
				require.Error(t, err)
				require.Zero(t, physical.reads)
				require.Zero(t, f.grantCount(t))
			}
		})
	}
}

func TestLegacyWebResourceHashInitRevocationDuringReadPreventsPersistenceAndGrant(t *testing.T) {
	scenarios := []string{
		"membership_revoked",
		"user_deactivated",
		"personal_key_revoked",
		"session_deleted",
		"message_deleted",
		"message_detached",
		"temp_doc_expired",
		"knowledge_binding_added",
		"context_canceled",
	}

	for _, scenario := range scenarios {
		t.Run(scenario, func(t *testing.T) {
			f := newGrantAuthorityFixture(t)
			const backendID = "backend-origin"
			ctx := grantWebContext(f.userID, f.tenantID)
			if scenario == "personal_key_revoked" {
				ctx = types.WithTenantAPIKeyScope(ctx, types.TenantAPIKeyScope{
					KeyID:        1,
					ScopeType:    types.APIKeyScopeUserMCP,
					Capabilities: types.StringArray{string(types.APIKeyCapabilityRetrieve)},
				})
			}
			var cancel context.CancelFunc
			if scenario == "context_canceled" {
				ctx, cancel = context.WithCancel(ctx)
				defer cancel()
			}

			var ref string
			var session *types.Session
			var msg *types.Message
			var tempDoc *types.TemporaryDocument
			if scenario == "temp_doc_expired" {
				ref, session, tempDoc = seedLegacyWebTemporaryDocumentOwner(
					t, f, backendID, "local://1/exports/temp.md", 0, "", time.Now().UTC().Add(time.Hour),
				)
			} else {
				ref, session, msg = seedLegacyWebMessageOwner(
					t, f, backendID, "local://1/exports/msg.png", 0, "",
				)
			}

			res, err := f.catalog.Resolve(ctx, ref)
			require.NoError(t, err)

			physical := &legacyBootstrapPhysicalFile{
				data: "mid-read-revocation-bytes",
				onRead: func() {
					switch scenario {
					case "membership_revoked":
						require.NoError(t, f.db.Exec(
							`UPDATE tenant_members SET status='inactive' WHERE user_id=? AND tenant_id=?`,
							f.userID, f.tenantID,
						).Error)
					case "user_deactivated":
						require.NoError(t, f.db.Model(&types.User{}).
							Where("id=?", f.userID).Update("is_active", false).Error)
					case "personal_key_revoked":
						require.NoError(t, f.db.Exec(
							`UPDATE tenant_api_keys SET revoked_at=CURRENT_TIMESTAMP WHERE id=1`,
						).Error)
					case "session_deleted":
						require.NoError(t, f.db.Delete(session).Error)
					case "message_deleted":
						require.NoError(t, f.db.Delete(msg).Error)
					case "message_detached":
						require.NoError(t, f.db.Model(msg).Update("content", "edited away").Error)
					case "temp_doc_expired":
						require.NoError(t, f.db.Model(tempDoc).
							Update("expires_at", time.Now().UTC().Add(-time.Minute)).Error)
					case "knowledge_binding_added":
						require.NoError(t, f.db.Create(&types.ResourceBinding{
							ResourceID: res.ID,
							TenantID:   f.tenantID,
							OwnerType:  types.ResourceOwnerKnowledge,
							OwnerID:    f.docID,
							Relation:   types.ResourceRelationExtractedImage,
						}).Error)
					case "context_canceled":
						cancel()
					}
				},
			}

			svc := filesvc.NewResourceCatalogFileService(
				filesvc.NewBackendScopedFileService(backendID, physical), f.catalog,
			)
			_, err = svc.GetFileURL(ctx, ref)
			require.Error(t, err)
			require.Equal(t, 1, physical.reads)

			var after types.StoredResource
			require.NoError(t, f.db.Unscoped().Where("id = ?", res.ID).First(&after).Error)
			require.Empty(t, after.ContentHash, "authorization loss during read must not persist content_hash")
			require.Zero(t, f.grantCount(t), "authorization loss during read must not mint a grant")
		})
	}
}

type testServiceStorageResolver struct {
	backends      map[string]*types.StorageBackend
	legacyAliases map[string]*types.StorageBackend
	services      map[string]interfaces.FileService
}

func (r *testServiceStorageResolver) ResolveBackend(
	_ context.Context, _ *types.Tenant, backendID, provider string,
) (*types.StorageBackend, error) {
	if backendID != "" {
		b := r.backends[backendID]
		if b == nil {
			return nil, access.ErrForbidden
		}
		return b, nil
	}
	if provider != "" && r.legacyAliases != nil {
		if b := r.legacyAliases[provider]; b != nil {
			return b, nil
		}
	}
	return nil, nil
}

func (r *testServiceStorageResolver) ResolveFileService(
	_ context.Context, _ *types.Tenant, backendID, provider, _ string,
) (interfaces.FileService, string, error) {
	svc := r.services[backendID]
	if svc == nil {
		return nil, "", access.ErrForbidden
	}
	return svc, provider, nil
}

func TestLegacyWebResourceHashInitExactNonDefaultBackendSizeAndConcurrentCAS(t *testing.T) {
	t.Run("exact_non_default_backend_via_storageurl_rewriter", func(t *testing.T) {
		t.Setenv("APP_EXTERNAL_URL", "https://weknora.example.com")
		f := newGrantAuthorityFixture(t)
		ctx := grantWebContext(f.userID, f.tenantID)

		ref, _, _ := seedLegacyWebMessageOwner(
			t, f, "backend-archive", "local://1/exports/archive.png", 0, "",
		)
		processDefault := &legacyBootstrapPhysicalFile{data: "wrong-process-default"}
		tenantDefault := &legacyBootstrapPhysicalFile{data: "wrong-tenant-default"}
		archivePhysical := &legacyBootstrapPhysicalFile{data: "exact-archive-bytes"}

		defaultSvc := filesvc.NewResourceCatalogFileService(processDefault, f.catalog)
		resolver := storageurl.NewFileServiceResolver(
			&types.Tenant{ID: f.tenantID},
			defaultSvc,
			&testServiceStorageResolver{
				backends: map[string]*types.StorageBackend{
					"backend-default": {
						ID: "backend-default", TenantID: f.tenantID, Provider: "local",
						Status: types.StorageBackendStatusActive,
					},
					"backend-archive": {
						ID: "backend-archive", TenantID: f.tenantID, Provider: "local",
						Status: types.StorageBackendStatusActive,
					},
				},
				services: map[string]interfaces.FileService{
					"backend-default": filesvc.NewResourceCatalogFileService(
						filesvc.NewBackendScopedFileService("backend-default", tenantDefault), f.catalog,
					),
					"backend-archive": filesvc.NewResourceCatalogFileService(
						filesvc.NewBackendScopedFileService("backend-archive", archivePhysical), f.catalog,
					),
				},
			},
		).WithContext(ctx)

		rewritten := storageurl.NewRewriter(resolver, "TEST").Ref(ctx, ref)
		require.True(t, strings.HasPrefix(rewritten, "https://weknora.example.com/r/"))
		require.Equal(t, 1, archivePhysical.reads)
		require.Zero(t, processDefault.reads)
		require.Zero(t, tenantDefault.reads)

		res, err := f.catalog.Resolve(ctx, ref)
		require.NoError(t, err)
		require.Equal(t, legacySHA256Hex("exact-archive-bytes"), res.ContentHash)
		require.EqualValues(t, len("exact-archive-bytes"), res.Size)
	})

	t.Run("size_mismatch_fails_closed", func(t *testing.T) {
		f := newGrantAuthorityFixture(t)
		ctx := grantWebContext(f.userID, f.tenantID)
		ref, _, _ := seedLegacyWebMessageOwner(
			t, f, "backend-1", "local://1/exports/sized.png", 999, "",
		)
		physical := &legacyBootstrapPhysicalFile{data: "short-bytes"}
		svc := filesvc.NewResourceCatalogFileService(
			filesvc.NewBackendScopedFileService("backend-1", physical), f.catalog,
		)
		_, err := svc.GetFileURL(ctx, ref)
		require.Error(t, err)
		res, err := f.catalog.Resolve(ctx, ref)
		require.NoError(t, err)
		require.Empty(t, res.ContentHash)
		require.Zero(t, f.grantCount(t))
	})

	t.Run("concurrent_matching_winner_succeeds_and_conflicting_winner_fails", func(t *testing.T) {
		for _, conflict := range []bool{false, true} {
			name := "matching_winner"
			if conflict {
				name = "conflicting_winner"
			}
			t.Run(name, func(t *testing.T) {
				f := newGrantAuthorityFixture(t)
				ctx := grantWebContext(f.userID, f.tenantID)
				body := "concurrent-legacy-bytes"
				ref, _, _ := seedLegacyWebMessageOwner(
					t, f, "backend-1", "local://1/exports/race.png", 0, "",
				)
				res, err := f.catalog.Resolve(ctx, ref)
				require.NoError(t, err)

				winnerHash := legacySHA256Hex(body)
				winnerSize := int64(len(body))
				if conflict {
					winnerHash = legacySHA256Hex("different-bytes")
					winnerSize = int64(len("different-bytes"))
				}

				physical := &legacyBootstrapPhysicalFile{
					data: body,
					onRead: func() {
						require.NoError(t, f.db.Exec(
							`UPDATE resources SET content_hash=?, size=? WHERE id=?`,
							winnerHash, winnerSize, res.ID,
						).Error)
					},
				}
				svc := filesvc.NewResourceCatalogFileService(
					filesvc.NewBackendScopedFileService("backend-1", physical), f.catalog,
				)
				url, err := svc.GetFileURL(ctx, ref)
				if conflict {
					require.ErrorIs(t, err, repository.ErrLegacyResourceHashConflict)
					require.Zero(t, f.grantCount(t))
				} else {
					require.NoError(t, err)
					token := extractGrantToken(t, url)
					_, err = f.catalog.ResolveAccessGrant(context.Background(), token)
					require.NoError(t, err)
				}
			})
		}
	})
}

func TestLegacyWebResourceHashInitExcludesKnowledgeAndPreservesPreHashed(t *testing.T) {
	t.Run("knowledge_and_knowledge_asset_never_mutated", func(t *testing.T) {
		f := newGrantAuthorityFixture(t)
		ctx := grantWebContext(f.userID, f.tenantID)

		// Clear hash on the fixture's knowledge resource (simulating a legacy KB resource)
		// and also attach a message binding to prove dual-bound rows remain excluded.
		res, err := f.catalog.Resolve(ctx, f.ref)
		require.NoError(t, err)
		require.NoError(t, f.db.Exec(`UPDATE resources SET content_hash='' WHERE id=?`, res.ID).Error)

		session := &types.Session{TenantID: f.tenantID, UserID: f.userID}
		require.NoError(t, f.db.Create(session).Error)
		msg := &types.Message{SessionID: session.ID, Role: "assistant", Content: "![k](" + f.ref + ")"}
		require.NoError(t, f.db.Create(msg).Error)
		require.NoError(t, f.catalog.Bind(
			ctx, f.ref, types.ResourceOwnerMessage, msg.ID, types.ResourceRelationAttachment,
		))

		physical := &legacyBootstrapPhysicalFile{data: "knowledge-bytes"}
		catalogImpl := f.catalog.(*resourceCatalog)
		updated, err := catalogImpl.InitializeLegacyContentHash(
			ctx, f.ref, func(context.Context, *types.StoredResource) (string, int64, error) {
				physical.reads++
				return legacySHA256Hex(physical.data), int64(len(physical.data)), nil
			},
		)
		require.ErrorIs(t, err, access.ErrForbidden)
		require.False(t, updated)
		require.Zero(t, physical.reads)

		// Ordinary knowledge GetFileURL still succeeds via fact.Versions.Content
		// without mutating resources.content_hash.
		svc := filesvc.NewResourceCatalogFileService(physical, f.catalog)
		url, err := svc.GetFileURL(ctx, f.ref)
		require.NoError(t, err)
		require.Contains(t, url, "/r/")
		require.Zero(t, physical.reads)

		var after types.StoredResource
		require.NoError(t, f.db.Where("id = ?", res.ID).First(&after).Error)
		require.Empty(t, after.ContentHash, "knowledge-bound resource must not be mutated")
	})

	t.Run("normal_pre_hashed_resource_unchanged", func(t *testing.T) {
		f := newGrantAuthorityFixture(t)
		ctx := grantWebContext(f.userID, f.tenantID)
		existingHash := legacySHA256Hex("pre-hashed-body")
		ref, _, _ := seedLegacyWebMessageOwner(
			t, f, "backend-1", "local://1/exports/prehashed.png", 15, existingHash,
		)
		physical := &legacyBootstrapPhysicalFile{data: "should-never-be-read"}
		svc := filesvc.NewResourceCatalogFileService(
			filesvc.NewBackendScopedFileService("backend-1", physical), f.catalog,
		)
		url, err := svc.GetFileURL(ctx, ref)
		require.NoError(t, err)
		token := extractGrantToken(t, url)
		require.Zero(t, physical.reads, "pre-hashed resources must never trigger physical reads")

		res, err := f.catalog.Resolve(ctx, ref)
		require.NoError(t, err)
		require.Equal(t, existingHash, res.ContentHash)
		require.EqualValues(t, 15, res.Size)

		_, err = f.catalog.ResolveAccessGrant(context.Background(), token)
		require.NoError(t, err)
	})
}

func TestLegacyWebResourceHashInitRejectsDirectDefaultAndChangedOwnerConfig(t *testing.T) {
	t.Run("direct_default_file_service_empty_backend_id_fails_closed", func(t *testing.T) {
		f := newGrantAuthorityFixture(t)
		ctx := grantWebContext(f.userID, f.tenantID)

		ref, _, _ := seedLegacyWebMessageOwner(
			t, f, "", "local://1/exports/direct-default.txt", 10, "",
		)
		defaultPhysical := &legacyBootstrapPhysicalFile{data: "1234567890"}
		directDefaultSvc := filesvc.NewResourceCatalogFileService(defaultPhysical, f.catalog)

		_, err := directDefaultSvc.GetFileURL(ctx, ref)
		require.ErrorIs(t, err, filesvc.ErrLegacyResourceBackendMismatch)
		require.Zero(t, defaultPhysical.reads, "direct default FileService must not read bytes")

		res, err := f.catalog.Resolve(ctx, ref)
		require.NoError(t, err)
		require.Empty(t, res.ContentHash, "direct default FileService must not run CAS")
		require.Zero(t, f.grantCount(t), "direct default FileService must not mint a token")

		// Already-hashed normal resources still work directly on defaultSvc.
		hashedRef, _, _ := seedLegacyWebMessageOwner(
			t, f, "", "local://1/exports/already-hashed.txt", 10, legacySHA256Hex("1234567890"),
		)
		url, err := directDefaultSvc.GetFileURL(ctx, hashedRef)
		require.NoError(t, err)
		token := extractGrantToken(t, url)
		require.Zero(t, defaultPhysical.reads)
		_, err = f.catalog.ResolveAccessGrant(context.Background(), token)
		require.NoError(t, err)
	})

	t.Run("changed_owner_config_same_size_different_bytes_fails_closed", func(t *testing.T) {
		baseDir := t.TempDir()
		t.Setenv("LOCAL_STORAGE_BASE_DIR", baseDir)
		t.Setenv("APP_EXTERNAL_URL", "https://weknora.example.com")

		// Write same-size (10-byte) different bytes into a changed owner local path prefix.
		changedPath := filepath.Join(baseDir, "changed-owner-dir", "1", "exports", "legacy.txt")
		require.NoError(t, os.MkdirAll(filepath.Dir(changedPath), 0o755))
		require.NoError(t, os.WriteFile(changedPath, []byte("CHANGED-10"), 0o644))

		f := newGrantAuthorityFixture(t)
		ctx := grantWebContext(f.userID, f.tenantID)
		ref, _, _ := seedLegacyWebMessageOwner(
			t, f, "", "local://1/exports/legacy.txt", 10, "",
		)

		defaultPhysical := &legacyBootstrapPhysicalFile{data: "ORIGINAL10"}
		defaultSvc := filesvc.NewResourceCatalogFileService(defaultPhysical, f.catalog)
		ownerTenant := &types.Tenant{
			ID: f.tenantID,
			StorageEngineConfig: &types.StorageEngineConfig{
				DefaultProvider: "local",
				Local:           &types.LocalEngineConfig{PathPrefix: "changed-owner-dir"},
			},
		}

		resolver := storageurl.NewFileServiceResolver(
			ownerTenant, defaultSvc, &testServiceStorageResolver{},
		).WithContext(ctx)
		require.Nil(t, resolver.ResolveFileService(ref))
		rewritten := storageurl.NewRewriter(resolver, "TEST").Ref(ctx, ref)
		require.Equal(t, ref, rewritten)
		require.Zero(t, defaultPhysical.reads)

		res, err := f.catalog.Resolve(ctx, ref)
		require.NoError(t, err)
		require.Empty(t, res.ContentHash, "changed owner config must never initialize content_hash")
		require.Zero(t, f.grantCount(t), "changed owner config must never mint a grant")
	})

	t.Run("verified_legacy_alias_initializes_and_mints_pinned_url", func(t *testing.T) {
		t.Setenv("APP_EXTERNAL_URL", "https://weknora.example.com")
		f := newGrantAuthorityFixture(t)
		ctx := grantWebContext(f.userID, f.tenantID)

		ref, _, _ := seedLegacyWebMessageOwner(
			t, f, "", "local://1/exports/alias-origin.txt", 10, "",
		)
		aliasPhysical := &legacyBootstrapPhysicalFile{data: "ALIAS-ORIG"}
		defaultPhysical := &legacyBootstrapPhysicalFile{data: "WRONG-DFLT"}
		defaultSvc := filesvc.NewResourceCatalogFileService(defaultPhysical, f.catalog)
		aliasBackend := &types.StorageBackend{
			ID:          "backend-legacy-alias",
			TenantID:    f.tenantID,
			Provider:    "local",
			Status:      types.StorageBackendStatusActive,
			LegacyAlias: true,
		}
		resolver := storageurl.NewFileServiceResolver(
			&types.Tenant{ID: f.tenantID},
			defaultSvc,
			&testServiceStorageResolver{
				backends:      map[string]*types.StorageBackend{aliasBackend.ID: aliasBackend},
				legacyAliases: map[string]*types.StorageBackend{"local": aliasBackend},
				services: map[string]interfaces.FileService{
					aliasBackend.ID: filesvc.NewResourceCatalogFileService(
						filesvc.NewBackendScopedFileService(aliasBackend.ID, aliasPhysical), f.catalog,
					),
				},
			},
		).WithContext(ctx)

		rewritten := storageurl.NewRewriter(resolver, "TEST").Ref(ctx, ref)
		require.True(t, strings.HasPrefix(rewritten, "https://weknora.example.com/r/"))
		require.Equal(t, 1, aliasPhysical.reads)
		require.Zero(t, defaultPhysical.reads)

		res, err := f.catalog.Resolve(ctx, ref)
		require.NoError(t, err)
		require.Equal(t, legacySHA256Hex("ALIAS-ORIG"), res.ContentHash)
		require.EqualValues(t, 10, res.Size)

		token := extractGrantToken(t, rewritten)
		_, err = f.catalog.ResolveAccessGrant(context.Background(), token)
		require.NoError(t, err)
	})
}
