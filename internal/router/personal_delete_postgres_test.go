//go:build sqlite_fts5

package router

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/application/service"
	filesvc "github.com/Tencent/WeKnora/internal/application/service/file"
	"github.com/Tencent/WeKnora/internal/config"
	projectdb "github.com/Tencent/WeKnora/internal/database"
	"github.com/Tencent/WeKnora/internal/handler"
	"github.com/Tencent/WeKnora/internal/mcpserver"
	"github.com/Tencent/WeKnora/internal/middleware"
	"github.com/Tencent/WeKnora/internal/testutil/documentaccess"
	"github.com/Tencent/WeKnora/internal/testutil/feishulegacy"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// syntheticPersonalDeleteKnowledge adapts the real migrated document row to
// the handler's read-only metadata contract without altering any stored data.
type syntheticPersonalDeleteKnowledge struct {
	interfaces.KnowledgeService
	db *gorm.DB
}

func (s *syntheticPersonalDeleteKnowledge) GetKnowledgeByIDOnly(
	ctx context.Context, id string,
) (*types.Knowledge, error) {
	var row types.Knowledge
	if err := s.db.WithContext(ctx).Where("id=?", id).Take(&row).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

func (s *syntheticPersonalDeleteKnowledge) GetKnowledgeDeletionMetadata(
	ctx context.Context, id string,
) (*types.Knowledge, error) {
	if !types.IsKnowledgeDeletionMetadata(ctx, id) {
		return nil, gorm.ErrRecordNotFound
	}
	var row struct {
		ID              string
		TenantID        uint64
		KnowledgeBaseID string
	}
	query := "SELECT id, tenant_id, knowledge_base_id FROM knowledges WHERE id=?"
	if err := s.db.WithContext(ctx).Raw(query, id).Scan(&row).Error; err != nil {
		return nil, err
	}
	return &types.Knowledge{ID: row.ID, TenantID: row.TenantID, KnowledgeBaseID: row.KnowledgeBaseID}, nil
}

// personalDeleteTestUsers keeps the real repository lookups while rejecting
// JWT validation like the production user service does for an opaque personal
// MCP token; the request then falls through to the live X-API-Key lookup.
type personalDeleteTestUsers struct {
	documentTestUsers
}

func (personalDeleteTestUsers) ValidateToken(
	context.Context, string,
) (*types.User, uint64, error) {
	return nil, 0, errors.New("synthetic personal MCP token is not a JWT")
}

type personalDeletePostgresFixture struct {
	t           *testing.T
	db          *gorm.DB
	engine      *gin.Engine
	assets      *service.AssetLifecycleService
	keys        interfaces.TenantAPIKeyService
	keyID       uint64
	docID       string
	kbID        string
	owner       string
	deleteToken string
	storageBase string
}

func newPersonalDeletePostgresFixture(t *testing.T, caps []string, mode string) *personalDeletePostgresFixture {
	t.Helper()
	dsn := feishulegacy.PrivateDSN(t)
	cwd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(filepath.Join(cwd, "../..")))
	migrationErr := projectdb.RunMigrations(dsn)
	require.NoError(t, os.Chdir(cwd))
	require.NoError(t, migrationErr)
	raw, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
	require.NoError(t, err)
	pool, err := raw.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	f := documentaccess.Seed(t, raw)
	types.EnableLegacyReadGuards(f.DB)
	types.EnablePrivateKBGuards(f.DB)
	db, err := types.EnableAssetLifecycleGuards(f.DB)
	require.NoError(t, err)

	require.NoError(t, db.Exec(`UPDATE tenant_members SET role='contributor' WHERE user_id='A' AND tenant_id=1`).Error)
	require.NoError(t, db.Exec(
		`INSERT INTO tenant_members(user_id,tenant_id,role,status) VALUES('B',1,'contributor','active')`).Error)
	kbID, docID := "personal-delete-kb", "personal-delete-doc"
	require.NoError(t, db.Exec(`INSERT INTO knowledge_bases
(id,tenant_id,name,type,embedding_model_id,summary_model_id,creator_id)
VALUES(?,1,'Personal delete kb','document','','','A')`, kbID).Error)
	backend := &types.StorageBackend{
		ID: "personal-delete-backend", TenantID: 1, Name: "Synthetic local", Provider: "local",
		Status: types.StorageBackendStatusActive, Source: types.StorageBackendSourceUser, LegacyAlias: true,
	}
	require.NoError(t, db.Create(backend).Error)
	base := t.TempDir()
	t.Setenv("LOCAL_STORAGE_BASE_DIR", base)
	catalog := service.NewResourceCatalog(repository.NewResourceRepository(db))
	physical := filesvc.NewLocalFileService(base, "")
	storage := filesvc.NewResourceCatalogFileService(filesvc.NewBackendScopedFileService(backend.ID, physical), catalog)
	ownerCtx := types.WithPrincipal(types.WithCaller(context.Background(), types.Caller{
		UserID: "A", TenantID: 1, Role: types.TenantRoleContributor,
	}), types.Principal{Type: types.PrincipalWebUser, ID: "A"})
	ownerCtx = types.WithExecutionTenant(ownerCtx, 1)
	content := []byte("# ORIGINAL\nSynthetic recoverable document body.\n")
	reference, err := storage.SaveBytes(ownerCtx, content, 1, "personal.md", false)
	require.NoError(t, err)
	digest := sha256.Sum256(content)
	require.NoError(t, db.Create(&types.Knowledge{
		ID: docID, TenantID: 1, KnowledgeBaseID: kbID, Type: "file", Title: "Synthetic personal document",
		Channel: "web", FileName: "personal.md", FileType: "md", FilePath: reference,
		FileSize: int64(len(content)), FileHash: hex.EncodeToString(digest[:]),
		ParseStatus: types.ParseStatusCompleted, EnableStatus: "enabled", UpdatedAt: time.Now().UTC(),
	}).Error)
	require.NoError(t, catalog.Bind(ownerCtx, reference,
		types.ResourceOwnerKnowledge, docID, types.ResourceRelationSourceFile))

	keyRepo := repository.NewTenantAPIKeyRepository(db)
	shares := service.NewKBShareService(repository.NewKBShareRepository(db), repository.NewOrganizationRepository(db),
		repository.NewKnowledgeBaseRepository(db), repository.NewKnowledgeRepository(db),
		repository.NewChunkRepository(db), nil)
	loader := service.NewAssetResourceAccessLoader(
		db, keyRepo, shares, nil, service.NewDocumentReadPolicy(false, nil), nil)
	assets := service.NewAssetLifecycleService(db, loader, repository.NewTenantRepository(db), nil, nil)
	members := service.NewTenantMemberService(repository.NewTenantMemberRepository(db), nil, nil, nil)
	tenants := service.NewTenantService(repository.NewTenantRepository(db), nil)
	portalKnowledge := &service.PortalMCPKnowledge{
		Resolver:  f.Portal(t),
		Knowledge: repository.NewKnowledgeRepository(db),
		Chunks:    repository.NewChunkRepository(db),
	}
	contentSvc := service.NewPersonalContent(nil, db, keyRepo, members, repository.NewKnowledgeBaseRepository(db),
		shares, tenants, nil, portalKnowledge, nil, assets)
	require.NotNil(t, contentSvc, "personal content requires live key repository")

	keys := service.NewTenantAPIKeyService(keyRepo)
	require.NoError(t, db.Exec("SELECT setval(pg_get_serial_sequence('tenant_api_keys','id'),"+
		"(SELECT max(id) FROM tenant_api_keys))").Error)
	createCaps := caps
	// Legacy user_mcp rows could persist capability names that the create
	// API no longer accepts (for example ingest). Create with a valid baseline
	// and persist the historical row directly so the live authorization path,
	// not key creation, is exercised.
	legacyIngest := false
	for _, capability := range caps {
		if capability == "ingest" {
			legacyIngest = true
		}
	}
	if legacyIngest {
		createCaps = []string{"retrieve"}
	}
	created, err := keys.CreateAPIKey(context.Background(), interfaces.TenantAPIKeyCreateRequest{
		ScopeType: types.APIKeyScopeUserMCP, OwnerUserID: "A", Name: "synthetic delete", PersonalScopeMode: mode,
		Capabilities: createCaps,
		TenantScopes: []types.APIKeyTenantScope{{TenantID: 1, KBScopeMode: types.APIKeyKBScopeAll}},
	})
	require.NoError(t, err)
	if legacyIngest {
		encodedCaps, marshalErr := json.Marshal(caps)
		require.NoError(t, marshalErr)
		require.NoError(t, db.Exec("UPDATE tenant_api_keys SET capabilities=? WHERE id=?",
			string(encodedCaps), created.APIKey.ID).Error)
	}

	on := true
	cfg := &config.Config{
		Tenant:      &config.TenantConfig{EnableRBAC: &on},
		PersonalMCP: &config.PersonalMCPConfig{Enabled: true, PolicyReference: "SYNTHETIC_DELETE"},
	}
	kg := &syntheticPersonalDeleteKnowledge{db: db}
	kh := handler.NewKnowledgeHandler(cfg, kg, &personalDeleteRouteKB{}, shares, nil, nil, nil, nil, nil, nil, nil)
	kh = handler.ConfigureKnowledgeAssetHandler(kh, assets)
	guards := newRBACGuards(cfg, nil, nil, kh, nil, nil, nil, nil, nil, nil, nil)
	personal := mcpserver.NewConfiguredPersonalServer(cfg, portalKnowledge)
	personal = mcpserver.ConfigurePersonalContentServer(personal, contentSvc)
	require.NotNil(t, personal)
	engine := gin.New()
	engine.Use(middleware.ErrorHandler())
	// Personal MCP authenticates its own opaque Bearer credentials before the
	// global Auth middleware is attached, matching RegisterPersonalMCPRoutes
	// ordering in the production router.
	RegisterPersonalMCPRoutes(engine, personal, documentTestTenants{repo: repository.NewTenantRepository(db)},
		personalDeleteTestUsers{documentTestUsers{repo: repository.NewUserRepository(db)}},
		documentTestMembers{repo: repository.NewTenantMemberRepository(db)}, keys, cfg)
	engine.Use(middleware.Auth(documentTestTenants{repo: repository.NewTenantRepository(db)},
		personalDeleteTestUsers{documentTestUsers{repo: repository.NewUserRepository(db)}},
		documentTestMembers{repo: repository.NewTenantMemberRepository(db)}, keys, cfg))
	engine.Use(guards.apiKeyAuthorizer.Middleware())
	RegisterKnowledgeRoutes(engine.Group("/api/v1"), kh, guards)
	return &personalDeletePostgresFixture{
		t: t, db: db, engine: engine, assets: assets, keys: keys,
		keyID: created.APIKey.ID, docID: docID, kbID: kbID, owner: "A", deleteToken: created.Token, storageBase: base,
	}
}

func (f *personalDeletePostgresFixture) restDelete(token, tenant, docID, opID string) *httptest.ResponseRecorder {
	body, _ := json.Marshal(map[string]any{"reason": "synthetic cleanup"})
	r := httptest.NewRequest(http.MethodDelete, "/api/v1/knowledge/"+docID, bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-API-Key", token)
	r.Header.Set("X-Tenant-ID", tenant)
	if opID != "" {
		r.Header.Set("Idempotency-Key", opID)
	}
	w := httptest.NewRecorder()
	f.engine.ServeHTTP(w, r)
	return w
}

func (f *personalDeletePostgresFixture) mcpCall(token, method string, params any) *httptest.ResponseRecorder {
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	r := httptest.NewRequest("POST", "/api/v1/mcp/personal", bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	w := httptest.NewRecorder()
	f.engine.ServeHTTP(w, r)
	return w
}

func (f *personalDeletePostgresFixture) trashed(docID string) (bool, int64) {
	var row struct {
		DeletedAt *time.Time
	}
	require.NoError(f.t, f.db.Raw(
		"SELECT deleted_at FROM knowledges WHERE id=? AND tenant_id=1", docID).Scan(&row).Error)
	var count int64
	require.NoError(f.t, f.db.Raw(
		"SELECT count(*) FROM knowledge_trash_records WHERE tenant_id=1 AND knowledge_id=?", docID).
		Scan(&count).Error)
	return row.DeletedAt != nil, count
}

func TestPersonalDeletePostgresHTTPAndMCPAuthorizationMatrix(t *testing.T) {
	f := newPersonalDeletePostgresFixture(t, []string{"retrieve", "delete_content"}, "dynamic_all")

	status := f.mcpCall(f.deleteToken, "initialize", map[string]any{
		"protocolVersion": "2025-03-26", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "synthetic", "version": "1"},
	})
	require.Equal(t, 200, status.Code)
	require.NotContains(t, status.Body.String(), "isError")
	list := f.mcpCall(f.deleteToken, "tools/list", map[string]any{})
	require.Equal(t, 200, list.Code)
	require.Contains(t, list.Body.String(), `"name":"delete_document"`)
	require.NotContains(t, list.Body.String(), `"name":"add_document"`)

	denied := f.mcpCall(f.deleteToken, "tools/call", map[string]any{"name": "add_document", "arguments": map[string]any{
		"knowledge_base_id": f.kbID, "title": "t", "content": "body", "idempotency_key": "add-denied-1",
	}})
	require.Contains(t, denied.Body.String(), "isError")
	require.Contains(t, denied.Body.String(), "add_content capability required")

	missing := f.restDelete(f.deleteToken, "1", f.docID, "")
	require.Equal(t, http.StatusBadRequest, missing.Code, missing.Body.String())
	conflictBody, _ := json.Marshal(map[string]any{"reason": "r", "operation_id": "body-op"})
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/knowledge/"+f.docID, bytes.NewReader(conflictBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", f.deleteToken)
	req.Header.Set("X-Tenant-ID", "1")
	req.Header.Set("Idempotency-Key", "header-op")
	conflict := httptest.NewRecorder()
	f.engine.ServeHTTP(conflict, req)
	require.Equal(t, http.StatusBadRequest, conflict.Code, conflict.Body.String())

	call := f.mcpCall(f.deleteToken, "tools/call", map[string]any{
		"name": "delete_document", "arguments": map[string]any{
			"knowledge_id": f.docID, "operation_id": "mcp-delete-op-1", "reason": "synthetic cleanup",
		},
	})
	require.Equal(t, 200, call.Code, call.Body.String())
	require.NotContains(t, call.Body.String(), "isError")
	require.Contains(t, call.Body.String(), `"state"`)
	require.Contains(t, call.Body.String(), `"trashed"`)
	require.NotContains(t, call.Body.String(), "Synthetic recoverable")
	require.NotContains(t, call.Body.String(), f.deleteToken)

	isTrashed, records := f.trashed(f.docID)
	require.True(t, isTrashed)
	require.EqualValues(t, 1, records)
	var audit struct {
		ActorUserID string
		Details     string
	}
	var auditCount int64
	require.NoError(t, f.db.Raw(`SELECT count(*) FROM audit_logs WHERE tenant_id=1 AND action=? AND target_id=?`,
		types.AuditActionKnowledgeTrashed, f.docID).Scan(&auditCount).Error)
	require.EqualValues(t, 1, auditCount)
	auditQuery := `SELECT actor_user_id, details::text FROM audit_logs WHERE tenant_id=1 AND action=? AND target_id=?`
	require.NoError(t, f.db.Raw(auditQuery, types.AuditActionKnowledgeTrashed, f.docID).
		Row().Scan(&audit.ActorUserID, &audit.Details))
	require.Equal(t, "A", audit.ActorUserID)
	require.Contains(t, audit.Details, `"credential_key_id"`)
	require.Contains(t, audit.Details, `"credential_scope_type": "user_mcp"`)
	require.NotContains(t, audit.Details, f.deleteToken)

	replay := f.mcpCall(f.deleteToken, "tools/call", map[string]any{
		"name": "delete_document", "arguments": map[string]any{
			"knowledge_id": f.docID, "operation_id": "mcp-delete-op-1", "reason": "synthetic cleanup",
		},
	})
	require.Equal(t, 200, replay.Code, replay.Body.String())
	require.NotContains(t, replay.Body.String(), "isError")
	conflictOp := f.mcpCall(f.deleteToken, "tools/call", map[string]any{
		"name": "delete_document", "arguments": map[string]any{
			"knowledge_id": f.docID, "operation_id": "mcp-delete-op-1", "reason": "different reason",
		},
	})
	require.Contains(t, conflictOp.Body.String(), "isError")
	require.Contains(t, conflictOp.Body.String(), "operation_id already used")
	_, afterReplay := f.trashed(f.docID)
	require.EqualValues(t, 1, afterReplay, "retry must not duplicate trash records")
	require.NoError(t, f.db.Raw(`SELECT count(*) FROM audit_logs WHERE tenant_id=1 AND action=? AND target_id=?`,
		types.AuditActionKnowledgeTrashed, f.docID).Scan(&auditCount).Error)
	require.EqualValues(t, 1, auditCount)

	var stored struct {
		DeletedAt *time.Time
		FilePath  string
		FileHash  string
	}
	require.NoError(t, f.db.Raw(
		"SELECT deleted_at, file_path, file_hash FROM knowledges WHERE id=?", f.docID).Scan(&stored).Error)
	require.NotNil(t, stored.DeletedAt)
	require.NotEmpty(t, stored.FilePath)
	require.NotEmpty(t, stored.FileHash)
	entries, err := os.ReadDir(f.storageBase)
	require.NoError(t, err)
	require.NotEmpty(t, entries, "physical storage remains after recoverable trash")
}

func TestPersonalDeletePostgresCapabilitySeparationAndCrossIdentity(t *testing.T) {
	for _, tc := range []struct {
		name      string
		caps      []string
		mode      string
		allowREST bool
	}{
		{"add_content_only_denied", []string{"retrieve", "add_content"}, "dynamic_all", false},
		{"ingest_only_denied", []string{"retrieve", "ingest"}, "dynamic_all", false},
		{"fixed_add_without_delete_denied", []string{"retrieve", "add_content"}, "fixed", false},
		{"explicit_delete_allowed", []string{"retrieve", "delete_content"}, "dynamic_all", true},
		{"explicit_delete_plus_add", []string{"retrieve", "add_content", "delete_content"}, "dynamic_all", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPersonalDeletePostgresFixture(t, tc.caps, tc.mode)
			rest := f.restDelete(f.deleteToken, "1", f.docID, "rest-op-1")
			if tc.allowREST {
				require.Equal(t, http.StatusOK, rest.Code, rest.Body.String())
				isTrashed, _ := f.trashed(f.docID)
				require.True(t, isTrashed)
				return
			}
			require.Equal(t, http.StatusForbidden, rest.Code, rest.Body.String())
			isTrashed, _ := f.trashed(f.docID)
			require.False(t, isTrashed, "denied request must not mutate the document")
			call := f.mcpCall(f.deleteToken, "tools/call", map[string]any{
				"name": "delete_document", "arguments": map[string]any{
					"knowledge_id": f.docID, "operation_id": "mcp-op-1",
				},
			})
			require.Contains(t, call.Body.String(), "isError")
			require.Contains(t, call.Body.String(), "delete_content capability required")
		})
	}
}

func TestPersonalDeletePostgresRevocationCrossUserAndScopeBoundaries(t *testing.T) {
	f := newPersonalDeletePostgresFixture(t, []string{"retrieve", "delete_content"}, "dynamic_all")

	other, err := f.keys.CreateAPIKey(context.Background(), interfaces.TenantAPIKeyCreateRequest{
		ScopeType: types.APIKeyScopeUserMCP, OwnerUserID: "B", Name: "synthetic B", PersonalScopeMode: "dynamic_all",
		Capabilities: []string{"retrieve", "delete_content"},
		TenantScopes: []types.APIKeyTenantScope{{TenantID: 1, KBScopeMode: types.APIKeyKBScopeAll}},
	})
	require.NoError(t, err)
	otherDelete := f.restDelete(other.Token, "1", f.docID, "other-op")
	require.Equal(t, http.StatusForbidden, otherDelete.Code, otherDelete.Body.String())
	otherMCP := f.mcpCall(other.Token, "tools/call", map[string]any{
		"name": "delete_document", "arguments": map[string]any{
			"knowledge_id": f.docID, "operation_id": "other-mcp-op",
		},
	})
	require.Contains(t, otherMCP.Body.String(), "isError")

	crossTenant := f.restDelete(f.deleteToken, "99", f.docID, "cross-op")
	require.NotEqual(t, http.StatusOK, crossTenant.Code)

	require.NoError(t, f.keys.(interfaces.UserMCPAPIKeyService).RevokeUserMCPAPIKey(context.Background(), "A", f.keyID))
	revokedREST := f.restDelete(f.deleteToken, "1", f.docID, "revoked-op")
	require.NotEqual(t, http.StatusOK, revokedREST.Code)
	revokedMCP := f.mcpCall(f.deleteToken, "tools/call", map[string]any{
		"name": "delete_document", "arguments": map[string]any{
			"knowledge_id": f.docID, "operation_id": "revoked-mcp-op",
		},
	})
	require.NotEqual(t, 200, revokedMCP.Code)
	isTrashed, _ := f.trashed(f.docID)
	require.False(t, isTrashed, "revoked credential cannot delete")

	fresh := newPersonalDeletePostgresFixture(t, []string{"retrieve", "delete_content"}, "dynamic_all")
	missing := fresh.restDelete(fresh.deleteToken, "1", "missing-document", "missing-op")
	require.Equal(t, http.StatusForbidden, missing.Code, missing.Body.String())
}

func TestPersonalDeletePostgresCapabilityRevocationDoesNotGrantCreation(t *testing.T) {
	f := newPersonalDeletePostgresFixture(t, []string{"retrieve", "delete_content"}, "fixed")
	ctx := context.Background()
	keyService := f.keys.(interfaces.UserMCPAPIKeyService)
	current, err := keyService.GetUserMCPAPIKey(ctx, f.owner, f.keyID)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"retrieve", "delete_content"}, []string(current.Capabilities))
	current.Capabilities = types.StringArray{"retrieve"}
	updated, err := keyService.ReplaceUserMCPAPIKey(ctx, f.owner, current)
	require.NoError(t, err)
	require.Equal(t, types.StringArray{"retrieve"}, updated.Capabilities)
	rotated, err := keyService.RotateUserMCPAPIKey(ctx, f.owner, f.keyID, interfaces.UserMCPAPIKeyRotateRequest{})
	require.NoError(t, err)
	require.Equal(t, types.StringArray{"retrieve"}, rotated.APIKey.Capabilities)
	stored, err := keyService.GetUserMCPAPIKey(ctx, f.owner, f.keyID)
	require.NoError(t, err)
	require.Equal(t, types.StringArray{"retrieve"}, stored.Capabilities)
	res := f.restDelete(rotated.Token, "1", f.docID, "revoked-delete-only")
	require.NotEqual(t, http.StatusOK, res.Code, res.Body.String())
	trashed, count := f.trashed(f.docID)
	require.False(t, trashed)
	require.Zero(t, count)
}

// TestPersonalDeletePostgresConcurrentRevocationAndAuditRollback exercises the
// final transaction credential lock with a deterministic row-lock barrier and
// proves that an audit write failure rolls the whole trash transaction back.
func TestPersonalDeletePostgresConcurrentRevocationAndAuditRollback(t *testing.T) {
	f := newPersonalDeletePostgresFixture(t, []string{"retrieve", "delete_content"}, "dynamic_all")

	revokeTx := f.db.Begin()
	require.NoError(t, revokeTx.Error)
	require.NoError(t, revokeTx.Exec(
		"UPDATE tenant_api_keys SET revoked_at=? WHERE id=?", time.Now().UTC(), f.keyID).Error)

	type outcome struct{ w http.ResponseWriter }
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- f.restDelete(f.deleteToken, "1", f.docID, "revoke-barrier-op")
	}()
	// While the revoke transaction holds the key row lock, the delete must not
	// commit or mutate the document.
	select {
	case res := <-done:
		t.Fatalf("delete completed while the key revocation row lock was held: %d %s", res.Code, res.Body.String())
	case <-time.After(600 * time.Millisecond):
	}
	var waiting int
	lockQuery := `SELECT count(*) FROM pg_stat_activity WHERE state <> 'idle' AND wait_event_type = 'Lock'`
	require.NoError(t, f.db.Raw(lockQuery).Scan(&waiting).Error)
	require.Positive(t, waiting, "delete transaction must wait on the key row lock")
	require.NoError(t, revokeTx.Commit().Error)
	res := <-done
	require.NotEqual(t, http.StatusOK, res.Code, res.Body.String())
	isTrashed, records := f.trashed(f.docID)
	require.False(t, isTrashed, "revoked key must not trash through the final commit barrier")
	require.EqualValues(t, 0, records)

	// Concurrent identical deletes with the same operation_id: one commits,
	// the other replays the same result and never creates duplicate records.
	okFixture := newPersonalDeletePostgresFixture(t, []string{"retrieve", "delete_content"}, "dynamic_all")
	type reply struct {
		code int
		body string
	}
	results := make(chan reply, 2)
	start := make(chan struct{})
	for range 2 {
		go func() {
			<-start
			r := okFixture.restDelete(okFixture.deleteToken, "1", okFixture.docID, "concurrent-same-op")
			results <- reply{r.Code, r.Body.String()}
		}()
	}
	close(start)
	first, second := <-results, <-results
	require.Equal(t, http.StatusOK, first.code, first.body)
	require.Equal(t, http.StatusOK, second.code, second.body)
	_, records = okFixture.trashed(okFixture.docID)
	require.EqualValues(t, 1, records, "concurrent identical retries must not duplicate trash records")
	var auditCount int64
	require.NoError(t, okFixture.db.Raw(
		`SELECT count(*) FROM audit_logs WHERE tenant_id=1 AND action=? AND target_id=?`,
		types.AuditActionKnowledgeTrashed, okFixture.docID).Scan(&auditCount).Error)
	require.EqualValues(t, 1, auditCount)

	// Audit write failure rolls back the whole trash transaction.
	broken := newPersonalDeletePostgresFixture(t, []string{"retrieve", "delete_content"}, "dynamic_all")
	require.NoError(t, broken.db.Exec("ALTER TABLE audit_logs RENAME TO audit_logs_rollback_fixture").Error)
	t.Cleanup(func() { _ = broken.db.Exec("ALTER TABLE audit_logs_rollback_fixture RENAME TO audit_logs").Error })
	brokenRes := broken.restDelete(broken.deleteToken, "1", broken.docID, "audit-failure-op")
	require.NotEqual(t, http.StatusOK, brokenRes.Code, brokenRes.Body.String())
	isTrashed, records = broken.trashed(broken.docID)
	require.False(t, isTrashed, "audit failure must roll back the trash visibility change")
	require.EqualValues(t, 0, records)
	var events int64
	require.NoError(t, broken.db.Raw(
		"SELECT count(*) FROM knowledge_asset_events WHERE tenant_id=1 AND knowledge_id=?",
		broken.docID).Scan(&events).Error)
	require.EqualValues(t, 0, events)
	require.NoError(t, broken.db.Exec("ALTER TABLE audit_logs_rollback_fixture RENAME TO audit_logs").Error)
}
