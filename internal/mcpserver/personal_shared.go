package mcpserver

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/businessdata"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/perftrace"
	"github.com/Tencent/WeKnora/internal/types"
)

//go:embed personal_business_tools.json
var personalBusinessSchemas []byte

type personalSharedProtocolAdmission struct{}

// ServeShared authenticates the Personal identity before family dispatch. Only
// the knowledge callback invokes the original workspace/retrieve/Portal path.
// Business RPC bypasses observeHTTP/observeTool; its sole usage source is outbox.
func (s *PersonalServer) ServeShared(w http.ResponseWriter, r *http.Request,
	provider businessdata.PersonalIdentityProvider, knowledge http.Handler,
) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Del("Access-Control-Allow-Origin")
	w.Header().Del("Access-Control-Allow-Credentials")
	ctx := logger.WithPrivatePayload(r.Context())
	if r.URL.EscapedPath() == isolatedPersonalPath {
		ctx = logger.WithIsolatedPersonalPayload(ctx)
	}
	r = r.WithContext(ctx)
	if s == nil || !s.sharedRoutes || (r.URL.EscapedPath() != personalPath &&
		r.URL.EscapedPath() != isolatedPersonalPath) || r.URL.RawQuery != "" {
		http.Error(w, "personal MCP unavailable", http.StatusNotFound)
		return
	}
	if r.Method == http.MethodOptions {
		s.sharedPreflight(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPost && r.Method != http.MethodDelete {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	bearers := personalHeaderValues(r.Header, "Authorization")
	if provider == nil || len(bearers) != 1 || !strings.HasPrefix(bearers[0], "Bearer ") {
		http.Error(w, "personal MCP authentication required", http.StatusUnauthorized)
		return
	}
	bearer := strings.TrimPrefix(bearers[0], "Bearer ")
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	identity, err := provider.ResolvePersonalIdentity(ctx, bearer)
	if err != nil || identity == nil || !identity.Valid() || identity.Expired(time.Now()) {
		status := http.StatusUnauthorized
		if businessdata.CodeOf(err) == businessdata.CodeCoordinatorUnavailable {
			status = http.StatusServiceUnavailable
		}
		http.Error(w, "personal MCP authentication unavailable", status)
		return
	}
	ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: identity.UserID})
	ctx = types.WithCaller(ctx, types.Caller{UserID: identity.UserID})
	r = r.WithContext(ctx)
	if r.Method != http.MethodPost {
		if !s.protocolOriginAllowed(r) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		setSharedCORS(w, r)
		if s.KnowledgeEnabled() && knowledge != nil {
			knowledge.ServeHTTP(w, r)
			return
		}
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(5 * time.Second))
	body, readErr := io.ReadAll(io.LimitReader(r.Body, personalReplayMaxBytes+1))
	_ = r.Body.Close()
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
	packet := classifyPersonalPacket(body)
	if readErr != nil || len(body) > personalReplayMaxBytes {
		packet = personalPacket{invalid: true}
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	switch packet.family {
	case personalKnowledgeFamily:
		if !s.KnowledgeEnabled() || knowledge == nil {
			sharedRPCError(w, packet.id, "PERMISSION_DENIED")
			return
		}
		if !s.knowledgeOriginAllowed(r) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		setSharedCORS(w, r)
		knowledge.ServeHTTP(w, r)
	case personalProtocolFamily:
		if !s.protocolOriginAllowed(r) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		setSharedCORS(w, r)
		if len(body) > 1<<20 || validatePersonalRPC(body) != nil {
			sharedRPCError(w, packet.id, "INVALID_ARGUMENTS")
			return
		}
		waitStarted := time.Now()
		release, err := s.protocol.acquire(r.Context(), identity.UserID)
		if err != nil {
			if errors.Is(err, errPersonalCapacity) {
				w.Header().Set("Retry-After", strconv.Itoa(int((s.protocol.wait+time.Second-1)/time.Second)))
				http.Error(w, "personal MCP concurrency capacity exceeded", http.StatusTooManyRequests)
			} else {
				http.Error(w, "personal MCP request canceled", http.StatusRequestTimeout)
			}
			return
		}
		perftrace.Admission(r.Context(), "protocol", "admitted", time.Since(waitStarted),
			s.protocol.snapshot(identity.UserID))
		defer func() {
			release()
			perftrace.AdmissionReleased(r.Context(), s.protocol.snapshot(identity.UserID))
		}()
		r = r.WithContext(context.WithValue(r.Context(), personalSharedProtocolAdmission{}, true))
		if packet.method == "tools/list" {
			s.sharedTools(w, r, packet, provider, bearer, knowledge)
			return
		}
		s.sharedProtocol.ServeHTTP(w, r)
	default:
		s.sharedBusinessCall(w, r, packet, body, provider, bearer)
	}
}

func (s *PersonalServer) sharedBusinessCall(w http.ResponseWriter, r *http.Request, p personalPacket,
	body []byte, provider businessdata.PersonalIdentityProvider, bearer string,
) {
	if s.business == nil || !s.business.Enabled() {
		if p.invalid || p.callInvalid || p.family == personalNeutralFamily {
			sharedRPCError(w, p.id, "INVALID_ARGUMENTS")
			return
		}
		sharedRPCError(w, p.id, "BUSINESS_DATA_DISABLED")
		return
	}
	id, idErr := businessdata.ParseRequestID(p.id)
	invalid := p.invalid || p.callInvalid || idErr != nil || len(body) > businessdata.DefaultRequestMaxBytes
	contentTypes := personalHeaderValues(r.Header, "Content-Type")
	media, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if len(contentTypes) != 1 || err != nil || media != "application/json" || len(params) > 1 ||
		(len(params) == 1 && !strings.EqualFold(params["charset"], "utf-8")) {
		invalid = true
	}
	encodings := personalHeaderValues(r.Header, "Content-Encoding")
	if encoding := r.Header.Get("Content-Encoding"); len(encodings) > 1 ||
		(encoding != "" && !strings.EqualFold(encoding, "identity")) {
		invalid = true
	}
	tool := businessdata.ToolUnknown
	if p.family == personalBusinessRPCFamily {
		tool = businessdata.ToolName(p.tool)
	}
	args := p.arguments
	if len(args) == 0 {
		args = []byte(`{}`)
	}
	tableID := ""
	if tool == businessdata.ToolListDataTables || tool == businessdata.ToolGetTableSchema {
		tableID, err = businessdata.DecodeMetadataArguments(tool, args)
		invalid = invalid || err != nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), businessdata.MaxAttemptTotal)
	defer cancel()
	entry := businessdata.EntryPointExternal
	if r.URL.EscapedPath() == isolatedPersonalPath {
		entry = businessdata.EntryPointIsolated
	}
	result, callErr := s.business.Call(ctx, provider, businessdata.ServiceCallInput{
		OpaqueBearer: bearer, EntryPoint: entry, ToolName: tool, RequestID: id, InvalidRequest: invalid,
		OriginHeaders: personalHeaderValues(r.Header, "Origin"), RawQuery: args, TableID: tableID,
		ClientSource: "unknown",
	})
	if businessdata.BusinessOriginAllowed(personalHeaderValues(r.Header, "Origin"), s.businessOrigins) &&
		businessdata.CodeOf(callErr) != businessdata.CodePermissionDenied {
		setSharedCORS(w, r)
	}
	if callErr != nil {
		var fixed *businessdata.Error
		if idErr == nil && errors.As(callErr, &fixed) && fixed.QueryID != "" {
			raw, encodeErr := businessdata.NewEncoder(businessdata.MaxRPCBytes).
				EncodeFailure(id, fixed.QueryID, fixed.Code)
			if encodeErr == nil {
				accepted := writeSharedRPC(w, raw)
				if s.business.RecordDelivery(r.Context(), fixed.QueryID, accepted) != nil {
					logger.Warnf(context.Background(), "business MCP delivery audit unavailable")
				}
				return
			}
		}
		accepted := sharedRPCError(w, p.id, string(businessdata.CodeOf(callErr)))
		if fixed != nil && fixed.QueryID != "" {
			if s.business.RecordDelivery(r.Context(), fixed.QueryID, accepted) != nil {
				logger.Warnf(context.Background(), "business MCP delivery audit unavailable")
			}
		}
		return
	}
	if result == nil || len(result.RPCBytes) == 0 || len(result.RPCBytes) > businessdata.MaxRPCBytes ||
		!json.Valid(result.RPCBytes) {
		sharedRPCError(w, p.id, "OUTPUT_ENCODING_ERROR")
		if result != nil && result.QueryID != "" {
			if s.business.RecordDelivery(r.Context(), result.QueryID, false) != nil {
				logger.Warnf(context.Background(), "business MCP delivery audit unavailable")
			}
		}
		return
	}
	// Frozen, fully budgeted bytes are written once, without SDK re-wrapping.
	accepted := writeSharedRPC(w, result.RPCBytes)
	if s.business.RecordDelivery(r.Context(), result.QueryID, accepted) != nil {
		logger.Warnf(context.Background(), "business MCP delivery audit unavailable")
	}
}

func (s *PersonalServer) sharedTools(w http.ResponseWriter, r *http.Request, p personalPacket,
	provider businessdata.PersonalIdentityProvider, bearer string, knowledge http.Handler,
) {
	id, err := sharedProtocolRequestID(p.id)
	if err != nil {
		sharedRPCError(w, nil, "INVALID_ARGUMENTS")
		return
	}
	tools := []json.RawMessage{}
	if s.KnowledgeEnabled() && knowledge != nil && s.knowledgeOriginAllowed(r) {
		capture := &personalDiscoveryCapture{header: make(http.Header)}
		copyRequest := r.Clone(r.Context())
		copyRequest.Header.Set("Accept", "application/json")
		knowledge.ServeHTTP(capture, copyRequest)
		if capture.status == http.StatusOK {
			var response struct {
				Result struct {
					Tools []json.RawMessage `json:"tools"`
				} `json:"result"`
			}
			if json.Unmarshal(capture.body.Bytes(), &response) == nil {
				tools = append(tools, response.Result.Tools...)
			}
		}
	}
	if s.business != nil && s.business.Enabled() {
		entry := businessdata.EntryPointExternal
		if r.URL.EscapedPath() == isolatedPersonalPath {
			entry = businessdata.EntryPointIsolated
		}
		names, err := s.business.VisibleTools(r.Context(), provider, bearer, entry,
			personalHeaderValues(r.Header, "Origin"))
		if err == nil {
			var schemas []json.RawMessage
			if json.Unmarshal(personalBusinessSchemas, &schemas) == nil {
				for _, schema := range schemas {
					var descriptor struct {
						Name string `json:"name"`
					}
					if json.Unmarshal(schema, &descriptor) != nil {
						continue
					}
					for _, name := range names {
						if descriptor.Name == string(name) {
							tools = append(tools, schema)
							break
						}
					}
				}
			}
		}
	}
	raw, err := json.Marshal(struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  struct {
			Tools []json.RawMessage `json:"tools"`
		} `json:"result"`
	}{JSONRPC: "2.0", ID: id, Result: struct {
		Tools []json.RawMessage `json:"tools"`
	}{Tools: tools}})
	if err != nil {
		sharedRPCError(w, p.id, "OUTPUT_ENCODING_ERROR")
		return
	}
	writeSharedRPC(w, raw)
}

func sharedProtocolRequestID(raw json.RawMessage) (json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	value, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	switch value.(type) {
	case string, json.Number:
	default:
		return nil, errors.New("invalid protocol request id")
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errors.New("invalid protocol request id")
	}
	return raw, nil
}

type personalDiscoveryCapture struct {
	header http.Header
	body   bytes.Buffer
	status int
}

func (c *personalDiscoveryCapture) Header() http.Header { return c.header }
func (c *personalDiscoveryCapture) WriteHeader(status int) {
	if c.status == 0 {
		c.status = status
	}
}

func (c *personalDiscoveryCapture) Write(raw []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	if c.body.Len()+len(raw) > 1<<20 {
		return 0, io.ErrShortBuffer
	}
	return c.body.Write(raw)
}

func personalHeaderValues(header http.Header, name string) []string {
	var values []string
	for key, entries := range header {
		if strings.EqualFold(key, name) {
			if len(entries) == 0 {
				values = append(values, "")
			} else {
				values = append(values, entries...)
			}
		}
	}
	return values
}

func writeSharedRPC(w http.ResponseWriter, raw []byte) bool {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "private, no-store")
	if n, err := w.Write(raw); err != nil || n != len(raw) {
		logger.Warnf(context.Background(), "business MCP transport delivery incomplete")
		return false
	}
	return true
}

func sharedRPCError(w http.ResponseWriter, rawID json.RawMessage, code string) bool {
	id := json.RawMessage(`null`)
	if parsed, err := businessdata.ParseRequestID(rawID); err == nil {
		id = parsed.EncodeJSON()
	}
	if !businessdata.Code(code).Valid() {
		code = "COORDINATOR_UNAVAILABLE"
	}
	raw, _ := json.Marshal(struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Error   struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}{JSONRPC: "2.0", ID: id, Error: struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}{Code: -32000, Message: code}})
	return writeSharedRPC(w, raw)
}

func (s *PersonalServer) knowledgeOriginAllowed(r *http.Request) bool {
	origins := personalHeaderValues(r.Header, "Origin")
	decision, _ := businessdata.ClassifyOrigin(origins)
	if decision == businessdata.OriginAbsent {
		return true
	}
	if decision != businessdata.OriginSingleValid {
		return false
	}
	if r.URL.EscapedPath() != isolatedPersonalPath {
		return true
	}
	u, err := url.Parse(origins[0])
	return err == nil && strings.EqualFold(u.Host, r.Host)
}

func (s *PersonalServer) protocolOriginAllowed(r *http.Request) bool {
	return (s.KnowledgeEnabled() && s.knowledgeOriginAllowed(r)) ||
		businessdata.BusinessOriginAllowed(personalHeaderValues(r.Header, "Origin"), s.businessOrigins)
}

func setSharedCORS(w http.ResponseWriter, r *http.Request) {
	origins := personalHeaderValues(r.Header, "Origin")
	if decision, _ := businessdata.ClassifyOrigin(origins); decision == businessdata.OriginSingleValid {
		w.Header().Set("Access-Control-Allow-Origin", origins[0])
		w.Header().Add("Vary", "Origin")
	}
}

func (s *PersonalServer) sharedPreflight(w http.ResponseWriter, r *http.Request) {
	if !s.protocolOriginAllowed(r) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	switch r.Header.Get("Access-Control-Request-Method") {
	case http.MethodGet, http.MethodPost, http.MethodDelete:
	default:
		w.WriteHeader(http.StatusForbidden)
		return
	}
	allowed := map[string]bool{
		"authorization": true, "content-type": true, "accept": true,
		"mcp-protocol-version": true, "mcp-session-id": true, "x-tenant-id": true, "last-event-id": true,
	}
	for _, name := range strings.Split(r.Header.Get("Access-Control-Request-Headers"), ",") {
		if name = strings.ToLower(strings.TrimSpace(name)); name != "" && !allowed[name] {
			w.WriteHeader(http.StatusForbidden)
			return
		}
	}
	setSharedCORS(w, r)
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE")
	w.Header().Set("Access-Control-Allow-Headers",
		"Authorization, Content-Type, Accept, MCP-Protocol-Version, Mcp-Session-Id, X-Tenant-ID, Last-Event-ID")
	w.WriteHeader(http.StatusNoContent)
}
