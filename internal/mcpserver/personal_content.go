package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

const writableKBTool = "list_writable_knowledge_bases"

type personalContentService interface {
	ListWritable(context.Context) ([]service.WritableKnowledgeBase, error)
	ResolveContentSelector(context.Context, string) (string, error)
	Add(context.Context, service.PersonalContentRequest) (*types.Knowledge, error)
	Upload(context.Context, service.PersonalUploadRequest) (*types.Knowledge, error)
	Status(context.Context, string) (*types.Knowledge, error)
	Delete(context.Context, service.PersonalDeleteRequest) (*service.PersonalDeleteResult, error)
}

// ConfigurePersonalContentServer creates a separate external registry. The
// original registry and isolated TLS handler retain only read tools.
func ConfigurePersonalContentServer(s *PersonalServer, writer *service.PersonalContent) *PersonalServer {
	if !s.KnowledgeEnabled() || writer == nil {
		return s
	}
	s.content = writer
	s.writeSlots = make(chan struct{}, 2)
	m := server.NewMCPServer(
		"knowhub-personal",
		"0.2.0",
		server.WithToolCapabilities(false),
		server.WithInstructions(personalServerInstructions),
		server.WithRecovery(),
		server.WithToolFilter(func(ctx context.Context, all []mcp.Tool) []mcp.Tool {
			scope, _ := types.TenantAPIKeyScopeFromContext(ctx)
			isolated := logger.IsolatedPersonalPayload(ctx)
			out := []mcp.Tool{}
			for _, t := range all {
				if personalContentToolVisible(t.Name, isolated, scope) {
					out = append(out, t)
				}
			}
			return out
		}),
	)
	for _, t := range s.readTools() {
		m.AddTool(t, s.guard(s.call))
	}
	m.AddTool(
		mcp.NewTool(
			writableKBTool,
			mcp.WithDescription(
				"List current knowledge bases where this Key's owner may add content. Rechecked on every write.",
			),
			mcp.WithReadOnlyHintAnnotation(true),
		),
		s.observeContent(),
	)
	m.AddTool(
		mcp.NewTool(
			"add_document",
			mcp.WithDescription(
				"Create Markdown/text knowledge with a required idempotency key. Processing"+
					" is asynchronous. Reuse the key only for the identical request. URLs and l"+
					"ocal file paths are unsupported.",
			),
			mcp.WithString(
				"knowledge_base_id",
				mcp.Required(),
			),
			mcp.WithString("title", mcp.Required()),
			mcp.WithString("content", mcp.Required()),
			mcp.WithString("idempotency_key", mcp.Required()),
			mcp.WithBoolean("publish"),
			mcp.WithReadOnlyHintAnnotation(false),
		),
		s.observeContent(),
	)
	m.AddTool(
		mcp.NewTool(
			"upload_document",
			mcp.WithDescription(
				"Upload complete file bytes as canonical base64, never a local path or URL."+
					" Supports PDF, DOCX, XLSX, TXT and Markdown up to 8 MiB. Reuse idempotency"+
					"_key for retries. Discover a writable KB first; exact names are accepted.",
			),
			mcp.WithString("knowledge_base_id", mcp.Required()),
			mcp.WithString("filename", mcp.Required()),
			mcp.WithString("content_base64", mcp.Required()),
			mcp.WithString("idempotency_key", mcp.Required()),
			mcp.WithReadOnlyHintAnnotation(false),
		),
		s.observeContent(),
	)
	m.AddTool(
		mcp.NewTool(
			"get_document_processing_status",
			mcp.WithDescription(
				"Read processing status for a document created by this Key; permission is c"+
					"hecked again. No document content or storage paths are returned.",
			),
			mcp.WithString("document_id", mcp.Required()),
			mcp.WithReadOnlyHintAnnotation(true),
		),
		s.observeContent(),
	)
	m.AddTool(
		mcp.NewTool(
			"delete_document",
			mcp.WithDescription(
				"Move one document into the recoverable recycle bin. Requires the explicit "+
					"delete_content capability, the owner's current workspace permission and an "+
					"operation_id unbound to another target or payload. Reuse operation_id only "+
					"for the identical retry. Permanent deletion, restore and batch deletion are "+
					"not available.",
			),
			mcp.WithString("knowledge_id", mcp.Required()),
			mcp.WithString("operation_id",
				mcp.Required(),
				mcp.Description("Client operation identifier, 1-64 characters; reused only for an identical retry"),
			),
			mcp.WithString("reason", mcp.Description("Optional bounded reason; never returned in logs")),
			mcp.WithDestructiveHintAnnotation(true),
			mcp.WithReadOnlyHintAnnotation(false),
		),
		s.observeContent(),
	)
	s.externalHandler = server.NewStreamableHTTPServer(m, server.WithStateLess(true))
	return s
}

// Resolve the recorder at invocation time, like the read registry. HTTP calls
// share the outer invocation; direct calls own their own final event.
func (s *PersonalServer) observeContent() server.ToolHandlerFunc {
	return func(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return observeTool(s.usage, "go_personal", s.callContent)(ctx, r)
	}
}

func (s *PersonalServer) callContent(ctx context.Context, r mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if s == nil || s.content == nil || logger.IsolatedPersonalPayload(ctx) {
		return contentFailure(ctx, access.ErrForbidden, "tool not allowed"), nil
	}
	scope, ok := types.TenantAPIKeyScopeFromContext(ctx)
	if !ok {
		return contentFailure(ctx, access.ErrForbidden, "content capability required"), nil
	}
	if r.Params.Name == "delete_document" {
		// Direct calls enforce the explicit delete grant on every invocation,
		// independent of tools/list filtering and any add_content capability.
		if !scope.HasCapability(types.APIKeyCapabilityDeleteContent) {
			return contentFailure(ctx, access.ErrForbidden, "delete_content capability required"), nil
		}
	} else if !scope.HasCapability(types.APIKeyCapabilityAddContent) {
		return contentFailure(ctx, access.ErrForbidden, "add_content capability required"), nil
	}
	switch r.Params.Name {
	case "delete_document":
		args := r.GetArguments()
		if !onlyPersonalFields(args, "knowledge_id operation_id reason") {
			return contentFailure(ctx, service.ErrPersonalContentArguments, "unexpected delete arguments"), nil
		}
		knowledgeID, ok := args["knowledge_id"].(string)
		if !ok {
			return contentFailure(ctx, service.ErrPersonalContentArguments,
				"missing string argument: knowledge_id"), nil
		}
		operationID, ok := args["operation_id"].(string)
		if !ok {
			return contentFailure(ctx, service.ErrPersonalContentArguments,
				"missing string argument: operation_id"), nil
		}
		reason := ""
		if value, present := args["reason"]; present {
			text, ok := value.(string)
			if !ok || len(text) > 2048 {
				return contentFailure(ctx, service.ErrPersonalContentArguments, "invalid reason argument"), nil
			}
			reason = text
		}
		result, err := s.content.Delete(ctx, service.PersonalDeleteRequest{
			KnowledgeID: knowledgeID, OperationID: operationID, Reason: reason,
		})
		if err != nil {
			return contentFailure(ctx, err, deleteFailureMessage(err)), nil
		}
		return personalJSON(ctx, map[string]any{
			"knowledge_id": result.KnowledgeID,
			"record_id":    result.RecordID,
			"state":        result.State,
			"version":      result.Version,
			"recycled":     true,
		})
	case "upload_document":
		args := r.GetArguments()
		if !onlyPersonalFields(args, "knowledge_base_id filename content_base64 idempotency_key") {
			return contentFailure(ctx, service.ErrPersonalContentArguments,
				"unexpected upload arguments; send file bytes, not paths or URLs"), nil
		}
		for _, name := range []string{"knowledge_base_id", "filename", "content_base64", "idempotency_key"} {
			if _, ok := args[name].(string); !ok {
				return contentFailure(ctx, service.ErrPersonalContentArguments, "missing string argument: "+name), nil
			}
		}
		kb, err := s.content.ResolveContentSelector(ctx, r.GetString("knowledge_base_id", ""))
		if err != nil {
			return contentFailure(ctx, err,
				"choose a current writable knowledge base using list_writable_knowledge_bases",
			), nil
		}
		row, err := s.content.Upload(
			ctx,
			service.PersonalUploadRequest{
				KBID:           kb,
				Filename:       r.GetString("filename", ""),
				ContentBase64:  r.GetString("content_base64", ""),
				IdempotencyKey: r.GetString("idempotency_key", ""),
			},
		)
		if err != nil {
			return contentFailure(ctx, err,
				"upload denied or rejected; verify format, size and scanner availability, t"+
					"hen retry with the same idempotency_key",
			), nil
		}
		return personalProcessingResult(ctx, row)
	case "get_document_processing_status":
		if !onlyPersonalFields(r.GetArguments(), "document_id") {
			return contentFailure(ctx, service.ErrPersonalContentArguments, "unexpected arguments"), nil
		}
		row, err := s.content.Status(ctx, r.GetString("document_id", ""))
		if err != nil {
			return contentFailure(ctx, err, "status unavailable or authorization revoked"), nil
		}
		return personalProcessingResult(ctx, row)
	case writableKBTool:
		if len(r.GetArguments()) != 0 {
			return contentFailure(ctx, service.ErrPersonalContentArguments, "unexpected arguments"), nil
		}
		rows, err := s.content.ListWritable(ctx)
		if err != nil {
			return contentFailure(ctx, err, "authorization denied"), nil
		}
		return personalJSON(ctx, rows)
	case "add_document":
		args := r.GetArguments()
		if !onlyPersonalFields(args, "knowledge_base_id title content idempotency_key publish") {
			return contentFailure(ctx, service.ErrPersonalContentArguments,
				"unexpected arguments; URLs and paths are not supported"), nil
		}
		for _, name := range []string{"knowledge_base_id", "title", "content", "idempotency_key"} {
			if _, ok := args[name].(string); !ok {
				return contentFailure(ctx, service.ErrPersonalContentArguments, "invalid string argument"), nil
			}
		}
		if value, present := args["publish"]; present {
			if _, ok := value.(bool); !ok {
				return contentFailure(ctx, service.ErrPersonalContentArguments, "invalid publish argument"), nil
			}
		}
		kb, err := s.content.ResolveContentSelector(ctx, r.GetString("knowledge_base_id", ""))
		if err != nil {
			return contentFailure(ctx, err,
				"choose a current writable knowledge base using list_writable_knowledge_bases",
			), nil
		}
		row, err := s.content.Add(
			ctx,
			service.PersonalContentRequest{
				KBID:           kb,
				Title:          r.GetString("title", ""),
				Content:        r.GetString("content", ""),
				IdempotencyKey: r.GetString("idempotency_key", ""),
				Publish:        r.GetBool("publish", true),
			},
		)
		if err != nil {
			return contentFailure(ctx, err, "creation denied or failed; retry only with the same idempotency_key"), nil
		}
		return personalProcessingResult(ctx, row)
	}
	return contentFailure(ctx, access.ErrForbidden, "tool not allowed"), nil
}

// routeContent runs before read admission and consumes separate bounded slots.
// Isolated requests never reach the external registry, including tools/list.
func (s *PersonalServer) routeContent(w http.ResponseWriter, r *http.Request) bool {
	if s.externalHandler == nil || logger.IsolatedPersonalPayload(r.Context()) || r.Method != http.MethodPost {
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, 12<<20)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "request too large or invalid", http.StatusRequestEntityTooLarge)
		return true
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	var env struct {
		Method string `json:"method"`
		Params struct {
			Name string `json:"name"`
		} `json:"params"`
	}
	if json.Unmarshal(body, &env) != nil || env.Method != "tools/call" || !personalContentTool(env.Params.Name) {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(body))
	if personalJSONValue(d, 0) != nil {
		http.Error(w, "invalid request", 400)
		return true
	}
	if _, err := d.Token(); err != io.EOF {
		http.Error(w, "invalid request", 400)
		return true
	}
	select {
	case s.writeSlots <- struct{}{}:
		defer func() { <-s.writeSlots }()
	default:
		w.Header().Set("Retry-After", "1")
		http.Error(w, "content service busy", http.StatusTooManyRequests)
		return true
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	w.Header().Set("Cache-Control", "private, no-store")
	s.externalHandler.ServeHTTP(w, r.WithContext(ctx))
	return true
}

func personalContentTool(name string) bool {
	switch name {
	case writableKBTool, "add_document", "upload_document", "get_document_processing_status", "delete_document":
		return true
	}
	return false
}

// personalContentToolVisible applies capability filtering to the external
// registry. Read tools are always visible; content tools require add_content,
// delete_document requires delete_content independently, and the isolated
// read-only marker hides every content or delete tool.
func personalContentToolVisible(name string, isolated bool, scope types.TenantAPIKeyScope) bool {
	if !personalContentTool(name) {
		return true
	}
	if isolated {
		return false
	}
	if name == "delete_document" {
		return scope.HasCapability(types.APIKeyCapabilityDeleteContent)
	}
	return scope.HasCapability(types.APIKeyCapabilityAddContent)
}

func deleteFailureMessage(err error) string {
	switch {
	case errors.Is(err, service.ErrPersonalDeleteConflict):
		return "operation_id already used for a different delete request"
	case errors.Is(err, service.ErrPersonalContentArguments):
		return "invalid delete arguments"
	case errors.Is(err, service.ErrPersonalDeleteUnavailable):
		return "delete lifecycle service unavailable; nothing was deleted"
	default:
		return "delete denied or failed; nothing was permanently removed"
	}
}

func personalProcessingResult(ctx context.Context, row *types.Knowledge) (*mcp.CallToolResult, error) {
	state, reason := "processing", ""
	switch row.ParseStatus {
	case "completed":
		state = "success"
	case "failed":
		state = "failed"
		reason = "Document processing failed; an authorized operator can retry the existing document."
	case "draft":
		state = "draft"
	}
	return personalJSON(
		ctx,
		map[string]any{
			"knowledge_base_id": row.KnowledgeBaseID,
			"document_id":       row.ID,
			"status":            state,
			"parse_status":      row.ParseStatus,
			"failure_reason":    reason,
			"next_step": "Use get_document_processing_status with document_id. Retry admission with " +
				"the same idempotency_key; do not create a replacement.",
		},
	)
}
