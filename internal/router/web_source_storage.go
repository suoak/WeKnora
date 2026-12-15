package router

import (
	"context"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/filetransport"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/gin-gonic/gin"
)

func serveStrictWebSourceFile(c *gin.Context, file access.FileAccess, tenants interfaces.TenantService,
	resolver interfaces.StorageBackendResolver, scope *access.WebKnowledgeReadScope,
) {
	if tenants == nil || resolver == nil || scope == nil {
		writeWebSourceError(c, access.ErrForbidden)
		return
	}
	ctx := types.WithExecutionTenant(c.Request.Context(), file.OwnerTenantID)
	owner, err := tenants.GetTenantByID(ctx, file.OwnerTenantID)
	if err != nil || owner == nil || owner.ID != file.OwnerTenantID {
		writeWebSourceError(c, access.ErrForbidden)
		return
	}
	ctx = context.WithValue(ctx, types.TenantInfoContextKey, owner)
	c.Request = c.Request.WithContext(ctx)
	backend, provider := parseStorageTarget(file.Path)
	if file.StorageBackendID != "" {
		if backend != "" && backend != file.StorageBackendID {
			writeWebSourceError(c, access.ErrForbidden)
			return
		}
		backend = file.StorageBackendID
	}
	files, resolvedProvider, err := resolver.ResolveFileService(ctx, owner, backend, provider, localStorageAbsDir())
	if err != nil || files == nil || (provider != "" && resolvedProvider != provider) {
		writeWebSourceError(c, access.ErrForbidden)
		return
	}
	managed, allowed := legacyFilePreflight(c, tenants, file.OwnerTenantID, file.Path)
	if !allowed {
		return
	}
	if err := scope.ValidateOutput(ctx); err != nil {
		writeWebSourceError(c, err)
		return
	}
	reader, err := files.GetFile(ctx, file.Path)
	if err != nil || reader == nil {
		writeWebSourceError(c, access.ErrNotFound)
		return
	}
	if err := scope.ValidateOutput(ctx); err != nil {
		_ = reader.Close()
		writeWebSourceError(c, err)
		return
	}
	reader = guardLegacyFileReader(c, tenants, file.OwnerTenantID, file.Path, reader, managed)
	_ = filetransport.Serve(c.Writer, c.Request, guardedWebSourceFile(ctx, scope, reader), filetransport.Options{
		Filename: file.Filename, CacheControl: "private, no-store",
	})
}
