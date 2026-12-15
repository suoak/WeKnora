package router

import (
	"context"
	"io"
	"net/http"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/filetransport"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/gin-gonic/gin"
)

func registerWebMessageDocumentRoutes(r *gin.RouterGroup, params RouterParams, guards *rbacGuards) {
	group := r.Group("/sessions/:id/messages/:message_id/knowledge/:knowledge_id", guards.Viewer())
	group.GET("", webMessageDocumentHandler(params, "metadata"))
	group.GET("/chunks/:chunk_id", webMessageDocumentHandler(params, "chunk"))
	group.GET("/preview", webMessageDocumentHandler(params, "preview"))
	group.GET("/download", webMessageDocumentHandler(params, "download"))
}

func webMessageDocumentHandler(params RouterParams, action string) gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx := c.Request.Context()
		if params.MessageService == nil || params.KnowledgeService == nil || params.KBService == nil {
			writeWebSourceError(c, access.ErrForbidden)
			return
		}
		message, err := params.MessageService.GetMessage(ctx, c.Param("id"), c.Param("message_id"))
		if err != nil || message == nil {
			writeWebSourceError(c, access.ErrNotFound)
			return
		}
		live, scope, err := access.AuthorizeScopedMessage(ctx, message, access.WebScopedMessageDeps{
			Resolver: params.WebWorkspaceAccessResolver, KnowledgeBases: params.KBService,
			Documents: params.KnowledgeService,
		})
		if err != nil {
			writeWebSourceError(c, err)
			return
		}
		id := c.Param("knowledge_id")
		included := false
		for _, source := range message.ExecutionContext.KnowledgeEvidence {
			if source != nil && source.KnowledgeID == id {
				included = true
				break
			}
		}
		if !included {
			writeWebSourceError(c, access.ErrForbidden)
			return
		}
		document, err := params.KnowledgeService.GetKnowledgeByIDOnly(live, id)
		if err != nil || document == nil {
			writeWebSourceError(c, access.ErrNotFound)
			return
		}
		if err := scope.CheckDocument(live, document); err != nil {
			writeWebSourceError(c, err)
			return
		}
		live = types.WithExecutionTenant(live, document.TenantID)
		c.Header("Cache-Control", "private, no-store")
		switch action {
		case "metadata":
			canDownloadOriginal := webOriginalDownloadAllowed(live, params, document)
			if err := scope.ValidateOutput(live); err != nil {
				writeWebSourceError(c, err)
				return
			}
			c.JSON(http.StatusOK, gin.H{"success": true, "data": gin.H{
				"id": document.ID, "knowledge_base_id": document.KnowledgeBaseID,
				"tenant_id": document.TenantID, "title": document.Title,
				"file_name": document.FileName, "file_type": document.FileType,
				"file_hash": document.FileHash, "source": document.Source, "type": document.Type,
				"can_download_original": canDownloadOriginal,
			}})
		case "chunk":
			if params.ChunkService == nil {
				writeWebSourceError(c, access.ErrForbidden)
				return
			}
			chunk, err := params.ChunkService.GetChunkByIDOnly(live, c.Param("chunk_id"))
			if err != nil || chunk == nil || chunk.DeletedAt.Valid || !chunk.IsEnabled ||
				chunk.TenantID != document.TenantID || chunk.KnowledgeID != id ||
				chunk.KnowledgeBaseID != document.KnowledgeBaseID {
				writeWebSourceError(c, access.ErrNotFound)
				return
			}
			if err := scope.ValidateOutput(live); err != nil {
				writeWebSourceError(c, err)
				return
			}
			c.JSON(http.StatusOK, gin.H{"success": true, "data": gin.H{
				"id": chunk.ID, "tenant_id": chunk.TenantID, "knowledge_id": chunk.KnowledgeID,
				"knowledge_base_id": chunk.KnowledgeBaseID, "content": chunk.Content,
				"chunk_type": chunk.ChunkType, "parent_chunk_id": chunk.ParentChunkID,
				"image_info": chunk.ImageInfo, "source_locators": chunk.SourceLocators,
			}})
		case "preview", "download":
			if action == "download" && !webOriginalDownloadAllowed(live, params, document) {
				writeWebSourceError(c, access.ErrForbidden)
				return
			}
			file, filename, err := params.KnowledgeService.GetKnowledgeFile(live, id)
			if err != nil || file == nil {
				writeWebSourceError(c, access.ErrForbidden)
				return
			}
			if err := scope.ValidateOutput(live); err != nil {
				_ = file.Close()
				writeWebSourceError(c, err)
				return
			}
			_ = filetransport.Serve(c.Writer, c.Request, guardedWebSourceFile(live, scope, file), filetransport.Options{
				Filename: filename, Download: action == "download", CacheControl: "private, no-store",
			})
		default:
			c.Status(http.StatusNotFound)
		}
	}
}

// Original downloads preserve the existing Contributor boundary separately
// from content reading. This check never creates a write or management grant.
func webOriginalDownloadAllowed(ctx context.Context, params RouterParams, document *types.Knowledge) bool {
	resolver := params.WebWorkspaceAccessResolver
	if resolver == nil || resolver.Members == nil {
		return false
	}
	member, err := resolver.Members.GetMembership(ctx, types.CallerFromContext(ctx).UserID, document.TenantID)
	if err != nil || member == nil || member.Status != types.TenantMemberStatusActive {
		return false
	}
	switch member.Role {
	case types.TenantRoleOwner, types.TenantRoleAdmin, types.TenantRoleContributor:
		return true
	default:
		return false
	}
}

type webSourceReader struct {
	io.ReadCloser
	ctx   context.Context
	scope *access.WebKnowledgeReadScope
}

func (r *webSourceReader) Read(bytes []byte) (int, error) {
	if err := r.scope.ValidateOutput(r.ctx); err != nil {
		return 0, err
	}
	n, err := r.ReadCloser.Read(bytes)
	if accessErr := r.scope.ValidateOutput(r.ctx); accessErr != nil {
		return 0, accessErr
	}
	return n, err
}

type webSourceSeeker struct {
	*webSourceReader
	seeker io.Seeker
}

func (r *webSourceSeeker) Seek(offset int64, whence int) (int64, error) {
	if err := r.scope.ValidateOutput(r.ctx); err != nil {
		return 0, err
	}
	return r.seeker.Seek(offset, whence)
}

func guardedWebSourceFile(ctx context.Context, scope *access.WebKnowledgeReadScope, file io.ReadCloser) io.ReadCloser {
	reader := &webSourceReader{ReadCloser: file, ctx: ctx, scope: scope}
	if seeker, ok := file.(io.Seeker); ok {
		return &webSourceSeeker{webSourceReader: reader, seeker: seeker}
	}
	return reader
}
