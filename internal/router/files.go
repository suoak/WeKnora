package router

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Tencent/WeKnora/internal/application/access"
	filesvc "github.com/Tencent/WeKnora/internal/application/service/file"
	"github.com/Tencent/WeKnora/internal/config"
	apperrors "github.com/Tencent/WeKnora/internal/errors"
	"github.com/Tencent/WeKnora/internal/filetransport"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/middleware"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	secutils "github.com/Tencent/WeKnora/internal/utils"
	"github.com/gin-gonic/gin"
)

// files.go hosts every file-proxy surface the router exposes:
//
//   - /files                              tenant-scoped raw storage proxy
//   - /api/v1/knowledge-bases/:id/files   KB-scoped proxy (shared-KB images)
//   - /api/v1/sessions/:id/messages/:message_id/files
//                                          message-scoped proxy (shared-agent output)
//   - /api/v1/files/presigned             HMAC-signed anonymous access (IM)
//   - /api/v1/files/presigned-preview     Admin-only URL diagnostics
//   - /r/:token                           short-lived capability URLs
//
// The handlers differ in how they authenticate and which tenant owns the
// object, but share the same storage plumbing — the helpers directly below
// are that shared plumbing.

// getRouteRegistrar is the minimal registration surface serveFiles* needs;
// both *gin.Engine and *gin.RouterGroup satisfy it, which keeps the file
// routes testable without building a full engine.
type getRouteRegistrar interface {
	GET(string, ...gin.HandlerFunc) gin.IRoutes
}

type (
	messageFileLookup        = access.MessageFileLookup
	sharedAgentFileLookup    = access.SharedAgentFileLookup
	messageKBShareAuthorizer = access.MessageKBShareAuthorizer
)

// localStorageBaseDir resolves LOCAL_STORAGE_BASE_DIR with the container
// default.
func localStorageBaseDir() string {
	baseDir := strings.TrimSpace(os.Getenv("LOCAL_STORAGE_BASE_DIR"))
	if baseDir == "" {
		baseDir = "/data/files"
	}
	return baseDir
}

// localStorageAbsDir is localStorageBaseDir made absolute — the form the
// storage resolvers expect.
func localStorageAbsDir() string {
	absDir, _ := filepath.Abs(localStorageBaseDir())
	return absDir
}

// parseStorageTarget splits a stored file path into its optional storage
// backend ID and provider scheme (e.g. "backend://3/local://7/x.png" ->
// ("3", "local"); "cos://7/x.png" -> ("", "cos")).
func parseStorageTarget(filePath string) (backendID, provider string) {
	backendID, providerPath, scoped := types.ParseStorageBackendPath(filePath)
	if !scoped {
		providerPath = filePath
	}
	return backendID, types.ParseProviderScheme(providerPath)
}

// requireFilePathQuery validates the file_path query parameter every proxy
// route accepts. On failure the 400 response has been written and ok=false.
func requireFilePathQuery(c *gin.Context) (string, bool) {
	filePath := strings.TrimSpace(c.Query("file_path"))
	if filePath == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "missing required parameter: file_path"})
		return "", false
	}
	if strings.Contains(filePath, "..") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid file path"})
		return "", false
	}
	return filePath, true
}

// resolveCatalogResource maps a logical resource path onto its physical path
// when the catalog knows it, enforcing that the resource belongs to
// ownerTenantID. isResource reports whether the path resolved to a registered
// resource (whose tenant is then authoritative). On !ok the response has been
// written.
func resolveCatalogResource(
	c *gin.Context,
	catalog interfaces.ResourceCatalog,
	filePath string,
	ownerTenantID uint64,
) (resolved string, isResource, ok bool) {
	if catalog == nil {
		return filePath, false, true
	}
	resolvedPath, resource, err := catalog.ResolvePath(c.Request.Context(), filePath)
	if err != nil {
		c.Status(http.StatusNotFound)
		return "", false, false
	}
	if resource == nil {
		return filePath, false, true
	}
	if resource.TenantID != ownerTenantID {
		c.JSON(http.StatusForbidden, gin.H{"error": "forbidden: resource not accessible"})
		return "", false, false
	}
	return resolvedPath, true, true
}

// resolveFileService picks the file service for (tenant, backendID, provider)
// — via the storage resolver when wired, else directly from the tenant's
// storage config. No fallback; used by the presigned surfaces where a
// missing tenant config must surface as an error.
func resolveFileService(
	ctx context.Context,
	tenant *types.Tenant,
	backendID, provider, absDir string,
	storageResolver interfaces.StorageBackendResolver,
) (interfaces.FileService, string, error) {
	if storageResolver != nil {
		return storageResolver.ResolveFileService(ctx, tenant, backendID, provider, absDir)
	}
	return filesvc.NewFileServiceFromStorageConfig(provider, tenant.StorageEngineConfig, absDir)
}

// streamStoredFile writes the shared success response of every file proxy:
// safe content type, nosniff, disposition for non-inline types, the route's
// cache policy, then the body (skipped for HEAD). Closes reader.
func streamStoredFile(c *gin.Context, reader io.ReadCloser, contentType string, inline bool, cacheControl, logTag string, fileNames ...string) {
	name := ""
	if len(fileNames) > 0 {
		name = fileNames[0]
	}
	if err := filetransport.Serve(c.Writer, c.Request, reader, filetransport.Options{
		Filename: name, Download: !inline, ContentType: contentType, CacheControl: cacheControl,
	}); err != nil {
		logger.Warnf(c.Request.Context(), "[Router] %s write response failed: %v", logTag, err)
	}
}

// newFileServeHandler builds the file-proxy handler. It reads the tenant from
// the request context (set by whichever auth middleware precedes it), so the
// same handler backs both the authenticated /files route and the embed route
// (where EmbedAuth injects the channel's tenant). Tenant ownership of the
// requested path is enforced via ValidateStoragePathTenant either way.
func newFileServeHandler(
	globalFileService interfaces.FileService,
	storageResolver interfaces.StorageBackendResolver,
	resourceCatalogs ...interfaces.ResourceCatalog,
) gin.HandlerFunc {
	resourceCatalog := firstResourceCatalog(resourceCatalogs)
	absDir := localStorageAbsDir()
	if info, err := os.Stat(absDir); err != nil || !info.IsDir() {
		if err := os.MkdirAll(absDir, 0o755); err != nil {
			logger.Warnf(context.Background(), "[Router] Cannot create local storage dir %s: %v", absDir, err)
		}
	}

	return func(c *gin.Context) {
		filePath, ok := requireFilePathQuery(c)
		if !ok {
			return
		}

		tenant, _ := c.Request.Context().Value(types.TenantInfoContextKey).(*types.Tenant)
		if tenant == nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized: workspace context missing"})
			return
		}
		filePath, resourceResolved, ok := resolveCatalogResource(c, resourceCatalog, filePath, tenant.ID)
		if !ok {
			return
		}

		// A registered resource's tenant is authoritative. Physical provider
		// paths remain an internal locator and are not required to encode access
		// control metadata (some cloud layouts contain other numeric segments).
		if !resourceResolved {
			if err := secutils.ValidateStoragePathTenant(filePath, tenant.ID); err != nil {
				logger.Warnf(c.Request.Context(),
					"[Router] /files denied cross-tenant or invalid path: tenant_id=%d file_path=%q err=%v",
					tenant.ID, filePath, err)
				c.JSON(http.StatusForbidden, gin.H{"error": "forbidden: file path not accessible"})
				return
			}
		}

		backendID, provider := parseStorageTarget(filePath)
		fileSvc, resolvedProvider, ok := filesvc.ResolveTenantFileServiceWithFallback(
			c.Request.Context(), "/files", tenant, backendID, provider, absDir, storageResolver, globalFileService)
		if !ok {
			c.Status(http.StatusBadRequest)
			return
		}

		managed, allowed := legacyFilePreflight(c, resourceCatalog, tenant.ID, filePath)
		if !allowed {
			return
		}
		reader, err := fileSvc.GetFile(c.Request.Context(), filePath)
		if err != nil {
			logger.Warnf(c.Request.Context(), "[Router] /files get file failed: tenant_id=%d provider=%s path=%q err=%v",
				tenant.ID, resolvedProvider, filePath, err)
			c.Status(http.StatusNotFound)
			return
		}

		contentType, inline := secutils.SafeContentTypeByFilename(filePath)
		cache := "public, max-age=86400"
		if managed {
			cache = "private, no-store"
		}
		streamStoredFile(c, guardLegacyFileReader(c, resourceCatalog, tenant.ID, filePath, reader, managed), contentType, inline, cache, "/files", filePath)
	}
}

func serveFiles(r getRouteRegistrar, globalFileService interfaces.FileService, resolvers ...interfaces.StorageBackendResolver) {
	var storageResolver interfaces.StorageBackendResolver
	if len(resolvers) > 0 {
		storageResolver = resolvers[0]
	}
	serveFilesWithResources(r, globalFileService, storageResolver, nil)
}

// serveFilesWithResources registers the tenant-scoped storage proxy.
// It is registered after auth middleware, so tenant context comes from
// authentication.
//
// Route:
//   - GET /files?file_path=<provider://...>
func serveFilesWithResources(
	r getRouteRegistrar,
	globalFileService interfaces.FileService,
	storageResolver interfaces.StorageBackendResolver,
	resourceCatalog interfaces.ResourceCatalog,
) {
	logger.Infof(context.Background(), "[Router] Serving files from /files")
	// /files sits outside the /api/v1 APIKeyGate, so it carries its own
	// API-key guard. A KB-restricted key is denied (a raw storage path cannot
	// be bounded to its allow-list); full-access keys and tenant-wide retrieve
	// keys pass, since the handler still enforces same-tenant paths
	// (ValidateStoragePathTenant). Embed routes use their own
	// /embed/.../files handler.
	r.GET(
		"/files",
		middleware.AllowFileServeAPIKey(),
		newFileServeHandler(globalFileService, storageResolver, resourceCatalog),
	)
}

// serveResourceGrants exposes short, revocable capability URLs for clients
// such as IM platforms that cannot attach a WeKnora bearer/embed token.
func serveResourceGrants(
	r *gin.Engine,
	resourceCatalog interfaces.ResourceCatalog,
	tenantService interfaces.TenantService,
	globalFileService interfaces.FileService,
	storageResolver interfaces.StorageBackendResolver,
) {
	if resourceCatalog == nil || tenantService == nil {
		return
	}
	handler := func(c *gin.Context) {
		ctx := c.Request.Context()
		var resource *types.StoredResource
		var err error
		if contextual, ok := resourceCatalog.(interface {
			ResolveAccessGrantContext(context.Context, string) (*types.StoredResource, context.Context, error)
		}); ok {
			resource, ctx, err = contextual.ResolveAccessGrantContext(ctx, c.Param("token"))
		} else {
			resource, err = resourceCatalog.ResolveAccessGrant(ctx, c.Param("token"))
		}
		if err != nil || resource == nil || ctx == nil {
			c.Status(http.StatusNotFound)
			return
		}
		c.Request = c.Request.WithContext(ctx)
		tenant, err := tenantService.GetTenantByID(ctx, resource.TenantID)
		if err != nil || tenant == nil || tenant.Status != "active" {
			c.Status(http.StatusNotFound)
			return
		}

		// The grant row carries its own backend ID; only the provider scheme
		// comes from the physical path.
		_, provider := parseStorageTarget(resource.PhysicalPath)
		var fileSvc interfaces.FileService
		if storageResolver != nil {
			fileSvc, _, err = storageResolver.ResolveFileService(
				ctx, tenant, resource.StorageBackendID, provider, localStorageBaseDir())
		} else {
			fileSvc = globalFileService
		}
		if err != nil || fileSvc == nil {
			logger.Warnf(ctx, "[Router] resource grant storage resolution failed: resource_id=%s err=%v", resource.ID, err)
			c.Status(http.StatusNotFound)
			return
		}
		managed, allowed := legacyFilePreflight(c, tenantService, resource.TenantID, resource.PhysicalPath)
		if !allowed {
			return
		}
		reader, err := fileSvc.GetFile(ctx, resource.PhysicalPath)
		if err != nil {
			c.Status(http.StatusNotFound)
			return
		}
		checkGrant := func() error {
			current, err := resourceCatalog.ResolveAccessGrant(ctx, c.Param("token"))
			if err != nil {
				return err
			}
			if current == nil || current.ID != resource.ID || current.TenantID != resource.TenantID ||
				current.PhysicalPath != resource.PhysicalPath ||
				current.StorageBackendID != resource.StorageBackendID ||
				current.ContentHash != resource.ContentHash {
				return types.ErrAssetNotVisible
			}
			return nil
		}
		if err := checkGrant(); err != nil {
			_ = reader.Close()
			c.Header("Cache-Control", "private, no-store")
			c.Status(http.StatusForbidden)
			return
		}

		fileName := resource.OriginalName
		if fileName == "" {
			fileName = resource.PhysicalPath
		}
		contentType, inline := secutils.SafeContentTypeByFilename(fileName)
		reader = guardLegacyFileReader(c, tenantService, resource.TenantID, resource.PhysicalPath, reader, managed)
		reader = guardAnonymousFileReader(reader, checkGrant)
		streamStoredFile(c, reader, contentType, inline, "private, no-store",
			"resource grant (resource_id="+resource.ID+")", fileName)
	}
	r.GET("/r/:token", handler)
	r.HEAD("/r/:token", handler)
}

// serveKBScopedFiles registers the KB-scoped file proxy used to render images
// embedded in a knowledge base's content (chunks / wiki pages). Unlike the
// tenant-scoped /files route, this route consumes RequireKBAccess's exact KB
// grant. The file must be owned by that KB's tenant and have a live document
// binding or an exact reference in the KB's chunks/wiki pages. Only then does
// storage execute under the owner tenant.
//
// Route:
//   - GET /api/v1/knowledge-bases/:id/files?file_path=<provider://...>
func serveKBScopedFiles(
	r *gin.RouterGroup,
	g *rbacGuards,
	tenantService interfaces.TenantService,
	globalFileService interfaces.FileService,
	storageResolver interfaces.StorageBackendResolver,
	resourceCatalogs ...interfaces.ResourceCatalog,
) {
	logger.Infof(context.Background(), "[Router] Serving KB-scoped files from /knowledge-bases/:id/files")
	// Preserve the existing file-route API-key policy: KB-restricted keys are
	// denied; full-access and tenant-wide retrieve keys still need KBAccessRead.
	g.apiKeyRoute(r, http.MethodGet, "/knowledge-bases/:id/files",
		apiKeyRetrieve(apiKeyFullAccess()),
		middleware.AllowFileServeAPIKey(),
		g.Viewer(),
		g.KBAccessRead("id"),
		newKBScopedFileServeHandlerWithResources(
			tenantService,
			globalFileService,
			storageResolver,
			firstResourceCatalog(resourceCatalogs),
		),
	)
}

func firstResourceCatalog(catalogs []interfaces.ResourceCatalog) interfaces.ResourceCatalog {
	if len(catalogs) == 0 {
		return nil
	}
	return catalogs[0]
}

func newKBScopedFileServeHandlerWithResources(
	tenantService interfaces.TenantService,
	globalFileService interfaces.FileService,
	storageResolver interfaces.StorageBackendResolver,
	resourceCatalog interfaces.ResourceCatalog,
) gin.HandlerFunc {
	return func(c *gin.Context) {
		reference, ok := requireFilePathQuery(c)
		if !ok {
			return
		}
		grant, _ := middleware.KBAccessFromContext(c)
		bindings, _ := resourceCatalog.(interfaces.KBResourceLookup)
		file, err := access.ResolveKBFile(
			c.Request.Context(),
			grant,
			c.Param("id"),
			reference,
			resourceCatalog,
			bindings,
		)
		if fileAccessError(c, err) {
			return
		}
		serveAuthorizedFile(c, file, tenantService, globalFileService, storageResolver, "KB files")
	}
}

// newMessageScopedFileServeHandler serves resources rendered inside one
// assistant message. The message service first proves that the caller owns the
// containing session, and the persisted message must reference the exact file.
// For cross-workspace resources we then require either the
// message's agent to still be shared from the resource-owning workspace, or —
// when the reply was produced by the caller's own agent over an org-shared
// knowledge base — that the resource's KB is still shared to the caller.
//
// The owner tenant comes from the resource registry whenever possible. This
// also keeps old messages (written before agent_tenant_id was populated)
// readable without accepting a client-provided source workspace ID.
func newMessageScopedFileServeHandler(
	messageService messageFileLookup,
	agentShareService sharedAgentFileLookup,
	tenantService interfaces.TenantService,
	globalFileService interfaces.FileService,
	storageResolver interfaces.StorageBackendResolver,
	resourceCatalog interfaces.ResourceCatalog,
	kbShareAuth messageKBShareAuthorizer,
) gin.HandlerFunc {
	return func(c *gin.Context) {
		reference, ok := requireFilePathQuery(c)
		if !ok {
			return
		}
		file, err := access.ResolveMessageFile(c.Request.Context(), c.Param("id"), c.Param("message_id"), reference,
			messageService, agentShareService, resourceCatalog, kbShareAuth)
		if fileAccessError(c, err) {
			return
		}
		serveAuthorizedFile(c, file, tenantService, globalFileService, storageResolver, "message files")
	}
}

// newWebMessageSourceServeHandler serves source files referenced by a message
// carrying a persisted cross-workspace KnowledgeScope snapshot. Unlike the
// legacy message proxy it accepts only direct Web principals, reconstructs live
// workspace/KB/document permission and never falls back to Portal, org share or
// shared-agent authorization. Errors are opaque and never include locators.
func newWebMessageSourceServeHandler(
	messageService messageFileLookup,
	tenantService interfaces.TenantService,
	storageResolver interfaces.StorageBackendResolver,
	resourceCatalog interfaces.ResourceCatalog,
	kbService interfaces.KnowledgeBaseService,
	knowledgeService interfaces.KnowledgeService,
	resolver *access.WebWorkspaceAccessResolver,
	policy access.WebKnowledgePolicy,
) gin.HandlerFunc {
	var resourceBindings interfaces.KBResourceLookup
	if catalog, ok := resourceCatalog.(interfaces.KBResourceLookup); ok {
		resourceBindings = catalog
	}
	var messageBindings interfaces.MessageFileBindingLookup
	if catalog, ok := resourceCatalog.(interfaces.MessageFileBindingLookup); ok {
		messageBindings = catalog
	}
	var kbLookup access.WebKnowledgeLookup
	if kbService != nil {
		kbLookup = kbService
	}
	var documentLookup access.WebDocumentLookup
	if knowledgeService != nil {
		documentLookup = knowledgeService
	}
	deps := access.WebMessageFileDeps{
		Resolver:       resolver,
		KnowledgeBases: kbLookup,
		Documents:      documentLookup,
		Bindings:       resourceBindings,
		FileBindings:   messageBindings,
		Policy:         policy,
	}
	return func(c *gin.Context) {
		ctx := c.Request.Context()
		principal, ok := types.PrincipalFromContext(ctx)
		if !ok {
			writeWebSourceError(c, access.ErrUnauthorized)
			return
		}
		if principal.Type != types.PrincipalWebUser {
			writeWebSourceError(c, access.ErrForbidden)
			return
		}
		if _, keyed := types.TenantAPIKeyScopeFromContext(ctx); keyed ||
			ctx.Value(types.TenantAPIKeyScopeContextKey) != nil {
			writeWebSourceError(c, access.ErrForbidden)
			return
		}
		reference := strings.TrimSpace(c.Query("file_path"))
		if reference == "" || strings.Contains(reference, "..") {
			c.Status(http.StatusNotFound)
			return
		}
		caller := types.CallerFromContext(ctx)
		if caller.TenantID == 0 || caller.UserID == "" || messageService == nil {
			writeWebSourceError(c, access.ErrUnauthorized)
			return
		}
		message, err := messageService.GetMessage(ctx, c.Param("id"), c.Param("message_id"))
		if err != nil || message == nil {
			writeWebSourceError(c, access.ErrNotFound)
			return
		}
		file, err := access.ResolveWebMessageFile(ctx, message, reference, resourceCatalog, deps)
		if err != nil {
			writeWebSourceError(c, err)
			return
		}
		live, scope, err := access.AuthorizeScopedMessage(ctx, message, access.WebScopedMessageDeps{
			Resolver: resolver, KnowledgeBases: kbLookup, Documents: documentLookup, Policy: policy,
		})
		if err != nil {
			writeWebSourceError(c, err)
			return
		}
		c.Request = c.Request.WithContext(live)
		serveStrictWebSourceFile(c, file, tenantService, storageResolver, scope)
	}
}

func writeWebSourceError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, access.ErrUnauthorized):
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
	case errors.Is(err, access.ErrNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
	default:
		c.JSON(http.StatusForbidden, gin.H{"error": "forbidden"})
	}
}

// Storage consumes the authorized locator; it never infers permissions from
// a context tenant or attempts a different resource after an authorization error.
func serveAuthorizedFile(c *gin.Context, file access.FileAccess, tenants interfaces.TenantService,
	global interfaces.FileService, resolver interfaces.StorageBackendResolver, tag string,
) {
	ctx := types.WithExecutionTenant(c.Request.Context(), file.OwnerTenantID)
	tenant, err := tenants.GetTenantByID(ctx, file.OwnerTenantID)
	if err != nil || tenant == nil {
		c.Status(http.StatusNotFound)
		return
	}
	backendID, provider := parseStorageTarget(file.Path)
	if file.StorageBackendID != "" {
		backendID = file.StorageBackendID
	}
	svc, _, ok := filesvc.ResolveTenantFileServiceWithFallback(
		ctx,
		tag,
		tenant,
		backendID,
		provider,
		localStorageAbsDir(),
		resolver,
		global,
	)
	if !ok {
		c.Status(http.StatusBadRequest)
		return
	}
	managed, allowed := legacyFilePreflight(c, tenants, file.OwnerTenantID, file.Path)
	if !allowed {
		return
	}
	reader, err := svc.GetFile(ctx, file.Path)
	if err != nil {
		c.Status(http.StatusNotFound)
		return
	}
	reader = guardLegacyFileReader(c, tenants, file.OwnerTenantID, file.Path, reader, managed)
	if err := filetransport.Serve(c.Writer, c.Request, reader, filetransport.Options{
		Filename: file.Filename, CacheControl: "private, no-store",
	}); err != nil {
		logger.Warnf(ctx, "%s stream failed: %v", tag, err)
	}
}

func fileAccessError(c *gin.Context, err error) bool {
	if err == nil {
		return false
	}
	switch {
	case errors.Is(err, access.ErrNotFound):
		c.Status(http.StatusNotFound)
	case errors.Is(err, access.ErrUnauthorized):
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized: workspace context missing"})
	case errors.Is(err, access.ErrForbidden):
		c.JSON(http.StatusForbidden, gin.H{"error": "forbidden: file not accessible from this resource"})
	default:
		if app, ok := apperrors.IsAppError(err); ok {
			c.JSON(app.HTTPCode, gin.H{"error": app.Message})
		} else {
			logger.Warnf(c.Request.Context(), "file authorization failed: %v", err)
			c.Status(http.StatusServiceUnavailable)
		}
	}
	return true
}

// serveMessageScopedFiles registers the authenticated proxy used by the chat
// renderer for assistant-message resources. The chat API-key capability is
// sufficient because GetMessage enforces ownership of the API key's session.
func serveMessageScopedFiles(
	r *gin.RouterGroup,
	g *rbacGuards,
	messageService interfaces.MessageService,
	agentShareService interfaces.AgentShareService,
	tenantService interfaces.TenantService,
	globalFileService interfaces.FileService,
	storageResolver interfaces.StorageBackendResolver,
	resourceCatalog interfaces.ResourceCatalog,
	kbShareService interfaces.KBShareService,
	kbService interfaces.KnowledgeBaseService,
	knowledgeService interfaces.KnowledgeService,
	webResolver *access.WebWorkspaceAccessResolver,
) {
	g.apiKeyRoute(
		r,
		http.MethodGet,
		"/sessions/:id/messages/:message_id/files",
		apiKeyChat(apiKeyFullAccess()),
		g.Viewer(),
		newMessageScopedFileServeHandler(
			messageService,
			agentShareService,
			tenantService,
			globalFileService,
			storageResolver,
			resourceCatalog,
			messageKBShareAuthorizer{
				ShareGuard: kbShareService,
				KBs:        kbService,
				Knowledges: knowledgeService,
			},
		),
	)

	// Direct Web-user route for messages carrying a cross-workspace scope
	// snapshot. It is deliberately not declared in the API-key policy table, so
	// API keys, embed and other service principals are default-denied. The
	// container-injected shared resolver is required so the configured common
	// KnowledgePolicy is preserved; a nil resolver fails closed.
	r.Group("/sessions", g.Viewer()).GET(
		"/:id/messages/:message_id/sources",
		newWebMessageSourceServeHandler(
			messageService,
			tenantService,
			storageResolver,
			resourceCatalog,
			kbService,
			knowledgeService,
			webResolver,
			nil,
		),
	)
}

// servePresignedFiles serves files via HMAC-signed URLs without requiring authentication.
// This is used by IM channels to serve images that are embedded in bot replies.
//
// Routes:
//   - GET  /api/v1/files/presigned?file_path=<provider://...>&tenant_id=<id>&expires=<unix>&sig=<hmac>
//   - HEAD /api/v1/files/presigned?...  (IM platforms issue HEAD first to validate
//     Content-Type / Content-Length before rendering image previews; HEAD must
//     succeed or the inline image renders as broken)
//
// Failure paths log client IP + User-Agent + (truncated) file_path so operators
// can correlate an IM platform's fetch against the upstream signing log line.
// Without this it is otherwise impossible to tell whether a "broken image" is
// caused by an expired signature, a stale URL cached by the platform, the
// platform's IP being blocked, or the URL simply never reaching us.
func servePresignedFiles(r *gin.Engine, tenantService interfaces.TenantService, storageResolver interfaces.StorageBackendResolver) {
	handler := presignedFileHandler(tenantService, localStorageAbsDir(), storageResolver)
	r.GET("/api/v1/files/presigned", handler)
	r.HEAD("/api/v1/files/presigned", handler)
}

// presignedFileHandler returns the shared Gin handler used by both GET and HEAD.
// For HEAD requests it returns the same status + headers but does not stream
// the body — this is enough for IM platforms to validate the URL while saving
// us a full read of the backing object.
func presignedFileHandler(tenantService interfaces.TenantService, absDir string, resolvers ...interfaces.StorageBackendResolver) gin.HandlerFunc {
	var storageResolver interfaces.StorageBackendResolver
	if len(resolvers) > 0 {
		storageResolver = resolvers[0]
	}
	return func(c *gin.Context) {
		ctx := c.Request.Context()
		clientIP := c.ClientIP()
		userAgent := c.Request.UserAgent()

		filePath := strings.TrimSpace(c.Query("file_path"))
		tenantIDStr := strings.TrimSpace(c.Query("tenant_id"))
		expiresStr := strings.TrimSpace(c.Query("expires"))
		sig := strings.TrimSpace(c.Query("sig"))

		if filePath == "" || tenantIDStr == "" || expiresStr == "" || sig == "" {
			logger.Warnf(ctx, "[Router] /files/presigned missing params: client_ip=%s ua=%q file_path=%q tenant_id=%q expires=%q has_sig=%v",
				clientIP, userAgent, filePath, tenantIDStr, expiresStr, sig != "")
			c.JSON(http.StatusBadRequest, gin.H{"error": "missing required parameters"})
			return
		}
		if strings.Contains(filePath, "..") {
			logger.Warnf(ctx, "[Router] /files/presigned rejected path traversal: client_ip=%s file_path=%q", clientIP, filePath)
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid file path"})
			return
		}

		tenantID, err := strconv.ParseUint(tenantIDStr, 10, 64)
		if err != nil {
			logger.Warnf(ctx, "[Router] /files/presigned invalid tenant_id: client_ip=%s tenant_id=%q err=%v", clientIP, tenantIDStr, err)
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid tenant_id"})
			return
		}

		// Verify HMAC signature and expiry. Logged at Warn because every 403
		// here is a signal worth investigating: either the URL was tampered
		// with, the IM platform cached an expired URL, or SYSTEM_AES_KEY was
		// rotated without invalidating in-flight links.
		if !secutils.VerifyFileURLSig(filePath, tenantID, expiresStr, sig) {
			logger.Warnf(ctx, "[Router] /files/presigned sig invalid or expired: client_ip=%s ua=%q tenant_id=%d file_path=%q expires=%s",
				clientIP, userAgent, tenantID, filePath, expiresStr)
			c.JSON(http.StatusForbidden, gin.H{"error": "invalid or expired signature"})
			return
		}

		tenant, err := tenantService.GetTenantByID(ctx, tenantID)
		if err != nil {
			logger.Warnf(ctx, "[Router] /files/presigned tenant lookup failed: client_ip=%s tenant_id=%d err=%v", clientIP, tenantID, err)
			c.Status(http.StatusNotFound)
			return
		}
		if tenant == nil || tenant.Status != "active" || tenant.DeletedAt.Valid {
			c.Header("Cache-Control", "private, no-store")
			c.Status(http.StatusForbidden)
			return
		}
		// A path/expiry HMAC cannot prove current document or session access.
		// Registered and original knowledge resources require issuer-bound /r.
		gate, ok := tenantService.(interface {
			CheckAnonymousFileRead(context.Context, uint64, string) error
		})
		if !ok || gate.CheckAnonymousFileRead(ctx, tenantID, filePath) != nil {
			c.Header("Cache-Control", "private, no-store")
			c.Status(http.StatusForbidden)
			return
		}
		checkAnonymous := func() error {
			current, err := tenantService.GetTenantByID(ctx, tenantID)
			if err != nil {
				return err
			}
			if current == nil || current.Status != "active" || current.DeletedAt.Valid {
				return types.ErrAssetNotVisible
			}
			return gate.CheckAnonymousFileRead(ctx, tenantID, filePath)
		}
		if err := secutils.ValidateStoragePathTenant(filePath, tenantID); err != nil {
			c.Header("Cache-Control", "private, no-store")
			c.Status(http.StatusForbidden)
			return
		}

		backendID, provider := parseStorageTarget(filePath)
		fileSvc, resolvedProvider, err := resolveFileService(ctx, tenant, backendID, provider, absDir, storageResolver)
		if err != nil {
			logger.Warnf(ctx, "[Router] /files/presigned resolve file service failed: client_ip=%s tenant_id=%d provider=%s err=%v",
				clientIP, tenantID, provider, err)
			c.Status(http.StatusBadRequest)
			return
		}

		// HEAD short-circuits the body read inside streamStoredFile. We still
		// need to confirm the object exists via GetFile: skipping it entirely
		// for HEAD would risk reporting 200 for a signed URL that no longer
		// points at a real object, making subsequent GETs from the same client
		// mysteriously fail.
		managed, allowed := legacyFilePreflight(c, tenantService, tenantID, filePath)
		if !allowed {
			return
		}
		reader, err := fileSvc.GetFile(ctx, filePath)
		if err != nil {
			logger.Warnf(ctx, "[Router] /files/presigned get file failed: client_ip=%s tenant_id=%d provider=%s path=%q err=%v",
				clientIP, tenantID, resolvedProvider, filePath, err)
			c.Status(http.StatusNotFound)
			return
		}

		if err := checkAnonymous(); err != nil {
			_ = reader.Close()
			c.Header("Cache-Control", "private, no-store")
			c.Status(http.StatusForbidden)
			return
		}
		contentType, inline := secutils.SafeContentTypeByFilename(filePath)
		reader = guardLegacyFileReader(c, tenantService, tenantID, filePath, reader, managed)
		reader = guardAnonymousFileReader(reader, checkAnonymous)
		streamStoredFile(c, reader, contentType, inline, "private, no-store", "/files/presigned")
	}
}

// servePresignedPreview registers an Admin-only diagnostic endpoint that
// returns the presigned HTTP URL that *would be* generated for a given
// storage path by the calling tenant's current storage config — exactly the
// URL an IM channel would embed in a reply. Operators can paste the result
// into a 4G/mobile browser to verify public reachability without having to
// send a real message through an IM bot.
//
// The path must belong to the calling tenant, exactly as on /files: signing
// is a read, and an unconfined signer would turn any known resource handle or
// tenant path into an anonymous URL.
//
// Route:
//   - GET /api/v1/files/presigned-preview?file_path=<provider://...>
func servePresignedPreview(
	r getRouteRegistrar,
	cfg *config.Config,
	storageResolver interfaces.StorageBackendResolver,
	resourceCatalog interfaces.ResourceCatalog,
) {
	absDir := localStorageAbsDir()

	// This route is registered on the engine root, NOT the /api/v1 group,
	// so the APIKeyGate never runs for it. RequireRole short-circuits
	// API-key principals (deferring to that absent gate), which would let
	// any valid key past the Admin check. Deny API keys explicitly first.
	r.GET("/api/v1/files/presigned-preview",
		middleware.DenyAPIKeyPrincipal(),
		middleware.RequireRole(types.TenantRoleAdmin, cfg),
		func(c *gin.Context) {
			ctx := c.Request.Context()
			filePath, ok := requireFilePathQuery(c)
			if !ok {
				return
			}

			tenant, _ := ctx.Value(types.TenantInfoContextKey).(*types.Tenant)
			if tenant == nil {
				c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized: workspace context missing"})
				return
			}

			// Sign the original reference so a resource keeps its /r/ grant
			// form; the resolved physical path is only used for the check.
			_, resourceResolved, ok := resolveCatalogResource(c, resourceCatalog, filePath, tenant.ID)
			if !ok {
				return
			}
			if !resourceResolved {
				if err := secutils.ValidateStoragePathTenant(filePath, tenant.ID); err != nil {
					c.JSON(http.StatusForbidden, gin.H{"error": "forbidden: file path not accessible"})
					return
				}
			}

			backendID, provider := parseStorageTarget(filePath)
			if _, allowed := legacyFilePreflight(c, resourceCatalog, tenant.ID, filePath); !allowed {
				return
			}
			fileSvc, resolvedProvider, err := resolveFileService(ctx, tenant, backendID, provider, absDir, storageResolver)
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{
					"error":    err.Error(),
					"provider": provider,
					"hint":     "workspace storage config is missing or incomplete for this provider",
				})
				return
			}

			httpURL, err := fileSvc.GetFileURL(ctx, filePath)
			if err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{
					"error":    err.Error(),
					"provider": resolvedProvider,
					"hint":     "GetFileURL failed; for local storage this usually means APP_EXTERNAL_URL is unset",
				})
				return
			}

			// Detect the "no-op" case where local storage falls back to the
			// provider:// path because APP_EXTERNAL_URL is missing. Surfacing
			// this explicitly is the whole point of the endpoint.
			rewritten := httpURL != filePath
			hint := ""
			if !rewritten {
				hint = "URL unchanged; for local storage set APP_EXTERNAL_URL to enable presigned HTTP URLs"
			}

			c.JSON(http.StatusOK, gin.H{
				"file_path": filePath,
				"provider":  resolvedProvider,
				"url":       httpURL,
				"rewritten": rewritten,
				"hint":      hint,
			})
		})
}
